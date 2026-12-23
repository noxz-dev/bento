package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"bento/internal/config"
)

func TestAdminLinkSaysHowToReachTheServer(t *testing.T) {
	f := setup(t)
	cfg := f.server(func(c *config.Config) { c.ControlHost, c.Listen = "bento.test:443", "0.0.0.0:8443" })
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	f.app.Lookup = func(context.Context, string) ([]string, error) { return nil, errors.New("no such host") }
	catalog := filepath.Join(filepath.Dir(cfg.Certificate.Cert), "catalog.yaml")
	write(t, catalog, "components:\n  auth:\n    scope: shared\n    image: registry.test/platform/auth\n    shared: { port: 80, authorize: /check, redeem: /redeem, sign_in: 'http://sso.test:8091/start' }\n")
	ask := func() access {
		var a access
		if err := json.Unmarshal([]byte(f.run(0, "admin-link", "--json")), &a); err != nil {
			t.Fatal(err)
		}
		return a
	}
	a := ask()
	want := []route{{"bento.test:443", "127.0.0.1:8443", false}, {"*.envs.test:443", "127.0.0.1:8443", false}, {"sso.test:8091", "127.0.0.1:8091", true}}
	if len(a.Routes) != 3 || a.Routes[0] != want[0] || a.Routes[1] != want[1] || a.Routes[2] != want[2] {
		t.Errorf("routes %+v", a.Routes)
	}
	if !strings.HasPrefix(a.Link, "https://bento.test/auth/admin?token=") || a.Certificate != read(t, cfg.Certificate.Cert) || strings.Contains(a.Certificate, "PRIVATE") {
		t.Errorf("%+v", a)
	}

	// The link is the way in when something is broken.
	write(t, catalog, "components: [")
	if a := ask(); a.Link == "" || len(a.Routes) != 2 {
		t.Errorf("with a broken catalog: %+v", a)
	}
}

// opened runs bento open against a server that answers with a, and returns the
// command lines of ssh and the browser and the page the browser started with.
func opened(t *testing.T, f *fixture, a access, want int) (ssh, browser []string, page string) {
	t.Helper()
	raw, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	f.exec = func(string) (string, error) { return "Welcome!\n" + string(raw), nil }
	f.app.Start = func(ctx context.Context, _ io.Writer, name string, args ...string) (func() error, error) {
		if name != "ssh" {
			browser = args
			raw, err := os.ReadFile(args[len(args)-1])
			page = string(raw)
			return func() error { return nil }, err
		}
		ssh = args
		for i, arg := range args {
			if arg == "-L" {
				parts := strings.SplitN(args[i+1], ":", 3)
				l, err := net.Listen("tcp", parts[0]+":"+parts[1])
				if err != nil {
					return nil, err
				}
				context.AfterFunc(ctx, func() { l.Close() })
			}
		}
		return func() error { <-ctx.Done(); return ctx.Err() }, nil
	}
	f.run(want, "open", "ada@server", "--browser", "chrome")
	return ssh, browser, page
}

func TestOpen(t *testing.T) {
	f := setup(t)
	cfg := f.server(nil)
	reachable, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer reachable.Close()
	const link = "https://bento.envs.test/auth/admin?token=bento_secret"
	a := access{Link: link, Certificate: read(t, cfg.Certificate.Cert), Routes: []route{
		{Address: "bento.envs.test:443", Dial: "127.0.0.1:443"}, {Address: "*.envs.test:443", Dial: "127.0.0.1:443"},
		{Address: "sso.invalid:8091", Dial: "127.0.0.1:8091", Direct: true}, {Address: reachable.Addr().String(), Dial: "10.0.0.1:80", Direct: true},
	}}
	ssh, browser, page := opened(t, f, a, 0)
	line, flags := strings.Join(ssh, " "), strings.Join(browser, " ")
	contains(t, line, ":127.0.0.1:443", ":127.0.0.1:8091", "-- ada@server")
	contains(t, flags, "MAP bento.envs.test:443 127.0.0.1:", "MAP *.envs.test:443 127.0.0.1:", "MAP sso.invalid:8091 127.0.0.1:", "--ignore-certificate-errors-spki-list=")
	if strings.Contains(line, "10.0.0.1") || strings.Contains(flags, reachable.Addr().String()) {
		t.Error("an address that answers by itself was tunnelled")
	}
	if strings.Contains(flags+line+f.out.String()+f.err.String(), "bento_secret") {
		t.Error("the sign-in link is visible outside the browser")
	}
	contains(t, page, link)
	if _, err := os.Stat(filepath.Dir(browser[len(browser)-1])); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the browser profile is still there: %v", err)
	}

	if _, browser, _ = opened(t, f, access{Link: link, Routes: a.Routes[:1]}, 0); strings.Contains(strings.Join(browser, " "), "spki") {
		t.Error("certificate errors are ignored without a certificate to compare with")
	}
	if ssh, _, _ := opened(t, f, access{Link: link}, 1); ssh != nil {
		t.Error("a tunnel was opened to an old server")
	}
	contains(t, f.err.String(), "Update bento on ada@server")

	f.exec = func(string) (string, error) { return "", errors.New("ssh: sudo: a password is required") }
	f.run(1, "open", "server", "--browser", "chrome")
	contains(t, f.err.String(), "NOPASSWD")
}

func TestOpenReportsATunnelThatDoesNotOpen(t *testing.T) {
	f := setup(t)
	f.exec = func(string) (string, error) {
		return `{"link":"https://b.test/auth/admin?token=x","routes":[{"address":"b.test:443","dial":"127.0.0.1:443"}]}`, nil
	}
	f.app.Start = func(_ context.Context, _ io.Writer, name string, _ ...string) (func() error, error) {
		if name != "ssh" {
			t.Error("the browser was started")
		}
		return func() error { return errors.New("exit status 255") }, nil
	}
	f.run(1, "open", "server", "--browser", "chrome")
	contains(t, f.err.String(), "the tunnel to server did not open")
}

func TestStartedProgramsEndWithTheContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	wait, err := startCommand(ctx, io.Discard, "sleep", "60")
	if err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	cancel()
	if err := wait(); err == nil || time.Since(began) > 4*time.Second {
		t.Errorf("%v after %s", err, time.Since(began))
	}
}

func TestAHelperThatStaysDoesNotHoldUpTheEnd(t *testing.T) {
	wait, err := startCommand(t.Context(), io.Discard, "sh", "-c", "sleep 8 &")
	if err != nil {
		t.Fatal(err)
	}
	if err := wait(); err != nil {
		t.Error(err)
	}
}
