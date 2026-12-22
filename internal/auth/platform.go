package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"time"

	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/reconciler"
	"bento/internal/urls"
)

// SharedAddress returns where the control process reaches a shared service: its
// own url, else the address the platform project publishes it on.
func SharedAddress(cfg *config.Config) func(name string, d core.Descriptor) string {
	return func(name string, d core.Descriptor) string {
		if d.Shared.URL != "" {
			return d.Shared.URL
		}
		host := cfg.Shared.Bind
		if host == "" {
			host = "172.17.0.1"
			if runtime.GOOS == "darwin" {
				host = "127.0.0.1"
			}
		}
		port := d.Shared.Port
		if p := cfg.Shared.Ports[name][port]; p != 0 {
			port = p
		}
		return "http://" + net.JoinHostPort(host, strconv.Itoa(port))
	}
}

// Platform makes the other calls to shared services. It implements
// reconciler.Hook.
//
// A new, changed or removed environment is announced with POST <shared.env_hook>
// and the body of reconciler.HookNotice:
//
//	{"event": "created", "name": "shop", "id": "k3f9q2", "hostnames": {"app": "app-shop.envs.example.internal"}}
//
// Any 2xx answer accepts it. The same notice may come again, so a service must
// treat a repetition as success, also for "destroyed".
//
// GET <shared.test_token> returns a token for the test identity, as text or as
// {"token": "...", "expires_at": "2027-01-31T14:00:00Z"}.
//
// Both calls carry X-Bento-Environment.
type Platform struct {
	address func(string, core.Descriptor) string
	http    *http.Client
}

var _ reconciler.Hook = (*Platform)(nil)

func NewPlatform(cfg *config.Config) *Platform {
	return &Platform{address: SharedAddress(cfg), http: &http.Client{
		Timeout: 15 * time.Second, Transport: urls.Transport,
		// A redirect is a sign-in page or a mistake, never an acceptance.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// Call announces an environment to one shared service.
func (p *Platform) Call(ctx context.Context, d core.Descriptor, n reconciler.HookNotice) error {
	raw, err := json.Marshal(n)
	if err != nil {
		return err
	}
	_, err = p.send(ctx, http.MethodPost, d, d.Shared.EnvHook, n.Name, raw)
	return err
}

// TestLogin asks the shared service for a token of the test identity.
func (p *Platform) TestLogin(ctx context.Context, d core.Descriptor, env string) (*core.Login, error) {
	raw, err := p.send(ctx, http.MethodGet, d, d.Shared.TestToken, env, nil)
	if err != nil {
		return nil, err
	}
	var body struct {
		Token     string     `json:"token"`
		ExpiresAt *time.Time `json:"expires_at"`
	}
	if json.Unmarshal(raw, &body) != nil {
		body.Token = strings.TrimSpace(string(raw))
	}
	if body.Token == "" || strings.ContainsAny(body.Token, " \r\n<") {
		return nil, core.Errorf(core.ReasonSharedServerDown, "%s answered without a test token", d.Component)
	}
	return &core.Login{Token: body.Token, ExpiresAt: body.ExpiresAt}, nil
}

func (p *Platform) send(ctx context.Context, method string, d core.Descriptor, path, env string, body []byte) ([]byte, error) {
	target := strings.TrimSuffix(p.address(d.Component, d), "/") + path
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return nil, core.Wrap(core.ReasonCatalogInvalid, err, "the address of %s is not valid", d.Component)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-Bento-Environment", env)
	res, err := p.http.Do(req)
	if err != nil {
		return nil, core.Wrap(core.ReasonSharedServerDown, err, "%s does not answer", d.Component)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return nil, core.Errorf(core.ReasonSharedServerDown, "%s answered %s %s with status %d", d.Component, method, path, res.StatusCode)
	}
	if err != nil {
		return nil, core.Wrap(core.ReasonSharedServerDown, err, "the answer of %s cannot be read", d.Component)
	}
	return raw, nil
}
