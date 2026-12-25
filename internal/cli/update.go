package cli

import (
	"bytes"
	"cmp"
	"context"
	"debug/elf"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"text/template"
	"time"

	"bento/internal/build"
	"bento/internal/catalog"
	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/store"
)

const (
	backupDir   = "/var/backups/bento"
	keptBackups = 5
)

// service is an installed unit of Bento on this server.
type service struct {
	name   string
	text   string // of the unit file, as it is now
	unit   unit
	source *template.Template
}

// backup describes a directory below backupDir. It holds the program, the units
// and the database from before an update.
type backup struct {
	From     string    `json:"from"`
	To       string    `json:"to"`
	At       time.Time `json:"at"`
	Binary   string    `json:"binary"`
	Units    []string  `json:"units"`
	Database string    `json:"database,omitempty"`
	Schema   int       `json:"schema,omitempty"`    // of the copy
	SchemaTo int       `json:"schema_to,omitempty"` // what the other program writes
	Key      string    `json:"key,omitempty"`       // fingerprint of the key that the copy needs

	dir string
}

// update puts this program in the place of the installed one. It is run from the
// new program, so that the new one checks the config before anything changes.
func (c *call) update() error {
	file := c.flags.String("file", "", "with an SSH host: the Linux `program` to install there")
	dryRun := c.flags.Bool("dry-run", false, "check everything and change nothing")
	back := c.flags.Bool("rollback", false, "return to what was installed before the last update")
	c.confirmFlag()
	args, err := c.parse(0, 1)
	if err != nil {
		return err
	}
	if len(args) == 1 {
		return c.updateRemote(args[0], *file, *dryRun, *back)
	}
	if *file != "" {
		return c.wrong("--file goes with an SSH host; on the server itself run the new program: sudo ./bento update")
	}
	if c.GOOS != "linux" {
		return advise("Name the server: bento update <ssh-host>. A runner on this machine: replace the program and start it again.",
			core.Errorf(core.ReasonInvalidRequest, "bento update works on a Linux server with systemd"))
	}
	if c.Euid != 0 {
		return advise("Run it with sudo. With --dry-run it only checks.", core.Errorf(core.ReasonInvalidRequest, "bento update works on files that only root can read"))
	}
	services, err := c.services()
	if err != nil {
		return err
	}
	if *back {
		return c.rollbackUpdate(services, *dryRun)
	}
	return c.updateHere(services, *dryRun)
}

// control picks the control service out of those that are installed.
func control(services []service) (service, bool) {
	i := slices.IndexFunc(services, func(s service) bool { return s.name == controlService })
	if i < 0 {
		return service{}, false
	}
	return services[i], true
}

func (c *call) services() ([]service, error) {
	var out []service
	for _, s := range []service{{name: controlService, source: controlUnit}, {name: runnerService, source: runnerUnit}} {
		raw, err := os.ReadFile(c.path(filepath.Join(unitDir, s.name)))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		s.text = string(raw)
		for line := range strings.Lines(s.text) {
			line = strings.TrimSpace(line)
			if v, ok := strings.CutPrefix(line, "ExecStart="); ok {
				words := strings.Fields(v)
				s.unit.Binary = words[0]
				if i := slices.Index(words, "--config"); i >= 0 && i+1 < len(words) {
					s.unit.Config = words[i+1]
				}
			}
			if v, ok := strings.CutPrefix(line, "ReadWritePaths="); ok {
				s.unit.DataDir = v
			}
		}
		if s.unit.Binary == "" || s.unit.Config == "" || s.unit.DataDir == "" {
			return nil, core.Errorf(core.ReasonInvalidRequest, "%s is not a unit that bento install wrote; replace the program by hand", s.name)
		}
		out = append(out, s)
	}
	if len(out) == 0 {
		return nil, advise("bento install creates it.", core.Errorf(core.ReasonNotFound, "Bento is not installed as a service on this machine"))
	}
	if len(out) == 2 && out[0].unit.Binary != out[1].unit.Binary {
		return nil, core.Errorf(core.ReasonInvalidRequest, "the two services use different programs, %s and %s; run bento install once to give them the same", out[0].unit.Binary, out[1].unit.Binary)
	}
	return out, nil
}

