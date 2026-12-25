package cli

import (
	"bytes"
	"context"
	"debug/elf"
	"encoding/binary"
	"errors"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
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
	t.Cleanup(func() { // an update ignores these signals, and signal.Reset does not undo that
		c := make(chan os.Signal, 1)
		signal.Notify(c, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGPIPE)
		signal.Stop(c)
	})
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

func TestAnUpdateThatDoesNotStayUpIsTakenBack(t *testing.T) {
	for _, state := range []string{"ActiveState=activating\nNRestarts=0", "ActiveState=active\nNRestarts=2"} {
		f, _, binary := installed(t)
		f.exec = func(line string) (string, error) {
			if strings.HasPrefix(line, "systemctl show ") && read(t, binary) != "the old program" {
				return state, nil
			}
			return "", nil
		}
		contains(t, f.run(1, "update", "--yes"), "bento.service does not stay up")
		if read(t, binary) != "the old program" {
			t.Error("the new program stays")
		}
	}
}

func TestUpdateNeedsRootToReadTheConfig(t *testing.T) {
	f, _, _ := installed(t)
	f.app.Euid = 501
	for _, args := range [][]string{{"update"}, {"update", "--dry-run"}} {
		f.run(1, args...)
		contains(t, f.err.String(), "sudo")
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

	header := elf.Header64{Type: uint16(elf.ET_EXEC), Machine: uint16(elf.EM_X86_64), Version: uint32(elf.EV_CURRENT)}
	copy(header.Ident[:], elf.ELFMAG+"\x02\x01\x01") // 64 bits, little endian
	var program bytes.Buffer
	if err := binary.Write(&program, binary.LittleEndian, header); err != nil {
		t.Fatal(err)
	}
	write(t, file, program.String())
	f.exec = func(line string) (string, error) {
		switch {
		case strings.HasSuffix(line, "uname -sm"):
			return "Linux x86_64", nil
		case strings.Contains(line, "mktemp"):
			return "/tmp/bento-update.12345678", nil
		case strings.Contains(line, "--dry-run"):
			return "bento update will go from a to b\n\nNothing was changed.", nil
		}
		return "bento b runs.", nil
	}
	contains(t, f.run(0, "update", "server", "--file", file, "--yes"), "a to b", "bento b runs")
	copied, removed := "scp -q -- "+file+" server:/tmp/bento-update.12345678/bento", "ssh -- server rm -rf -- /tmp/bento-update.12345678"
	if !f.ran(copied) || !f.ran(removed) {
		t.Errorf("%q", f.commands)
	}
	f.commands = nil
	f.interrupted(130, copied, "update", "server", "--file", file, "--yes")
	if !f.ran(removed) {
		t.Errorf("the program stays there after an interruption: %q", f.commands)
	}
}

// interrupted runs a command and presses Ctrl-C when it runs the program line.
func (f *fixture) interrupted(want int, line string, args ...string) {
	f.t.Helper()
	ctx, cancel := context.WithCancel(f.t.Context())
	defer cancel()
	answer := f.exec
	f.exec = func(l string) (string, error) {
		if l == line {
			cancel()
		}
		return answer(l)
	}
	f.out.Reset()
	f.err.Reset()
	if got := f.app.Run(ctx, args); got != want {
		f.t.Fatalf("bento %s: exit %d, want %d\n%s%s", strings.Join(args, " "), got, want, f.out, f.err)
	}
}

func TestAnInterruptBreaksNoUpdate(t *testing.T) {
	const restart = "systemctl restart bento.service"
	t.Run("the new version works", func(t *testing.T) {
		f, _, binary := installed(t)
		f.interrupted(0, "systemctl stop bento.service", "update", "--yes")
		if sum, _ := build.SumFile(binary); sum != build.ID() || !f.ran(restart) {
			t.Errorf("the update stopped halfway: %q", f.commands)
		}
	})
	t.Run("the new version fails", func(t *testing.T) {
		f, cfg, binary := installed(t)
		f.exec = func(line string) (string, error) {
			if line == restart && read(t, binary) != "the old program" {
				kv(t, cfg, "broken", "yes")
				return "", errors.New("exit status 1")
			}
			return "", nil
		}
		f.interrupted(1, restart, "update", "--yes")
		contains(t, f.err.String(), "taken back")
		if read(t, binary) != "the old program" || kv(t, cfg, "broken", "") != "" || f.commands[len(f.commands)-1] != "systemctl show --property=ActiveState,NRestarts bento-runner.service" {
			t.Errorf("not everything is as before: %q", f.commands)
		}
	})
	t.Run("the terminal signals systemctl too", func(t *testing.T) {
		f, _, _ := installed(t)
		f.exec = func(line string) (string, error) {
			if line == restart {
				return runCommand(t.Context(), "", "sh", "-c", "kill -INT $$; kill -HUP $$")
			}
			return "", nil
		}
		f.run(0, "update", "--yes")
	})
	t.Run("the key changes", func(t *testing.T) {
		f, cfg := withKey(t)
		value(t, cfg, "a long licence")
		f.interrupted(0, "systemctl stop bento.service", "secret", "rotate-key", "--yes")
		if !f.ran(restart) || value(t, cfg, "") != "a long licence" {
			t.Errorf("%q", f.commands)
		}
	})
}

func TestTheDatabaseOfAServiceThatDoesNotStopStays(t *testing.T) {
	f, cfg, binary := installed(t)
	stops, state := 0, "active"
	f.exec = func(line string) (string, error) {
		switch {
		case line == "systemctl restart bento.service" && read(t, binary) != "the old program":
			kv(t, cfg, "newer", "yes")
			return "", errors.New("exit status 1")
		case line == "systemctl stop bento.service":
			if stops++; stops > 1 {
				return "", errors.New("exit status 1")
			}
		case line == "systemctl show --property=ActiveState bento.service":
			return "ActiveState=" + state, nil
		}
		return "", nil
	}
	f.run(1, "update", "--yes")
	contains(t, f.err.String(), "the way back failed", backupDir)
	if kv(t, cfg, "newer", "") != "yes" || read(t, binary) == "the old program" {
		t.Error("something changed under a service that runs")
	}

	stops, state = 0, "failed" // it has nothing to stop
	write(t, binary, "the old program")
	f.run(1, "update", "--yes")
	contains(t, f.err.String(), "taken back")
}
