package runner_test

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/observe"
	"bento/internal/pool"
	"bento/internal/protocol"
	"bento/internal/runner"
)

// fakeDocker answers commands from a table of prefixes and records them.
type fakeDocker struct {
	mu      sync.Mutex
	calls   []runner.Command
	answers map[string]func(c runner.Command) (string, error) // by the start of the arguments
}

func (f *fakeDocker) Run(ctx context.Context, c runner.Command) error {
	line := strings.Join(c.Args, " ")
	if strings.HasPrefix(line, "events ") {
		<-ctx.Done()
		return ctx.Err()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	f.mu.Lock()
	f.calls = append(f.calls, c)
	best := ""
	for prefix := range f.answers {
		if strings.HasPrefix(line, prefix) && len(prefix) > len(best) {
			best = prefix
		}
	}
	answer := f.answers[best]
	f.mu.Unlock()
	if answer == nil {
		return nil
	}
	out, err := answer(c)
	if c.Stdout != nil {
		io.WriteString(c.Stdout, out)
	}
	return cmp.Or(ctx.Err(), err)
}

func (f *fakeDocker) called(prefix string) []runner.Command {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []runner.Command
	for _, c := range f.calls {
		if strings.HasPrefix(strings.Join(c.Args, " "), prefix) {
			out = append(out, c)
		}
	}
	return out
}

func says(s string) func(runner.Command) (string, error) {
	return func(runner.Command) (string, error) { return s, nil }
}

func fails(stderr string) func(runner.Command) (string, error) {
	return func(runner.Command) (string, error) { return "", &runner.ExitError{Code: 1, Stderr: stderr} }
}

func fakeOptions(t *testing.T, d *fakeDocker) runner.Options {
	return runner.Options{
		DataDir: t.TempDir(), HostID: "h1", Version: "1.0.0", Docker: d, SkipChecks: true, HostRoutes: noRoutes,
		Dial: func(context.Context, string) (net.Conn, error) { return nil, errors.New("no route to control") },
	}
}

func noRoutes(context.Context) ([]netip.Prefix, error) { return nil, nil }

// connect runs a runner on a fake docker and returns control's view of it.
func connect(t *testing.T, opts runner.Options) core.Runner {
	t.Helper()
	return connectTo(t.Context(), t, newArchive(), opts)
}

func connectTo(ctx context.Context, t *testing.T, a *archive, opts runner.Options) core.Runner {
	t.Helper()
	p := pool.New(nil, a, protocol.DevVersion, nil)
	var wg sync.WaitGroup
	opts.Dial = func(_ context.Context, kind string) (net.Conn, error) {
		x, y := net.Pipe()
		wg.Go(func() { p.Serve(ctx, "h1", kind, y) })
		return x, nil
	}
	wg.Go(func() {
		if err := runner.Run(ctx, opts); !errors.Is(err, context.Canceled) {
			t.Errorf("run: %v", err)
		}
	})
	t.Cleanup(wg.Wait)
	a.eventually(t, "the runner to connect", func() bool { return len(a.hosts) > 0 })
	r, _ := p.Runner("h1")
	return r
}

func compose(image string) []byte {
	return fmt.Appendf(nil, `services:
  api:
    image: %s
    labels: {bento.prefix: env, bento.env: k3f9q2}
    environment:
      TOKEN: ${BENTO_api__TOKEN}
      PRICE: $${BENTO_api__NOT_A_VARIABLE}
`, image)
}

func TestAlertWhenControlIsSilent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var alerts []string
		start := time.Now()
		opts := fakeOptions(t, &fakeDocker{})
		var logged bytes.Buffer
		before := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelError})))
		defer slog.SetDefault(before)
		opts.Alerts = &observe.Webhook{URL: "http://chat.example.com/hook/secret", Client: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			var body struct{ Text string }
			json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			defer mu.Unlock()
			alerts = append(alerts, fmt.Sprintf("%s %s", time.Since(start).Truncate(time.Minute), body.Text))
			if len(alerts) == 1 {
				return nil, errors.New("the webhook is down too")
			}
			return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
		})}}
		p := pool.New(nil, newArchive(), "1.0.0", nil)
		ctx, cancel := context.WithCancel(t.Context())
		var wg sync.WaitGroup
		opts.Dial = func(_ context.Context, kind string) (net.Conn, error) {
			if time.Since(start) < 10*time.Minute {
				return nil, errors.New("no route to control")
			}
			x, y := net.Pipe()
			wg.Go(func() { p.Serve(ctx, "h1", kind, y) })
			return x, nil
		}
		wg.Go(func() { runner.Run(ctx, opts) })
		time.Sleep(20 * time.Minute)
		cancel()
		wg.Wait()
		if len(alerts) != 3 || !strings.HasPrefix(alerts[0], "2m0s") || !strings.HasPrefix(alerts[1], "3m0s") || !strings.HasPrefix(alerts[2], "10m0s") {
			t.Fatalf("alerts: %q", alerts)
		}
		if !strings.Contains(alerts[1], "h1") || !strings.Contains(alerts[1], "no route to control") || !strings.Contains(alerts[2], "again") {
			t.Errorf("alerts: %q", alerts)
		}
		if !strings.Contains(logged.String(), "the webhook is down too") || strings.Contains(logged.String(), "hook/secret") {
			t.Errorf("the log has no failure, or the address of the webhook: %s", &logged)
		}
	})
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPullUsesALoginOfItsOwn(t *testing.T) {
	const image = "registry.internal/platform/api@sha256:aaaa"
	var configs []string
	have := map[string]bool{}
	d := &fakeDocker{answers: map[string]func(runner.Command) (string, error){
		"image inspect": func(c runner.Command) (string, error) {
			if ref := c.Args[len(c.Args)-1]; !have[ref] {
				return "", &runner.ExitError{Code: 1, Stderr: "Error: No such image: " + ref}
			}
			return "sha256:id", nil
		},
		"pull": func(c runner.Command) (string, error) {
			have[c.Args[len(c.Args)-1]] = true
			for _, e := range c.Env {
				if dir, ok := strings.CutPrefix(e, "DOCKER_CONFIG="); ok {
					raw, err := os.ReadFile(filepath.Join(dir, "config.json"))
					if err != nil {
						return "", err
					}
					configs = append(configs, dir, string(raw))
				}
			}
			return "", nil
		},
	}}
	opts := fakeOptions(t, d)
	opts.Registry = config.Registry{URL: "registry.internal/platform", User: "robot", TokenFile: filepath.Join(t.TempDir(), "token")}
	if err := os.WriteFile(opts.Registry.TokenFile, []byte("pull-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := connect(t, opts)

	req := core.ApplyRequest{
		Project: core.Project{Name: "env-login-k3f9q2", Env: "k3f9q2", Revision: 1, Compose: compose(image)},
		Values:  core.Values{"api": {"TOKEN": {V: "value-of-token", Sensitive: true}}},
	}
	if _, err := r.Apply(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if len(configs) != 2 {
		t.Fatalf("configurations: %v", configs)
	}
	if want := base64.StdEncoding.EncodeToString([]byte("robot:pull-token")); !strings.Contains(configs[1], want) || !strings.Contains(configs[1], `"registry.internal"`) {
		t.Errorf("login: %s", configs[1])
	}
	if _, err := os.Stat(configs[0]); !os.IsNotExist(err) {
		t.Error("the login is still on disk")
	}
	for _, c := range d.called("") {
		if line := strings.Join(c.Args, " "); strings.Contains(line, "pull-token") || strings.Contains(line, "value-of-token") {
			t.Errorf("a secret is in the arguments: %s", line)
		}
	}
	up := d.called("compose")
	if !slices.ContainsFunc(up, func(c runner.Command) bool { return slices.Contains(c.Env, "BENTO_api__TOKEN=value-of-token") }) {
		t.Error("compose did not get the value in its environment")
	}

	req.Project.Compose, req.Project.Revision = compose("postgres:17-alpine"), 2
	if _, err := r.Apply(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if len(configs) != 2 {
		t.Error("an image from elsewhere was pulled with the registry's login")
	}
}

func TestImagesWithoutARegistryLogin(t *testing.T) {
	var pulled []runner.Command
	d := &fakeDocker{answers: map[string]func(runner.Command) (string, error){
		"image inspect": func(c runner.Command) (string, error) {
			if len(pulled) > 0 {
				return "sha256:id", nil
			}
			return "", &runner.ExitError{Code: 1, Stderr: "Error: No such image"}
		},
		"pull": func(c runner.Command) (string, error) { pulled = append(pulled, c); return "", nil },
	}}
	opts := fakeOptions(t, d)
	opts.Registry = config.Registry{URL: "registry.internal/platform"}
	r := connect(t, opts)
	req := core.ApplyRequest{
		Project: core.Project{Name: "env-local-k3f9q2", Env: "k3f9q2", Compose: compose("sha256:0a1b")},
		Values:  core.Values{"api": {"TOKEN": {V: "value-of-token", Sensitive: true}}},
	}
	if _, err := r.Apply(t.Context(), req); !core.IsReason(err, core.ReasonApplyFailed) || !strings.Contains(err.Error(), "sha256:0a1b") || len(pulled) != 0 {
		t.Errorf("a local image that is gone: %v, pulls %v", err, pulled)
	}
	req.Project.Compose = compose("registry.internal/platform/api@sha256:aaaa")
	if _, err := r.Apply(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if len(pulled) != 1 || len(pulled[0].Env) != 0 {
		t.Errorf("without a token the person's own login has to be used: %+v", pulled)
	}
}

func TestGateImageThatSomeoneRemoved(t *testing.T) {
	present := false
	gone := &runner.ExitError{Code: 1, Stderr: "Error: No such image"}
	d := &fakeDocker{answers: map[string]func(runner.Command) (string, error){
		"image inspect": func(runner.Command) (string, error) {
			if !present {
				return "", gone
			}
			return "sha256:gate", nil
		},
		"tag": func(runner.Command) (string, error) {
			if !present {
				return "", gone
			}
			return "", nil
		},
		"import": func(c runner.Command) (string, error) {
			present = true
			_, err := io.Copy(io.Discard, c.Stdin)
			return "", err
		},
	}}
	opts := fakeOptions(t, d)
	opts.GateBinary = filepath.Join(t.TempDir(), "bento")
	if err := os.WriteFile(opts.GateBinary, []byte("a program"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := connect(t, opts)
	for revision := range 2 {
		present = false
		if _, err := r.Apply(t.Context(), core.ApplyRequest{
			Project: core.Project{Name: "env-a-k3f9q2", Revision: revision, Compose: compose("bento-gate:1.0.0")},
			Values:  core.Values{"api": {"TOKEN": {V: "value-of-token", Sensitive: true}}},
		}); err != nil {
			t.Errorf("revision %d: %v", revision, err)
		}
	}
	if built := d.called("import"); len(built) != 2 {
		t.Errorf("the image was built %d times", len(built))
	}
}

func TestApplyRefuses(t *testing.T) {
	d := &fakeDocker{answers: map[string]func(runner.Command) (string, error){
		"compose --project-name env-up-k3f9q2": fails(" Container env-up-k3f9q2-api-1  Creating\nError response from daemon: bad token value-of-token"),
	}}
	r := connect(t, fakeOptions(t, d))
	ok := core.Values{"api": {"TOKEN": {V: "value-of-token", Sensitive: true}}}
	for _, tc := range []struct {
		name, project, compose string
		services               []string
		values                 core.Values
		reason                 core.Reason
		says                   string
	}{
		{"a name that leaves the directory", "env-../../etc", string(compose("a")), nil, ok, core.ReasonInvalidRequest, ""},
		{"a project of someone else", "shop", string(compose("a")), nil, ok, core.ReasonInvalidRequest, ""},
		{"a missing value", "env-a-k3f9q2", string(compose("a")), nil, nil, core.ReasonApplyFailed, "BENTO_api__TOKEN"},
		{"a container without our label", "env-a-k3f9q2", "services: {api: {image: a}}", nil, ok, core.ReasonApplyFailed, "bento.prefix"},
		{"an unknown service", "env-a-k3f9q2", string(compose("a")), []string{"web"}, ok, core.ReasonInvalidRequest, "web"},
		{"what compose refuses", "env-up-k3f9q2", string(compose("a")), nil, ok, core.ReasonApplyFailed, "bad token [redacted]"},
	} {
		_, err := r.Apply(t.Context(), core.ApplyRequest{Project: core.Project{Name: tc.project, Compose: []byte(tc.compose)}, Services: tc.services, Values: tc.values})
		if !core.IsReason(err, tc.reason) || !strings.Contains(err.Error()+core.OutputOf(err), tc.says) {
			t.Errorf("%s: %v", tc.name, err)
		}
		if strings.Contains(core.OutputOf(err), "Creating") {
			t.Errorf("%s: progress lines are in the error: %q", tc.name, core.OutputOf(err))
		}
		if err != nil && strings.Contains(err.Error(), "bad token") {
			t.Errorf("%s: what a program printed is in Bento's own words: %v", tc.name, err)
		}
	}
	if err := r.Remove(t.Context(), "shop"); !core.IsReason(err, core.ReasonInvalidRequest) {
		t.Errorf("remove of a project of someone else: %v", err)
	}
	if len(d.called("rm")) > 0 || len(d.called("stop")) > 0 {
		t.Error("a refused request touched containers")
	}
}

func TestApplyWithoutDockerIsAnOutage(t *testing.T) {
	down := false
	d := &fakeDocker{answers: map[string]func(runner.Command) (string, error){
		"compose --project-name env-a-k3f9q2": func(c runner.Command) (string, error) {
			down = true
			return fails("Cannot connect to the Docker daemon")(c)
		},
		"version": func(c runner.Command) (string, error) {
			if down {
				return fails("Cannot connect to the Docker daemon")(c)
			}
			return "28.1.0", nil
		},
	}}
	r := connect(t, fakeOptions(t, d))
	_, err := r.Apply(t.Context(), core.ApplyRequest{
		Project: core.Project{Name: "env-a-k3f9q2", Compose: compose("a")},
		Values:  core.Values{"api": {"TOKEN": {V: "value-of-token", Sensitive: true}}},
	})
	if !core.IsReason(err, core.ReasonRunnerUnavailable) {
		t.Errorf("got %v", err)
	}
}

// A runner that stops in the middle of an update leaves the containers that worked running.
func TestApplyCutShortStartsThePreviousContainers(t *testing.T) {
	for _, during := range []string{"stop", "up"} {
		t.Run(during, func(t *testing.T) {
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			cut := func(at string) func(runner.Command) (string, error) {
				return func(c runner.Command) (string, error) {
					if at == during && slices.Contains(c.Args, at) {
						stop()
					}
					return "", nil
				}
			}
			d := &fakeDocker{answers: map[string]func(runner.Command) (string, error){
				"ps --all":          says("f00"),
				"container inspect": says(`[{"Id":"f00","State":{"Status":"running","Running":true,"StartedAt":"2026-01-02T03:04:05Z"},"Config":{"Labels":{"bento.prefix":"env","bento.host":"h1","com.docker.compose.project":"env-a-k3f9q2","com.docker.compose.service":"api","com.docker.compose.config-hash":"old"}}}]`),
				"stop":              cut("stop"),
				"compose":           cut("up"),
			}}
			t.Cleanup(func() { // connectTo's cleanup comes first and waits for the end of the runner
				if back := d.called("restart f00"); len(back) != 1 {
					t.Errorf("the previous container was started %d times", len(back))
				}
			})
			_, err := connectTo(ctx, t, newArchive(), fakeOptions(t, d)).Apply(t.Context(), core.ApplyRequest{
				Project: core.Project{Name: "env-a-k3f9q2", Compose: compose("a")},
				Values:  core.Values{"api": {"TOKEN": {V: "value-of-token", Sensitive: true}}},
			})
			if err == nil {
				t.Fatal("the apply should have failed")
			}
		})
	}
}

func TestMemoryOfStoppedContainers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		state := `"Status":"running","Running":true`
		var mu sync.Mutex
		d := &fakeDocker{answers: map[string]func(runner.Command) (string, error){
			"ps --all": says("f00"),
			"container inspect": func(runner.Command) (string, error) {
				mu.Lock()
				defer mu.Unlock()
				return `[{"Id":"f00","State":{` + state + `},"Config":{"Labels":{"bento.prefix":"env","bento.host":"h1","com.docker.compose.project":"env-a-k3f9q2","com.docker.compose.service":"api"}}}]`, nil
			},
			"stats": says("f00\t2GiB / 8GiB\t50.00%"),
		}}
		r := connect(t, fakeOptions(t, d))
		use := func() core.ContainerState {
			time.Sleep(time.Minute)
			list, err := r.Projects(t.Context())
			if err != nil || len(list) != 1 || len(list[0].Containers) != 1 {
				t.Fatalf("%+v, %v", list, err)
			}
			return list[0].Containers[0]
		}
		if c := use(); c.MemoryBytes != 2<<30 || c.CPU != 0.5 {
			t.Errorf("while it runs: %+v", c)
		}
		mu.Lock()
		state = `"Status":"exited"`
		mu.Unlock()
		if c := use(); c.MemoryBytes != 0 || c.CPU != 0 {
			t.Errorf("after it was stopped: %+v", c)
		}
	})
}

func TestRemoveLeavesForeignContainers(t *testing.T) {
	d := &fakeDocker{answers: map[string]func(runner.Command) (string, error){
		"ps --all --quiet --no-trunc --filter label=com.docker.compose.project=env-mine-k3f9q2": says("f00"),
		"container inspect": says(`[{"Id":"f00","Name":"/env-mine","Config":{"Labels":{"com.docker.compose.project":"env-mine-k3f9q2"}}}]`),
	}}
	r := connect(t, fakeOptions(t, d))
	if err := r.Remove(t.Context(), "env-mine-k3f9q2"); !core.IsReason(err, core.ReasonConflict) {
		t.Errorf("got %v", err)
	}
	if len(d.called("rm")) > 0 || len(d.called("network rm")) > 0 || len(d.called("stop")) > 0 {
		t.Error("something was removed")
	}
}

func TestImagePruning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const reg = "registry.internal/platform/"
		d := &fakeDocker{answers: map[string]func(runner.Command) (string, error){
			"image ls": says(strings.Join([]string{
				reg + "api\t<none>\tsha256:d1\tsha256:running",
				reg + "api\t<none>\tsha256:d2\tsha256:stored",
				reg + "api\t<none>\tsha256:d3\tsha256:unused",
				"registry.internal/platform-other/api\t<none>\tsha256:d4\tsha256:foreign",
				"postgres\t17-alpine\t<none>\tsha256:mine",
			}, "\n")),
			"ps --all --quiet --no-trunc": func(c runner.Command) (string, error) {
				if len(c.Args) > 4 { // the runner's own containers
					return "", nil
				}
				return "f00", nil
			},
			"container inspect": says(`[{"Id":"f00","Image":"sha256:running"}]`),
			"image ls --all --no-trunc --filter label=bento.sha256": says(strings.Join([]string{
				"<none>:<none>\tsha256:oldgate",
				"bento-gate:0.9.0\tsha256:before",
				"bento-gate:1.0.0\tsha256:own",
				"bento-gate:1.1.0\tsha256:own", // as the project of a newer control service names it
				"elsewhere:1\tsha256:own",
			}, "\n")),
		}}
		opts := fakeOptions(t, d)
		opts.Registry.URL = strings.TrimSuffix(reg, "/")
		dir := filepath.Join(opts.DataDir, "projects", "env-a-k3f9q2")
		os.MkdirAll(dir, 0o700)
		os.WriteFile(filepath.Join(dir, "compose.yaml"), compose(reg+"api@sha256:d2"), 0o600)
		os.WriteFile(filepath.Join(dir, "job.yaml"), compose("bento-gate:1.1.0"), 0o600)

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); runner.Run(ctx, opts) }()
		time.Sleep(11 * time.Minute)
		cancel()
		<-done
		var removed []string
		for _, c := range d.called("image rm") {
			removed = append(removed, c.Args[2:]...)
		}
		if !slices.Equal(removed, []string{"sha256:oldgate", "bento-gate:0.9.0", reg + "api@sha256:d3"}) {
			t.Errorf("removed %v", removed)
		}
	})
}