func (s service) render() string {
	var buf bytes.Buffer
	_ = s.source.Execute(&buf, s.unit)
	return buf.String()
}

func (c *call) updateHere(services []service, dryRun bool) error {
	target := c.path(services[0].unit.Binary)
	before := c.versionOf(target)
	installed, err := build.SumFile(target)
	if err != nil {
		return fmt.Errorf("read the installed program: %w", err)
	}
	unchanged := installed == build.ID()
	for _, s := range services {
		unchanged = unchanged && s.text == s.render()
	}
	if unchanged {
		c.say("bento %s is installed already.", Version)
		return nil
	}

	b := backup{From: before, To: Version, Binary: services[0].unit.Binary, SchemaTo: store.LatestSchema()}
	var steps []string
	for _, s := range services {
		b.Units = append(b.Units, s.name)
		if s.name != controlService {
			continue
		}
		cfg, err := config.Load(s.unit.Config)
		if err != nil {
			return advise("Correct the config. Nothing was changed.", core.Wrap(core.ReasonInvalidRequest, err, "bento %s does not accept %s", Version, s.unit.Config))
		}
		cat, err := catalog.LoadCentral(cfg.Catalog)
		if err == nil {
			if errs := catalog.Validate(cat.Components, cat, cfg.Registry.URL, cfg.BaseDomain); len(errs) > 0 {
				err = errs[0]
			}
		}
		if err != nil {
			return advise("Correct the catalog. Nothing was changed.", core.Wrap(core.ReasonInvalidRequest, err, "bento %s does not accept %s", Version, cfg.Catalog))
		}
		b.Database, b.Key = cfg.Database(), keyOf(cfg)
		switch b.Schema, err = store.SchemaVersion(b.Database); {
		case errors.Is(err, fs.ErrNotExist):
			b.Database = ""
		case err != nil:
			return fmt.Errorf("read the database: %w", err)
		case b.Schema > store.LatestSchema():
			return core.Errorf(core.ReasonConflict, "a newer bento wrote the database, and bento %s cannot read it", Version)
		}
		steps = append(steps, "stop the control service; environments keep running, and the dashboard is away for some seconds",
			"keep a copy of the database and of bento "+before+" in "+backupDir)
		if b.Schema < store.LatestSchema() {
			steps = append(steps, "bring the database to the new schema")
		}
	}
	steps = append(steps, "install bento "+Version+" as "+b.Binary)
	for _, s := range services {
		if s.text != s.render() {
			steps = append(steps, "write "+filepath.Join(unitDir, s.name)+" anew")
		}
	}
	steps = append(steps, "start "+strings.Join(b.Units, " and ")+", and return to bento "+before+" when that fails")
	if dryRun || !c.yes { // through SSH, the person has read it already
		c.say("bento update will go from %s to %s:", before, Version)
		for _, s := range steps {
			c.say("  - %s", s)
		}
	}
	if dryRun {
		c.say("\nThe config and the catalog fit. Nothing was changed.")
		return nil
	}
	if err := c.confirm("Update Bento?"); err != nil {
		return err
	}

	// Everything that can fail without a consequence comes first.
	fresh := target + ".new"
	self, err := build.Open()
	if err != nil {
		return err
	}
	defer self.Close()
	if err := writeTo(fresh, self, 0o755); err != nil {
		return err
	}
	defer os.Remove(fresh)
	if err := c.uninterrupted(); err != nil {
		return err
	}
	if b.Database != "" {
		if err := c.system("systemctl", "stop", controlService); err != nil {
			return errors.Join(err, c.startServices(services))
		}
	}
	if err := c.keep(&b, target, services); err != nil {
		return errors.Join(fmt.Errorf("nothing was changed, because the copy failed: %w", err), c.startServices(services))
	}
	err = os.Rename(fresh, target)
	for _, s := range services {
		if err == nil && s.text != s.render() {
			err = os.WriteFile(c.path(filepath.Join(unitDir, s.name)), []byte(s.render()), 0o644)
		}
	}
	if err == nil {
		err = c.system("systemctl", "daemon-reload")
	}
	if err == nil {
		err = c.startServices(services)
	}
	if err != nil {
		c.say("bento %s does not work here: %s\nReturning to bento %s.", Version, err, before)
		if undo := c.restore(b, true); undo != nil {
			return fmt.Errorf("the way back failed too: %w. The copies are in %s", undo, b.dir)
		}
		return core.Errorf(core.ReasonInternal, "the update was taken back, and bento %s runs again; journalctl -u bento -u bento-runner has the details", before)
	}
	c.pruneBackups()
	c.say("bento %s runs. Runners on other hosts get it from the page System, or with bento host update --all.\nWith bento update --rollback you return to %s.", Version, before)
	return nil
}

