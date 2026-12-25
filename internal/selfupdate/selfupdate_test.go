package selfupdate

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"bento/internal/build"
	"bento/internal/protocol"
)

// setup has the test program as the installed one.
func setup(t *testing.T) *Updater {
	t.Helper()
	t.Setenv(installedEnv, "")
	u, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func prepare(t *testing.T, u *Updater, base string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(u.Dir, "update"), 0o700); err != nil {
		t.Fatal(err)
	}
	const text = "a new program"
	sum, err := build.Sum(strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(u.path(sum), []byte(text), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := u.save(state{program: program{sum, "0.2.0"}, Base: base}); err != nil {
		t.Fatal(err)
	}
	return sum
}

func (u *Updater) must(t *testing.T) state {
	t.Helper()
	s, ok, err := u.load()
	if err != nil || !ok {
		t.Fatalf("no state: %v", err)
	}
	return s
}

func TestAnUpdateThatNeverConnectsIsTakenBack(t *testing.T) {
	u := setup(t)
	if _, ok, err := u.next(); err != nil || ok {
		t.Fatalf("without an update: %v, %v", ok, err)
	}
	sum := prepare(t, u, build.ID())
	for i := range maxTries {
		if s, ok, err := u.next(); err != nil || !ok || s.Build != sum {
			t.Fatalf("start %d: %+v, %v, %v", i+1, s, ok, err)
		}
	}
	if _, ok, err := u.next(); err != nil || ok || !strings.Contains(u.Problem(), "0.2.0") {
		t.Errorf("after too many starts: %v, %v, %q", ok, err, u.Problem())
	}
	if _, ok, _ := u.next(); ok {
		t.Error("it is tried again")
	}
}

func TestAGoodUpdateStays(t *testing.T) {
	u := setup(t)
	prepare(t, u, build.ID())
	s := u.must(t)
	s.Good = true
	if err := u.save(s); err != nil {
		t.Fatal(err)
	}
	for range maxTries + 2 {
		if _, ok, err := u.next(); err != nil || !ok {
			t.Fatalf("%v, %v", ok, err)
		}
	}
}

func TestAFailedUpdateReturnsToTheLastOneThatWorked(t *testing.T) {
	u := setup(t)
	before := prepare(t, u, build.ID())
	s := u.must(t)
	s.Previous, s.program = s.program, program{strings.Repeat("a", 64), "0.3.0"}
	if err := u.save(s); err != nil {
		t.Fatal(err)
	}
	for range 2 { // the new file is missing, which is found at once; the old one stays in use
		if s, ok, err := u.next(); err != nil || !ok || s.Build != before {
			t.Fatalf("%+v, %v, %v", s, ok, err)
		}
	}
	if !strings.Contains(u.Problem(), "0.3.0") {
		t.Errorf("problem %q", u.Problem())
	}
	if err := os.Remove(u.path(before)); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := u.next(); err != nil || ok {
		t.Errorf("without either: %v, %v", ok, err)
	}
}

func TestTheInstalledProgramWinsWhenItWasReplaced(t *testing.T) {
	u := setup(t)
	prepare(t, u, "another installed program")
	if _, ok, err := u.next(); err != nil || ok {
		t.Fatalf("%v, %v", ok, err)
	}
	if _, ok, _ := u.load(); ok {
		t.Error("the old update is still there")
	}
}

func TestADamagedProgramIsNotStarted(t *testing.T) {
	u := setup(t)
	sum := prepare(t, u, build.ID())
	if err := os.WriteFile(u.path(sum), []byte("something else"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := u.next(); err != nil || ok || u.Problem() == "" {
		t.Errorf("%v, %v, %q", ok, err, u.Problem())
	}
}

func TestADamagedRecordIsReported(t *testing.T) {
	u := setup(t)
	prepare(t, u, build.ID())
	if err := os.WriteFile(u.path("state.json"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := u.next(); err != nil || ok || !strings.Contains(u.Problem(), "cannot be read") {
		t.Errorf("%v, %v, %q", ok, err, u.Problem())
	}
}

func TestFetch(t *testing.T) {
	if !Supported() {
		t.Skip("needs linux")
	}
	u := setup(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != protocol.ProgramPath || r.Header.Get("Authorization") != "Bearer token" || r.URL.Query().Get("platform") != build.Platform {
			t.Errorf("%s %v", r.URL, r.Header)
		}
		_, _ = w.Write([]byte("a new program"))
	}))
	defer server.Close()
	sum, _ := build.Sum(strings.NewReader("a new program"))
	if err := u.Fetch(t.Context(), server.Client(), server.URL, "token", protocol.Update{Build: strings.Repeat("0", 64)}); err == nil {
		t.Error("another program was accepted")
	}
	if err := u.Fetch(t.Context(), server.Client(), server.URL, "token", protocol.Update{Build: sum, Version: "0.2.0"}); err != nil {
		t.Fatal(err)
	}
	if s := u.must(t); s.Build != sum || s.Base != build.ID() {
		t.Errorf("%+v", s)
	}
}