func TestFetch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const image, other = "registry.internal/platform/api@sha256:aaaa", "registry.internal/platform/web@sha256:bbbb"
		var mu sync.Mutex
		have, arrived := map[string]bool{}, make(chan struct{})
		d := &fakeDocker{answers: map[string]func(runner.Command) (string, error){
			"image inspect": func(c runner.Command) (string, error) {
				mu.Lock()
				defer mu.Unlock()
				if !have[c.Args[len(c.Args)-1]] {
					return "", &runner.ExitError{Code: 1, Stderr: "Error: No such image"}
				}
				return "sha256:id", nil
			},
			"pull": func(c runner.Command) (string, error) {
				ref := c.Args[len(c.Args)-1]
				switch ref {
				case image:
					<-arrived
				case other:
				default:
					return "", &runner.ExitError{Code: 1, Stderr: "manifest unknown"}
				}
				mu.Lock()
				defer mu.Unlock()
				have[ref] = true
				return "", nil
			},
		}}
		r := connect(t, fakeOptions(t, d))

		ctx, leave := context.WithCancel(t.Context())
		fetched, applied := make(chan error, 1), make(chan error, 1)
		go func() { fetched <- r.Fetch(ctx, core.FetchRequest{Images: []string{image}}) }()
		synctest.Wait()
		go func() {
			_, err := r.Apply(t.Context(), core.ApplyRequest{
				Project: core.Project{Name: "env-a-k3f9q2", Env: "k3f9q2", Revision: 1, Compose: compose(image)},
				Values:  core.Values{"api": {"TOKEN": {V: "value-of-token", Sensitive: true}}},
			})
			applied <- err
		}()
		synctest.Wait()
		leave()
		if err := <-fetched; !errors.Is(err, context.Canceled) {
			t.Errorf("the fetch that was given up: %v", err)
		}
		synctest.Wait()
		select {
		case err := <-applied:
			t.Fatalf("the apply did not wait for its image: %v", err)
		default:
		}
		if err := r.Fetch(t.Context(), core.FetchRequest{Images: []string{"registry.internal/platform/gone@sha256:cccc", other}}); !core.IsReason(err, core.ReasonApplyFailed) {
			t.Errorf("an image that does not exist: %v", err)
		}
		close(arrived)
		if err := <-applied; err != nil {
			t.Error(err)
		}
		if n := len(d.called("pull --quiet " + image)); n != 1 {
			t.Errorf("the image that two asked for was pulled %d times", n)
		}
		if mu.Lock(); !have[other] {
			t.Error("the image behind the one that does not exist is missing")
		}
		mu.Unlock()
	})
}