// uninterrupted comes before the first change. From here on neither an interrupt
// nor a lost connection may break the change or the way back. A terminal sends
// Ctrl-C to systemctl too, which inherits that the signals are ignored.
func (c *call) uninterrupted() error {
	if err := c.ctx.Err(); err != nil {
		return err
	}
	signal.Ignore(os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGPIPE)
	c.ctx = context.WithoutCancel(c.ctx)
	return nil
}

func (c *call) versionOf(program string) string {
	out, err := c.Exec(c.ctx, c.Root, program, "version", "--json")
	var v struct{ Version string }
	if err != nil || json.Unmarshal([]byte(out), &v) != nil || v.Version == "" {
		return "of unknown version"
	}
	return v.Version
}

// startServices starts the units and looks again after a moment, because systemd
// restarts a service that fails and would call that a success.
func (c *call) startServices(services []service) error {
	for _, s := range services {
		if err := c.system("systemctl", "restart", s.name); err != nil {
			return fmt.Errorf("%s does not start: %w", s.name, err)
		}
	}
	time.Sleep(c.Settle)
	for _, s := range services {
		if out, err := c.Exec(c.ctx, c.Root, "systemctl", "show", "--property=ActiveState,NRestarts", s.name); err != nil {
			return err
		} else if !strings.Contains(out, "ActiveState=active") || strings.Contains(out, "NRestarts=") && !strings.Contains(out, "NRestarts=0") {
			return fmt.Errorf("%s does not stay up", s.name)
		}
	}
	return nil
}

var databaseFiles = []string{"", "-wal", "-shm"}

func (c *call) keep(b *backup, target string, services []service) error {
	b.At = time.Now()
	b.dir = c.path(filepath.Join(backupDir, b.At.UTC().Format("20060102-150405.000000")))
	if err := os.MkdirAll(b.dir, 0o700); err != nil {
		return err
	}
	if err := copyFile(target, filepath.Join(b.dir, "bento")); err != nil {
		return err
	}
	for _, s := range services {
		if err := os.WriteFile(filepath.Join(b.dir, s.name), []byte(s.text), 0o644); err != nil {
			return err
		}
	}
	if b.Database != "" {
		var err error
		if b.Schema, err = store.SchemaVersion(b.Database); err != nil {
			return err
		}
		for _, ext := range databaseFiles {
			err := copyFile(b.Database+ext, filepath.Join(b.dir, "bento.db"+ext))
			if err != nil && !(ext != "" && errors.Is(err, fs.ErrNotExist)) {
				return err
			}
		}
	}
	raw, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(b.dir, "update.json"), raw, 0o600)
}

