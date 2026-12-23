package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"bento/internal/build"
	"bento/internal/config"
	"bento/internal/store"
)

// installed is a server with an older bento, whose database a real store wrote.
func installed(t *testing.T) (*fixture, *config.Config, string) {
	f := setup(t)
	cfg := f.server(nil)
	f.run(0, "install", "--yes", "--no-start", "--binary", "/usr/local/bin/bento")
	binary := f.app.path("/usr/local/bin/bento")
	write(t, binary, "the old program")
	st, err := store.Open(filepath.Join(cfg.DataDir, "bento.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetKV(t.Context(), "before", []byte("yes")); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	f.commands = nil
	return f, cfg, binary
}

func kv(t *testing.T, cfg *config.Config, key string, set string) string {
	t.Helper()
	st, err := store.Open(filepath.Join(cfg.DataDir, "bento.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if set != "" {
		if err := st.SetKV(t.Context(), key, []byte(set)); err != nil {
			t.Fatal(err)
		}
	}
	v, _, err := st.KV(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	return string(v)
}

func TestUpdateReplacesTheProgramAndComesBack(t *testing.T) {
	f, cfg, binary := installed(t)
	contains(t, f.run(0, "update", "--dry-run"), "keep a copy of the database", "Nothing was changed")
	if read(t, binary) != "the old program" || f.ran("systemctl stop") {
		t.Fatal("a dry run changed something")
	}
	contains(t, f.run(0, "update", "--yes"), "runs")
	if sum, err := build.SumFile(binary); err != nil || sum != build.ID() {
		t.Errorf("the installed program is %s, %v", sum, err)
	}
	if !f.ran("systemctl stop bento.service") || !f.ran("systemctl restart bento.service") || !f.ran("systemctl restart bento-runner.service") {
		t.Errorf("%q", f.commands)
	}
	contains(t, f.run(0, "update", "--yes"), "installed already")

	kv(t, cfg, "after", "yes")
	contains(t, f.run(0, "update", "--rollback", "--yes"), "The database stays as it is")
	if read(t, binary) != "the old program" || kv(t, cfg, "after", "") != "yes" {
		t.Error("the rollback lost something")
	}
	f.run(0, "update", "--rollback", "--yes") // forward again
	if sum, _ := build.SumFile(binary); sum != build.ID() {
		t.Error("the second rollback does not lead forward")
	}
}

func TestAFailedUpdateIsTakenBack(t *testing.T) {
	f, cfg, binary := installed(t)
	f.exec = func(line string) (string, error) {
		if line == "systemctl restart bento.service" && read(t, binary) != "the old program" {
			kv(t, cfg, "broken", "yes") // what the new version wrote before it failed
			return "", errors.New("exit status 1")
		}
		return "", nil
	}
	f.run(1, "update", "--yes")
	contains(t, f.err.String(), "taken back")
	if read(t, binary) != "the old program" || kv(t, cfg, "before", "") != "yes" || kv(t, cfg, "broken", "") != "" {
		t.Error("not everything is as before")
	}
}

func TestUpdateRefusesAConfigThatDoesNotFit(t *testing.T) {
	f, _, binary := installed(t)
	path := f.app.path("/etc/bento/bento.yaml")
	write(t, path, read(t, path)+"\nno_such_setting: 1\n")
	f.run(1, "update", "--yes")
	contains(t, f.err.String(), "no_such_setting", "Nothing was changed")
	if read(t, binary) != "the old program" || f.ran("systemctl stop") {
		t.Error("something changed")
	}
}

func TestUpdateOverSSH(t *testing.T) {
	f := setup(t)
	file := filepath.Join(t.TempDir(), "bento-linux")
	write(t, file, "no program")
	f.run(1, "update", "server", "--file", file, "--yes")
	contains(t, f.err.String(), "is not a Linux program")
	if f.ran("ssh") {
		t.Error("connected for nothing")
	}

	exe, err := os.Executable()
	if arch, elfErr := linuxArch(exe); err == nil && elfErr == nil { // only on Linux
		machine := map[string]string{"amd64": "Linux x86_64", "arm64": "Linux aarch64"}[arch]
		f.exec = func(line string) (string, error) {
			switch {
			case strings.HasSuffix(line, "uname -sm"):
				return machine, nil
			case strings.Contains(line, "mktemp"):
				return "/tmp/bento-update.12345678", nil
			case strings.Contains(line, "--dry-run"):
				return "bento update will go from a to b\n\nNothing was changed.", nil
			}
			return "bento b runs.", nil
		}
		contains(t, f.run(0, "update", "server", "--file", exe, "--yes"), "a to b", "bento b runs")
		if !f.ran("scp -q -- "+exe+" server:/tmp/bento-update.12345678/bento") || !f.ran("ssh -- server rm -rf -- /tmp/bento-update.12345678") {
			t.Errorf("%q", f.commands)
		}
	}
}