func TestKeptImagesAreNotPruned(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const reg = "registry.internal/platform/"
		d := &fakeDocker{answers: map[string]func(runner.Command) (string, error){
			"image ls": says(reg + "api\t<none>\tsha256:d1\tsha256:one\n" + reg + "api\t<none>\tsha256:d2\tsha256:two"),
			"image ls --all --no-trunc --filter label=bento.sha256": says(""),
		}}
		opts := fakeOptions(t, d)
		opts.Registry.URL = strings.TrimSuffix(reg, "/")
		life := func(do func(r core.Runner)) {
			ctx, end := context.WithCancel(t.Context())
			do(connectTo(ctx, t, newArchive(), opts))
			end()
			synctest.Wait()
		}
		keep := func(r core.Runner, digest string) {
			if err := r.Fetch(t.Context(), core.FetchRequest{Images: []string{reg + "api@" + digest}, Keep: true}); err != nil {
				t.Fatal(err)
			}
		}
		removed := func() (out []string) {
			time.Sleep(11 * time.Minute)
			for _, c := range d.called("image rm") {
				out = append(out, c.Args[2:]...)
			}
			return out
		}
		life(func(r core.Runner) { keep(r, "sha256:d1") })
		life(func(r core.Runner) {
			if got := removed(); !slices.Equal(got, []string{reg + "api@sha256:d2"}) {
				t.Errorf("after a restart, removed %v", got)
			}
			// What is fetched for a run is not kept, and does not end what is.
			if err := r.Fetch(t.Context(), core.FetchRequest{Images: []string{reg + "api@sha256:d2"}}); err != nil {
				t.Fatal(err)
			}
			if got := removed(); slices.Contains(got, reg+"api@sha256:d1") || len(got) != 2 {
				t.Errorf("after a fetch, removed %v", got)
			}
			keep(r, "sha256:d2")
			if got := removed(); !slices.Contains(got, reg+"api@sha256:d1") || len(got) != 3 {
				t.Errorf("with another list, removed %v", got)
			}
		})
	})
}