// restore puts back the program and the units, and the database when asked to.
func (c *call) restore(b backup, database bool) error {
	for _, name := range b.Units {
		// A control service that still runs would go on writing to the database that is replaced.
		if err := c.system("systemctl", "stop", name); err != nil && name == controlService && !c.stopped(name) {
			return fmt.Errorf("%s does not stop: %w", name, err)
		}
	}
	target := c.path(b.Binary)
	if err := copyFile(filepath.Join(b.dir, "bento"), target+".new"); err != nil {
		return err
	}
	if err := os.Rename(target+".new", target); err != nil {
		return err
	}
	var services []service
	for _, name := range b.Units {
		if err := copyFile(filepath.Join(b.dir, name), c.path(filepath.Join(unitDir, name))); err != nil {
			return err
		}
		services = append(services, service{name: name})
	}
	if database && b.Database != "" {
		for _, ext := range databaseFiles {
			// A write-ahead log that belongs to the newer database would damage the older one.
			if err := os.Remove(b.Database + ext); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			if err := copyFile(filepath.Join(b.dir, "bento.db"+ext), b.Database+ext); err != nil && !(ext != "" && errors.Is(err, fs.ErrNotExist)) {
				return err
			}
		}
	}
	if err := c.system("systemctl", "daemon-reload"); err != nil {
		return err
	}
	return c.startServices(services)
}

func (c *call) stopped(unit string) bool {
	out, _ := c.Exec(c.ctx, c.Root, "systemctl", "show", "--property=ActiveState", unit)
	return out == "ActiveState=inactive" || out == "ActiveState=failed"
}

