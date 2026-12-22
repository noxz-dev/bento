package local

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"bento/internal/cli"
	"bento/internal/core"
	"bento/internal/local/bundle"
	"bento/internal/provider/checkout"
	"bento/internal/runner"
)

// desk is a person's machine with a background process inside the test.
type desk struct {
	t    *testing.T
	home home
	app  *cli.App
	d    *fakeDocker
	out  screen
}

// screen collects both outputs, and may be read while a command runs.
type screen struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (o *screen) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.b.Write(p)
}

func (o *screen) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.b.String()
}

func newDesk(t *testing.T, answer func(args []string) (string, error)) *desk {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "bento-desk-") // short enough for a socket
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	k := &desk{t: t, home: home(filepath.Join(dir, "local")), d: &fakeDocker{answer: answer}}
	k.app = &cli.App{In: strings.NewReader(""), Out: &k.out, Err: &k.out, Dir: dir, ConfigDir: dir, Getenv: func(string) string { return "" }, Docker: k.d}
	return k
}

func (k *desk) have(s Spec) {
	k.t.Helper()
	if s.Host == "" {
		s.Host = core.HostID(s.Name + "-1")
	}
	if err := k.home.save(s); err != nil {
		k.t.Fatal(err)
	}
}

func (k *desk) startDaemon() {
	k.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	go func() { ended <- daemon(ctx, k.home, k.d) }()
	k.t.Cleanup(func() {
		cancel()
		if err := <-ended; err != nil {
			k.t.Errorf("the background process: %v", err)
		}
	})
	m := newMachine(k.app)
	k.eventually("the background process answers", func() bool { _, err := m.status(ctx); return err == nil })
}

func (k *desk) eventually(what string, ok func() bool) {
	k.t.Helper()
	end := time.After(20 * time.Second)
	for tick := time.NewTicker(5 * time.Millisecond); !ok(); {
		select {
		case <-tick.C:
		case <-end:
			k.t.Fatalf("not true: %s\n%s", what, &k.out)
		}
	}
}

// run is a command as a person sees it, with the hint below an error.
func (k *desk) run(args ...string) (string, int) {
	k.t.Helper()
	k.out.mu.Lock()
	k.out.b.Reset()
	k.out.mu.Unlock()
	before := cli.Local
	defer func() { cli.Local = before }()
	cli.Local = Command
	code := k.app.Run(k.t.Context(), append([]string{"local"}, args...))
	return k.out.String(), code
}

func (k *desk) want(code int, words []string, args ...string) {
	k.t.Helper()
	out, got := k.run(args...)
	if got != code {
		k.t.Errorf("bento local %v: exit %d\n%s", args, got, out)
	}
	for _, w := range words {
		if !strings.Contains(out, w) {
			k.t.Errorf("bento local %v does not say %q:\n%s", args, w, out)
		}
	}
}