func TestStartIsRefused(t *testing.T) {
	old := &fakeDocker{answers: map[string]func(runner.Command) (string, error){"version": says("27.5.1")}}
	for name, tc := range map[string]struct {
		opts runner.Options
		says string
	}{
		"an old docker": {func() runner.Options { o := fakeOptions(t, old); o.SkipChecks = false; return o }(), "Docker 28"},
		"no docker": {func() runner.Options {
			o := fakeOptions(t, &fakeDocker{answers: map[string]func(runner.Command) (string, error){"version": fails("Cannot connect to the Docker daemon")}})
			o.SkipChecks = false
			return o
		}(), "Cannot connect"},
		"a clear text": {func() runner.Options { o := fakeOptions(t, old); o.Dial = nil; o.ControlURL = "http://bento"; return o }(), "https"},
	} {
		if err := runner.Run(t.Context(), tc.opts); err == nil || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v", name, err)
		}
	}

	opts := fakeOptions(t, &fakeDocker{})
	connect(t, opts)
	if err := runner.Run(t.Context(), opts); err == nil || !strings.Contains(err.Error(), "another runner") {
		t.Errorf("a second runner on one directory: %v", err)
	}
}

func TestChecks(t *testing.T) {
	d := &fakeDocker{answers: map[string]func(runner.Command) (string, error){
		"version":                     says("28.1.0"),
		"compose version":             says("2.35.0"),
		"network create":              says("n1"),
		"network rm":                  says("n1"),
		"info --format {{json .Secur": says(`["name=seccomp,profile=builtin","name=userns"]`),
	}}
	result := func(routes ...string) map[string]runner.CheckResult {
		out := map[string]runner.CheckResult{}
		o := runner.CheckOptions{NetworkPool: "10.9.0.0/16", HostRoutes: func(context.Context) (list []netip.Prefix, _ error) {
			for _, r := range routes {
				list = append(list, netip.MustParsePrefix(r))
			}
			return list, nil
		}}
		for _, c := range runner.Check(t.Context(), d, o) {
			out[c.Name] = c
		}
		return out
	}
	got := result("192.168.2.0/24")
	for _, name := range []string{"docker-version", "docker-compose", "isolated-networks", "address-pools", "userns-remap"} {
		if !got[name].OK {
			t.Errorf("%s: %+v", name, got[name])
		}
	}
	for route, required := range map[string]bool{"10.9.128.0/24": false, "10.0.0.0/8": true} {
		if c := result(route)["address-pools"]; c.OK || c.Required != required || !strings.Contains(c.Message, route) || c.Fix == "" || c.DaemonConfig != nil {
			t.Errorf("a route to %s: %+v", route, c)
		}
	}
	if created, removed := d.called("network create"), d.called("network rm"); len(created) != 3 || len(removed) != 3 || !strings.HasPrefix(created[0].Args[3], "10.9.") || removed[0].Args[2] != created[0].Args[len(created[0].Args)-1] {
		t.Error("the test network was not removed")
	}

	// On linux the networks of this very runner have routes.
	d.answers["network ls"] = says("n1")
	d.answers["network inspect"] = says(`[{"Id":"n1","IPAM":{"Config":[{"Subnet":"10.9.0.64/26"}]}}]`)
	d.answers["network create"] = fails(`unknown gateway mode isolated`)
	d.answers["info --format {{json .Secur"] = says(`["name=seccomp"]`)
	got = result("10.9.0.64/26", "10.9.0.127/32")
	if c := got["address-pools"]; !c.OK {
		t.Errorf("the route of a docker network: %+v", c)
	}
	if c := got["isolated-networks"]; c.OK || !c.Required {
		t.Errorf("no isolation: %+v", c)
	}
	if c := got["userns-remap"]; c.OK || c.Required || c.Fix == "" {
		t.Errorf("no remapping is a warning: %+v", c)
	}

	d.answers["network create"] = says("n1")
	d.answers["network rm"] = fails("the daemon is busy")
	d.answers["info --format {{json .Secur"] = fails("the daemon is busy")
	got = result()
	if c := got["isolated-networks"]; c.OK || !strings.Contains(c.Message, "bento-check-") || strings.Contains(c.Fix, "Install") {
		t.Errorf("a test network that stays: %+v", c)
	}
	if c := got["userns-remap"]; c.OK || c.DaemonConfig != nil || !strings.Contains(c.Message, "the daemon is busy") {
		t.Errorf("no answer about remapping: %+v", c)
	}
}

