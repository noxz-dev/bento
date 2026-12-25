package serve

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"bento/internal/blob"
	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/protocol"
	"bento/internal/provider/azuredevops"
	"bento/internal/registry"
	"bento/internal/runner"
	"bento/internal/secret"
	"bento/internal/store"
)

// A restore that cannot finish, here because the operator has not put the key
// back yet, must leave nothing behind that the next start takes for a database
// of its own: the sweep would delete what the snapshot does not know.
func TestRestoreWithoutTheKeyStartsOver(t *testing.T) {
	ctx := t.Context()
	blobs := blob.NewDir(t.TempDir())
	machine := func() *config.Config {
		dir := t.TempDir()
		return &config.Config{DataDir: filepath.Join(dir, "data"), KeyFile: filepath.Join(dir, "key")}
	}

	old := machine()
	st, key, err := openState(ctx, old, blobs)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := secret.New(st, key[0], rand.Reader).Generated(ctx, "k3f9q2", "db"); err != nil {
		t.Fatal(err)
	}
	e := core.Environment{ID: "k3f9q2", Name: "shop", Goal: core.GoalRunning, State: core.StateReady, Revision: 1,
		Applied: core.Applied{Revision: 1, StartedRev: 1, Provisioned: map[string]string{"postgres": "shared|app"}}}
	if err := st.CreateEnvironment(ctx, e, core.Revision{Number: 1}, core.Event{Type: "revision"}); err != nil {
		t.Fatal(err)
	}
	if err := (&blob.Snapshotter{Store: st, Blobs: blobs, Dir: t.TempDir()}).Now(ctx); err != nil {
		t.Fatal(err)
	}
	st.Close()

	fresh := machine()
	if _, _, err := openState(ctx, fresh, blobs); err == nil {
		t.Fatal("restored without the key")
	}
	if entries, _ := os.ReadDir(fresh.DataDir); len(entries) != 0 {
		t.Errorf("left %v", entries)
	}
	if exists(fresh.KeyFile) {
		t.Error("made a new key for an old database")
	}

	// A key made since then reads nothing, and says what is missing.
	other := secret.NewKey()
	if err := secret.SaveKeys(fresh.KeyFile, other); err != nil {
		t.Fatal(err)
	}
	if _, _, err := openState(ctx, fresh, blobs); err == nil || !strings.Contains(err.Error(), "second line") || exists(fresh.Database()) {
		t.Fatalf("restored with another key: %v", err)
	}
	if err := secret.WriteKeys(fresh.KeyFile, other, key[0]); err != nil {
		t.Fatal(err)
	}
	st, again, err := openState(ctx, fresh, blobs)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if len(again) != 2 || string(again[1]) != string(key[0]) {
		t.Error("another key")
	}
	var sweep struct {
		ReportUntil time.Time `json:"report_until"`
		Lost        bool      `json:"lost"`
	}
	raw, _, err := st.KV(ctx, "sweep")
	if err != nil || json.Unmarshal(raw, &sweep) != nil || !sweep.Lost || time.Until(sweep.ReportUntil) < 23*time.Hour {
		t.Errorf("the sweep would delete at once: %s, %v", raw, err)
	}
	if e, err := st.Environment(ctx, e.ID); err != nil || e.Applied.StartedRev != 0 {
		t.Errorf("the environment is not applied again: %+v, %v", e.Applied, err)
	}
}

const smallConfig = `
base_domain: envs.test
insecure_http: true
data_dir: data
git: {kind: azuredevops, url: https://git.test, token_env: BENTO_TEST_UNSET}
registry: {url: registry.test/platform}
auth: {kind: admin-link}
`

func catalogOf(name string) string {
	return "components: {" + name + ": {kind: job, stage: on-demand, image: registry.test/platform/" + name + "}}\n"
}