func repositoryIn(t *testing.T, dir, name string) checkout.Checkout {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", "https://git.example/P/_git/" + name}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	c, err := checkout.Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func quiet([]string) (string, error) { return "", nil }

func TestTidyKnowsTheNewestImages(t *testing.T) {
	images := &imageStore{tags: map[string][]string{"sha256:first": nil, "sha256:second": {"bento-local/shop/api:latest"}}}
	k := newDesk(t, images.answer)
	m := newMachine(k.app)
	k.have(Spec{Name: "shop", Built: map[string]Built{"api": {Image: "sha256:first"}, "web": {}}})
	if err := k.home.saveImages("shop", []core.Digest{"sha256:first", "sha256:second"}); err != nil {
		t.Fatal(err)
	}
	// A newer up has built the second image, and builds another one.
	release, err := k.home.lock(t.Context(), lockOf("shop"), true)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.tidy(t.Context(), "shop"); err != nil || len(images.tags) != 2 {
		t.Fatalf("during a build: %v, %v", images.tags, err)
	}
	k.have(Spec{Name: "shop", Built: map[string]Built{"api": {Image: "sha256:second"}, "web": {}}})
	release()
	if err := m.tidy(t.Context(), "shop"); err != nil || !slices.Equal(images.ids(), []string{"sha256:second"}) {
		t.Errorf("after it: %v, %v", images.tags, err)
	}
	if left, err := k.home.images("shop"); err != nil || !slices.Equal(left, []core.Digest{"sha256:second"}) {
		t.Errorf("written down: %v, %v", left, err)
	}
	if err := m.tidy(t.Context(), "gone"); err != nil {
		t.Errorf("an environment that was removed: %v", err)
	}
}

func TestRemovalWaitsForAnUp(t *testing.T) {
	k := newDesk(t, quiet)
	k.have(Spec{Name: "shop"})
	k.startDaemon()
	release, err := k.home.lock(t.Context(), lockOf("shop"), true)
	if err != nil {
		t.Fatal(err)
	}
	m := newMachine(k.app)
	m.patience = time.Millisecond // of an agent
	if _, err := m.operations().Destroy(t.Context(), core.Identity{}, "shop", core.ConfirmRequest{Confirm: true}); !core.IsReason(err, core.ReasonConflict) {
		t.Errorf("an agent waits without end: %v", err)
	}
	done := make(chan int, 1)
	go func() { _, code := k.run("rm", "--yes", "shop"); done <- code }()
	k.eventually("it says that it waits", func() bool { return strings.Contains(k.out.String(), "Another command works on shop") })
	if _, err := k.home.spec("shop"); err != nil {
		t.Errorf("removed during an up: %v", err)
	}
	release()
	if code := <-done; code != 0 {
		t.Errorf("exit %d\n%s", code, &k.out)
	}
	if _, err := os.Stat(k.home.env("shop")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("it is still there: %v", err)
	}
}

func TestDockerThatComesBack(t *testing.T) {
	var up atomic.Bool
	k := newDesk(t, func([]string) (string, error) {
		if !up.Load() {
			return "", &runner.ExitError{Code: 1, Stderr: "Cannot connect to the Docker daemon at unix:///x.sock.\nmore"}
		}
		return "", nil
	})
	k.have(Spec{Name: "one"})
	k.have(Spec{Name: "two"})
	began := time.Now()
	k.startDaemon()
	k.want(1, []string{"Docker does not answer", "Start Docker", "unix:///x.sock"}, "describe", "--name", "one")
	if took := time.Since(began); took > reportTime/2 {
		t.Errorf("it took %s to say so", took)
	}
	up.Store(true)
	k.eventually("it works again without an up", func() bool {
		out, _ := k.run("describe", "--name", "one")
		return !strings.Contains(out, "Docker does not answer")
	})
}

func TestADamagedEnvironment(t *testing.T) {
	k := newDesk(t, quiet)
	k.have(Spec{Name: "good"})
	k.have(Spec{Name: "bad"})
	if err := os.WriteFile(filepath.Join(k.home.env("bad"), "spec.json"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if specs, damaged, err := k.home.specs(); err != nil || len(specs) != 1 || damaged["bad"] == nil {
		t.Fatalf("got %v, %v, %v", specs, damaged, err)
	}
	k.startDaemon()
	k.want(0, []string{"bento local rm bad"}, "ls")
	k.want(0, []string{"good is "}, "describe")
	k.want(1, []string{"bad", "bento local rm bad"}, "describe", "--name", "bad")
	k.want(0, []string{"bad is removed"}, "rm", "--yes", "--name", "bad")
	if names, err := k.home.names(); err != nil || !slices.Equal(names, []string{"good"}) {
		t.Errorf("left: %v, %v", names, err)
	}
	if _, err := os.Stat(k.home.env("bad")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("its files are left: %v", err)
	}
}

func TestLosingDataNeedsItsCheckout(t *testing.T) {
	k := newDesk(t, quiet)
	mine := repositoryIn(t, filepath.Join(k.app.Dir, "api"), "api")
	k.have(Spec{Name: "shop", Checkouts: []Place{{Dir: mine.Dir, Repo: "api"}}})
	k.app.Dir = repositoryIn(t, filepath.Join(k.app.Dir, "web"), "web").Dir
	k.want(1, []string{"no environment of its own", "shop"}, "rm", "--yes")
	k.want(1, []string{"no environment of its own", "shop"}, "reset-data", "--yes")
	if _, err := k.home.spec("shop"); err != nil {
		t.Fatalf("it is gone: %v", err)
	}
	m := newMachine(k.app)
	if name, err := m.find(t.Context(), "", false); err != nil || name != "shop" {
		t.Errorf("other commands: %q, %v", name, err)
	}
	k.app.Dir = mine.Dir
	if name, err := newMachine(k.app).find(t.Context(), "", true); err != nil || name != "shop" {
		t.Errorf("in its checkout: %q, %v", name, err)
	}
}

func TestUnknownComponents(t *testing.T) {
	k := newDesk(t, quiet)
	s := Spec{Name: "shop", Bundle: bundle.Bundle{
		Catalog:  core.Catalog{Components: map[string]core.Descriptor{"api": {Kind: core.KindService}, "new": {Kind: core.KindService}}},
		Baseline: core.Baseline{Commits: map[string]core.Commit{"api": "c1"}},
	}}
	for name, want := range map[string]string{"nosuch": "no component nosuch; it has: api", "new": "new has no image of main yet"} {
		_, err := newMachine(k.app).assemble(t.Context(), Request{Components: []string{name}}, s, true, &s, nil, nil, &Outcome{})
		if !core.IsReason(err, core.ReasonInvalidRequest) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s in an environment that runs everything: %v", name, err)
		}
	}
	if _, err := newMachine(k.app).assemble(t.Context(), Request{Components: []string{"api"}}, s, true, &s, nil, nil, &Outcome{}); err != nil {
		t.Errorf("a known one: %v", err)
	}
}

func TestThePortStaysTheUsualOne(t *testing.T) {
	k := newDesk(t, quiet)
	other, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	taken := other.Addr().(*net.TCPAddr).Port
	if err := write(k.home.file(portFile), []byte(strconv.Itoa(taken))); err != nil {
		t.Fatal(err)
	}
	k.have(Spec{Name: "shop"})
	k.startDaemon()
	m := newMachine(k.app)
	if err := m.ensure(t.Context(), endpoint{}); err != nil {
		t.Fatal(err)
	}
	now, err := m.status(t.Context())
	if err != nil || now.Port == taken || now.Usual != taken {
		t.Errorf("got %+v, %v", now, err)
	}
	if out := k.out.String(); !strings.Contains(out, "port "+strconv.Itoa(taken)) || !strings.Contains(out, "port "+strconv.Itoa(now.Port)) {
		t.Errorf("nothing says that the addresses changed: %q", out)
	}
	if raw, err := os.ReadFile(k.home.file(portFile)); err != nil || string(raw) != strconv.Itoa(taken) {
		t.Errorf("the usual port is now %q, %v", raw, err)
	}
}

func TestHints(t *testing.T) {
	down := newDesk(t, func([]string) (string, error) { return "", errors.New("no docker") })
	out, _ := down.run("up")
	if !strings.Contains(out, "Docker does not answer") || strings.Contains(out, "named field") {
		t.Errorf("without Docker:\n%s", out)
	}
	k := newDesk(t, quiet)
	for _, args := range [][]string{{"up"}, {"describe"}, {"rm", "--yes"}, {"logs", "api"}, {"describe", "--name", "x"}} {
		if out, code := k.run(args...); code != 1 || strings.Contains(out, "named field") || strings.Contains(out, "with bento ls") {
			t.Errorf("bento local %v: exit %d\n%s", args, code, out)
		}
	}
	served := newDesk(t, quiet)
	served.have(Spec{Name: "one"})
	served.startDaemon()
	if out, code := served.run("logs", "nosuch", "--name", "one"); code != 1 || strings.Contains(out, "with bento ls") || !strings.Contains(out, "with bento local ls") {
		t.Errorf("an error of an ordinary command: exit %d\n%s", code, out)
	}
	m := newMachine(k.app)
	st := core.Status{Reason: core.ReasonHealthTimeout, Hint: core.ReasonHealthTimeout.Info().Hint}
	if m.advise(&st); strings.Contains(st.Hint, "push") || !strings.Contains(st.Hint, "bento local up") {
		t.Errorf("a failed service: %s", st.Hint)
	}
}

func TestAnotherCheckoutTakesOver(t *testing.T) {
	k := newDesk(t, quiet)
	first := repositoryIn(t, filepath.Join(k.app.Dir, "a", "api"), "api")
	second := repositoryIn(t, filepath.Join(k.app.Dir, "b", "api"), "api")
	s := Spec{Name: "shop", Checkouts: []Place{{Dir: first.Dir, Repo: "api"}}, Bundle: bundle.Bundle{
		Catalog: core.Catalog{Components: map[string]core.Descriptor{"api": {Repository: "api"}}}}}
	for _, c := range []checkout.Checkout{first, second} {
		var out Outcome
		now := s
		if _, _, err := newMachine(k.app).checkouts(t.Context(), Request{}, c, &now, &out); err != nil {
			t.Fatal(err)
		}
		said := strings.Join(out.Warnings, "\n")
		if moved := c.Dir != first.Dir; moved != (strings.Contains(said, first.Dir) && strings.Contains(said, second.Dir)) {
			t.Errorf("up in %s says %q", c.Dir, said)
		}
	}
}

func TestTwoRemovalsAtOnce(t *testing.T) {
	k := newDesk(t, quiet)
	own, err := k.home.ownSecrets()
	if err != nil {
		t.Fatal(err)
	}
	defer own.Close()
	s := Spec{Name: "shop", Host: "shop-1"}
	k.have(s)
	var ended atomic.Int32
	f := &fleet{home: k.home, settings: settings{Prefix: "desk", NetworkPool: defaultPool}, person: person(), docker: k.d, own: own.src,
		log: slog.New(slog.DiscardHandler), life: t.Context(), engines: map[string]*engine{}, empty: func() { ended.Add(1) }}
	e, err := f.begin(s) // its first up went no further
	if err != nil {
		t.Fatal(err)
	}
	var all sync.WaitGroup
	for range 2 {
		all.Go(func() { f.retire(e) })
	}
	all.Wait()
	<-e.gone
	if ended.Load() != 1 {
		t.Errorf("the end came %d times", ended.Load())
	}
	if _, err := os.Stat(k.home.env("shop")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("it is still there: %v", err)
	}
}

func TestOneDockerForAll(t *testing.T) {
	at := func(id, host string) func([]string) (string, error) {
		return func(args []string) (string, error) {
			switch strings.Join(args[:min(2, len(args))], " ") {
			case "info --format":
				return id, nil
			case "context inspect":
				return host, nil
			}
			return "", nil
		}
	}
	a := endpoint{ID: "a", Host: "unix:///a"}
	for _, c := range []struct {
		id, host string
		same     bool
	}{{"a", "unix:///a", true}, {"a", "unix:///alias", true}, {"after-a-reset", "unix:///a", true}, {"b", "tcp://b", false}} {
		k := newDesk(t, at(c.id, c.host))
		k.have(Spec{Name: "shop", Docker: a})
		_, err := newMachine(k.app).sameDocker(t.Context())
		if (err == nil) != c.same || err != nil && (!strings.Contains(err.Error(), a.Host) || !strings.Contains(err.Error(), c.host)) {
			t.Errorf("%+v: %v", c, err)
		}
	}

	// The background process was started where another Docker was chosen.
	k := newDesk(t, at("b", "tcp://b"))
	k.have(Spec{Name: "shop", Docker: a})
	k.startDaemon()
	k.want(1, []string{"tcp://b", "unix:///a", "bento local up"}, "describe", "--name", "shop")
}

func TestLogFileHasAnEnd(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.log")
	open := func() *os.File {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	f := open()
	defer f.Close()
	if _, err := io.WriteString(f, strings.Repeat("before\n", 10)); err != nil {
		t.Fatal(err)
	}
	w := newLogFile(f, path, 100)
	for i := range 100 {
		if _, err := io.WriteString(w, "line "+strconv.Itoa(i)+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	now, err := os.ReadFile(path)
	last, err2 := os.ReadFile(path + ".1")
	if err != nil || err2 != nil || len(now) > 120 || len(last) > 120 {
		t.Fatalf("%d and %d bytes, %v, %v", len(now), len(last), err, err2)
	}
	if !strings.HasSuffix(string(now), "line 99\n") || strings.ContainsRune(string(now), 0) {
		t.Errorf("got %q", now)
	}
}