func TestJoin(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req protocol.JoinRequest
		json.NewDecoder(r.Body).Decode(&req)
		if r.URL.Path != protocol.JoinPath || req.Token != "once" {
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"error":{"reason":"unauthorized","message":"used"}}`)
			return
		}
		json.NewEncoder(w).Encode(protocol.JoinResponse{Host: req.Host, Token: "host-token"})
	}))
	defer srv.Close()
	file := filepath.Join(t.TempDir(), "sub", "token")
	o := runner.JoinOptions{ControlURL: "http://bento.example.test", Token: "once", HostID: "h1", TokenFile: file, HTTPClient: srv.Client()}
	if _, err := runner.Join(t.Context(), o); err == nil {
		t.Error("the token would have travelled in clear text")
	}
	o.ControlURL = srv.URL // on this machine, where nobody listens in
	if _, err := runner.Join(t.Context(), o); err != nil {
		t.Fatal(err)
	}
	o.Token = "twice"
	if _, err := runner.Join(t.Context(), o); !core.IsReason(err, core.ReasonUnauthorized) {
		t.Errorf("got %v", err)
	}
	info, err := os.Stat(file)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("token file: %v %v", info, err)
	}
	if got, _ := config.Secret(file, ""); got != "host-token" {
		t.Errorf("a failed join replaced the token: %q", got)
	}
}