func (c *call) backups() ([]backup, error) {
	entries, err := os.ReadDir(c.path(backupDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []backup
	for _, e := range entries {
		dir := filepath.Join(c.path(backupDir), e.Name())
		raw, err := os.ReadFile(filepath.Join(dir, "update.json"))
		var b backup
		if err != nil || json.Unmarshal(raw, &b) != nil {
			continue // not made by an update
		}
		b.dir = dir
		out = append(out, b)
	}
	slices.SortFunc(out, func(a, b backup) int { return b.At.Compare(a.At) })
	return out, nil
}

func (c *call) pruneBackups() {
	all, _ := c.backups()
	for _, b := range all[min(len(all), keptBackups):] {
		_ = os.RemoveAll(b.dir)
	}
}

func (c *call) rollbackUpdate(services []service, dryRun bool) error {
	all, err := c.backups()
	if err != nil {
		return err
	}
	if len(all) == 0 {
		return advise("bento update makes one each time.", core.Errorf(core.ReasonNotFound, "there is no copy of an earlier bento in %s", backupDir))
	}
	b := all[0]
	database := b.Database != "" && b.Schema != b.SchemaTo
	c.say("bento update --rollback returns to bento %s, which %s replaced %s ago.", b.From, b.To, span(time.Since(b.At)))
	if database {
		c.say("That version cannot read the present database, so the one from %s comes back too.\nEnvironments, people, secrets and settings that changed since then are lost.", b.At.Local().Format("2006-01-02 15:04"))
	} else {
		c.say("The database stays as it is.")
	}
	if database {
		if err := c.checkKey(b, services); err != nil {
			return err
		}
	}
	if dryRun {
		c.say("\nNothing was changed.")
		return nil
	}
	if err := c.confirm("Return to bento " + b.From + "?"); err != nil {
		return err
	}
	if err := c.uninterrupted(); err != nil {
		return err
	}
	if b.Database != "" { // what is there now, in case this was a mistake
		if err := c.system("systemctl", "stop", controlService); err != nil {
			return errors.Join(err, c.startServices(services))
		}
	}
	now := backup{From: c.versionOf(c.path(b.Binary)), To: b.From, Binary: b.Binary, Units: b.Units, Database: b.Database, SchemaTo: b.Schema}
	if s, ok := control(services); ok {
		if cfg, err := config.Load(s.unit.Config); err == nil {
			now.Key = keyOf(cfg)
		}
	}
	if err := c.keep(&now, c.path(b.Binary), services); err != nil {
		return errors.Join(err, c.startServices(services))
	}
	if err := c.restore(b, database); err != nil {
		return err
	}
	_ = os.RemoveAll(b.dir) // it runs now; the copy just made leads forward again
	c.say("\nbento %s runs again. Another bento update --rollback returns to %s.", b.From, now.From)
	return nil
}

func writeTo(path string, from io.Reader, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, from)
	return errors.Join(err, f.Chmod(mode), f.Sync(), f.Close())
}

// copyFile keeps the mode, and the owner when it may.
func copyFile(from, to string) error {
	f, err := os.Open(from)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if err := writeTo(to, f, info.Mode().Perm()); err != nil {
		return err
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && os.Geteuid() == 0 {
		return os.Chown(to, int(st.Uid), int(st.Gid))
	}
	return nil
}

// updateRemote copies a program to a server and runs its bento update there.
func (c *call) updateRemote(host, file string, dryRun, back bool) error {
	if file == "" {
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		file = exe
		if c.GOOS != "linux" {
			file += "-linux" // make build puts it there
		}
	} else {
		file = c.local(file)
	}
	arch, err := linuxArch(file)
	if err != nil {
		return advise("Name one with --file. make linux LINUX_ARCH=amd64 builds bin/bento-linux.", core.Wrap(core.ReasonInvalidRequest, err, "%s is not a Linux program", file))
	}
	machine, err := c.Exec(c.ctx, c.Dir, "ssh", "--", host, "uname -sm")
	if err != nil {
		return advise("Check that ssh "+host+" works.", core.Wrap(core.ReasonInternal, err, "connect to %s", host))
	}
	want := map[string]string{"Linux x86_64": "amd64", "Linux aarch64": "arm64"}[strings.TrimSpace(machine)]
	if want != arch {
		return advise("Build it with make linux LINUX_ARCH="+cmp.Or(want, "...")+".", core.Errorf(core.ReasonInvalidRequest, "%s is built for %s, and %s is %s", file, arch, host, machine))
	}
	dir, err := c.Exec(c.ctx, c.Dir, "ssh", "--", host, "mktemp -d /tmp/bento-update.XXXXXXXX")
	if err != nil {
		return core.Wrap(core.ReasonInternal, err, "make a directory on %s", host)
	}
	if !strings.HasPrefix(dir, "/tmp/bento-update.") || strings.ContainsAny(dir, " '\n") {
		return core.Errorf(core.ReasonInternal, "%s answered %q instead of the name of a directory", host, dir)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(c.ctx), 10*time.Second)
		defer cancel()
		_, _ = c.Exec(ctx, c.Dir, "ssh", "--", host, "rm -rf -- "+dir)
	}()
	if _, err := c.Exec(c.ctx, c.Dir, "scp", "-q", "--", file, host+":"+dir+"/bento"); err != nil {
		return core.Wrap(core.ReasonInternal, err, "copy the program to %s", host)
	}
	run := "chmod 755 " + dir + "/bento && sudo -n " + dir + "/bento update --yes"
	if back {
		run += " --rollback"
	}
	if !dryRun {
		out, err := c.Exec(c.ctx, c.Dir, "ssh", "--", host, run+" --dry-run")
		if err != nil {
			return c.remoteFailed(host, err)
		}
		c.say("On %s, %s", host, strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(out), "Nothing was changed.")))
		if strings.Contains(out, "is installed already") {
			return nil
		}
		if err := c.confirm("Go on?"); err != nil {
			return err
		}
	} else {
		run += " --dry-run"
	}
	out, err := c.Exec(c.ctx, c.Dir, "ssh", "--", host, run)
	if err != nil {
		return c.remoteFailed(host, err)
	}
	c.say("%s", out)
	return nil
}

func (c *call) remoteFailed(host string, err error) error {
	e := core.Wrap(core.ReasonInternal, err, "update %s", host)
	if strings.Contains(err.Error(), "sudo:") {
		return advise("Your user there needs sudo without a password for this. Or copy the program to the server and run sudo ./bento update there.", e)
	}
	return e
}

func linuxArch(file string) (string, error) {
	f, err := elf.Open(file)
	if err != nil {
		return "", err
	}
	defer f.Close()
	switch f.Machine {
	case elf.EM_X86_64:
		return "amd64", nil
	case elf.EM_AARCH64:
		return "arm64", nil
	}
	return f.Machine.String(), nil
}