func put(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// installed writes the two files of an installation.
func installed(t *testing.T) (config, catalog string) {
	dir := t.TempDir()
	config, catalog = filepath.Join(dir, "bento.yaml"), filepath.Join(dir, "catalog.yaml")
	put(t, config, smallConfig)
	put(t, catalog, catalogOf("one"))
	return config, catalog
}

// assembled is the control service of such an installation. Nothing runs yet.
func assembled(t *testing.T, f *files) *System {
	t.Helper()
	if err := os.MkdirAll(f.config().DataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(f.config().Database())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	key := secret.NewKey()
	none := func() (string, error) { return "", nil }
	git, err := azuredevops.New(f.config().Git, none)
	if err != nil {
		t.Fatal(err)
	}
	s, err := Assemble(Parts{
		Config: f.config, Central: f.central, Store: st, Blobs: blob.NewDir(t.TempDir()), Secrets: secret.New(st, key, rand.Reader),
		Provider: git, Registry: registry.New(f.config().Registry, none), Files: f.now,
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

var admin = core.Identity{Kind: core.IdentityUser, ID: "root@example.test", Admin: true}

func TestChangedFilesAreTakenOver(t *testing.T) {
	path, catalogPath := installed(t)
	synctest.Test(t, func(t *testing.T) {
		f, err := openFiles(path)
		if err != nil {
			t.Fatal(err)
		}
		takes := func(when, component string) {
			t.Helper()
			time.Sleep(6 * time.Second)
			synctest.Wait()
			if _, ok := f.central().Components[component]; !ok || f.now().Error != "" || len(f.now().Restart) > 0 {
				t.Errorf("%s: components %v, %+v", when, f.central().Components, f.now())
			}
		}
		put(t, catalogPath, catalogOf("during-the-start"))
		go f.watch(t.Context(), func() {})
		takes("an edit before the first look", "during-the-start")

		os.Remove(path)
		os.Remove(catalogPath)
		time.Sleep(6 * time.Second)
		if f.now().Error == "" {
			t.Error("nothing is said about missing files")
		}
		put(t, path, smallConfig)
		put(t, catalogPath, catalogOf("put-back"))
		takes("both files were missing", "put-back")

		other := filepath.Join(filepath.Dir(path), "other.yaml")
		put(t, path, smallConfig+"catalog: other.yaml\n")
		time.Sleep(6 * time.Second)
		if f.now().Error == "" {
			t.Error("nothing is said about another catalog that is missing")
		}
		put(t, other, catalogOf("other"))
		takes("another catalog", "other")
		put(t, other, catalogOf("other-edited"))
		takes("an edit of the other catalog", "other-edited")
	})
}

func TestNewQuotasAreShown(t *testing.T) {
	path, _ := installed(t)
	synctest.Test(t, func(t *testing.T) {
		f, err := openFiles(path)
		if err != nil {
			t.Fatal(err)
		}
		s := assembled(t, f)
		bot, err := s.Control.CreateToken(t.Context(), admin, core.TokenRequest{Kind: core.IdentityAgent, ID: "bot"})
		if err != nil {
			t.Fatal(err)
		}
		go f.watch(t.Context(), func() {})
		put(t, path, smallConfig+"quotas: {agents: {max_lifetime: 100h}}\n")
		time.Sleep(6 * time.Second)

		r := httptest.NewRequest("GET", "http://bento.envs.test/api/v1/me", nil)
		r.Header.Set("Authorization", "Bearer "+bot.Token)
		w := httptest.NewRecorder()
		s.Proxy.ServeHTTP(w, r)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"max_lifetime":"100h`) {
			t.Errorf("status %d: %s", w.Code, w.Body)
		}
	})
}

func TestARevokedHostIsCutOff(t *testing.T) {
	path, _ := installed(t)
	f, err := openFiles(path)
	if err != nil {
		t.Fatal(err)
	}
	s := assembled(t, f)
	ctx, cancel := context.WithCancel(t.Context())
	srv := httptest.NewUnstartedServer(s.Proxy)
	srv.Config.BaseContext = func(net.Listener) context.Context { return ctx }
	srv.Start()
	defer srv.Close()
	defer cancel()
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, network, srv.Listener.Addr().String())
	}}}
	const control = "http://bento.envs.test"

	var token string
	join := func() {
		t.Helper()
		once, err := s.Control.CreateToken(ctx, admin, core.TokenRequest{Kind: core.IdentityRunner, ID: "h1"})
		if err != nil {
			t.Fatal(err)
		}
		host, err := runner.Join(ctx, runner.JoinOptions{ControlURL: control, Token: once.Token, TokenFile: filepath.Join(t.TempDir(), "token"), Insecure: true, HTTPClient: client})
		if err != nil {
			t.Fatal(err)
		}
		token = host.Token
	}
	join()
	dial := protocol.WebSocketDialer(control, "1.0.0", func() (string, error) { return token, nil }, client)
	hello := protocol.Hello{Info: core.HostInfo{ID: "h1", Version: "1.0.0"}, Session: "p1"}
	open := func(kind string) *protocol.Session {
		t.Helper()
		conn, err := dial(ctx, kind)
		if err != nil {
			t.Fatal(err)
		}
		session := protocol.Server(conn)
		t.Cleanup(session.Close)
		return session
	}
	connected := open(protocol.KindControl)
	go connected.Serve(ctx, map[string]protocol.Handler{
		protocol.MethodApply: protocol.Unary(func(context.Context, core.ApplyRequest) (core.ApplyResult, error) { return core.ApplyResult{}, nil }),
	})
	if err := connected.Call(ctx, protocol.MethodHello, hello, nil); err != nil {
		t.Fatal(err)
	}
	h, _ := s.Pool.Runner("h1")
	if _, err := h.Apply(ctx, core.ApplyRequest{}); err != nil {
		t.Fatal(err)
	}
	opening := open(protocol.KindTunnel)

	// The host has asked for its next token and not used it yet.
	renewal, err := http.NewRequestWithContext(ctx, "POST", control+protocol.RenewPath, strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	renewal.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(renewal)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("%v, %v", resp, err)
	}
	resp.Body.Close()

	tokens, err := s.Control.Tokens(ctx, admin)
	if err != nil || len(tokens) != 2 {
		t.Fatalf("%v, %v", tokens, err)
	}
	if err := s.Control.DeleteToken(ctx, admin, tokens[0].ID); err != nil {
		t.Fatal(err)
	}
	if left, err := s.Control.Tokens(ctx, admin); err != nil || len(left) > 0 {
		t.Errorf("tokens left: %v, %v", left, err)
	}
	if _, err := h.Apply(ctx, core.ApplyRequest{}); !core.IsReason(err, core.ReasonRunnerUnavailable) {
		t.Errorf("a revoked host still gets work: %v", err)
	}
	if err := opening.Call(ctx, protocol.MethodHello, hello, nil); !core.IsReason(err, core.ReasonUnauthorized) {
		t.Errorf("a connection from before the revocation is accepted: %v", err)
	}
	if _, err := dial(ctx, protocol.KindControl); !core.IsReason(err, core.ReasonUnauthorized) {
		t.Errorf("a revoked host connects again: %v", err)
	}

	// Removing a host ends what it has open besides the control connection.
	join()
	if err := s.Control.Store.SaveHost(ctx, core.Host{HostInfo: hello.Info}); err != nil {
		t.Fatal(err)
	}
	tunnel := open(protocol.KindTunnel)
	if err := tunnel.Call(ctx, protocol.MethodHello, hello, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Control.RemoveHost(ctx, admin, "h1"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-tunnel.Done():
	case <-time.After(10 * time.Second):
		t.Error("a removed host keeps its tunnel")
	}
}
