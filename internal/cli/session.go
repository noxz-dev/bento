package cli

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"bento/internal/api/wire"
	"bento/internal/auth"
	"bento/internal/client"
	"bento/internal/core"
	"bento/internal/urls"
)

// credentials is the file a login leaves in the person's settings directory.
type credentials struct {
	Current string                        `json:"current"`
	Servers map[string]auth.LoginResponse `json:"servers"`
}

func (a *App) credentialsPath() string { return filepath.Join(a.ConfigDir, "credentials.json") }

func (a *App) credentials() (credentials, error) {
	c := credentials{Servers: map[string]auth.LoginResponse{}}
	raw, err := os.ReadFile(a.credentialsPath())
	if errors.Is(err, fs.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return c, fmt.Errorf("%s is damaged; delete it and run bento login: %w", a.credentialsPath(), err)
	}
	if c.Servers == nil {
		c.Servers = map[string]auth.LoginResponse{}
	}
	return c, nil
}

func (a *App) saveCredentials(c credentials) error {
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return writePrivate(a.credentialsPath(), raw)
}

// writePrivate replaces a file that only its owner may read.
func writePrivate(path string, content []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".new-*") // created with mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(content)
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func serverURL(raw string) (string, error) {
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" || strings.Trim(u.Path, "/") != "" {
		return "", core.Errorf(core.ReasonInvalidRequest, "%q is not a server address such as https://bento.example.internal", raw)
	}
	return u.Scheme + "://" + strings.ToLower(u.Host), nil
}

// connection returns the server and a token source. The source reads the
// credentials file each time, so a long-running command follows a new login.
func (c *call) connection() (string, func(context.Context) (string, error), error) {
	return c.App.connection(c.server)
}

func (a *App) connection(wanted string) (string, func(context.Context) (string, error), error) {
	creds, err := a.credentials()
	if err != nil {
		return "", nil, err
	}
	raw := cmp.Or(wanted, a.Getenv("BENTO_SERVER"), creds.Current)
	if raw == "" {
		return "", nil, core.Errorf(core.ReasonUnauthorized, "no Bento server is known")
	}
	server, err := serverURL(raw)
	if err != nil {
		return "", nil, err
	}
	if token := a.Getenv("BENTO_TOKEN"); token != "" {
		return server, client.Static(token), nil
	}
	return server, func(context.Context) (string, error) {
		creds, err := a.credentials()
		if err != nil {
			return "", err
		}
		login, ok := creds.Servers[server]
		if !ok {
			return "", core.Errorf(core.ReasonUnauthorized, "you are not signed in to %s", server)
		}
		if !time.Now().Before(login.ExpiresAt) {
			return "", core.Errorf(core.ReasonUnauthorized, "your login at %s has expired", server)
		}
		return login.Token, nil
	}, nil
}

func (c *call) client() (core.Operations, error) {
	if c.ops != nil {
		return c.ops, nil
	}
	server, token, err := c.connection()
	if err != nil {
		return nil, err
	}
	return client.New(server, token), nil
}

func (c *call) login() error {
	noBrowser := c.flags.Bool("no-browser", false, "print the address instead of opening it")
	args, err := c.parse(0, 1)
	if err != nil {
		return err
	}
	creds, err := c.credentials()
	if err != nil {
		return err
	}
	raw := cmp.Or(append(args, c.server, c.Getenv("BENTO_SERVER"), creds.Current)...)
	if raw == "" {
		return c.wrong("name the server, for example bento login https://bento.example.internal")
	}
	server, err := serverURL(raw)
	if err != nil {
		return err
	}
	login, err := c.browserLogin(server, *noBrowser)
	if err != nil {
		return err
	}
	creds.Current, creds.Servers[server] = server, login
	if err := c.saveCredentials(creds); err != nil {
		return err
	}
	if c.json {
		c.printJSON(map[string]any{"server": server, "identity": login.Identity, "expires_at": login.ExpiresAt})
		return nil
	}
	c.say("Signed in to %s as %s for %s.", server, login.Identity.ID, span(time.Until(login.ExpiresAt).Round(time.Hour)))
	return nil
}

const loginTimeout = 5 * time.Minute

// browserLogin runs the flow described in package auth.
func (c *call) browserLogin(server string, noBrowser bool) (auth.LoginResponse, error) {
	var none auth.LoginResponse
	ctx, cancel := context.WithTimeout(c.ctx, loginTimeout)
	defer cancel()
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return none, fmt.Errorf("listen for the browser: %w", err)
	}
	state, verifier := rand.Text(), rand.Text()+rand.Text()
	redirect := "http://" + listener.Addr().String() + "/callback"
	codes := make(chan string, 1)
	srv := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/callback" || q.Get("state") != state || q.Get("code") == "" {
			http.NotFound(w, r)
			return
		}
		auth.WritePage(w, http.StatusOK, auth.Page{Title: "You are signed in", Lead: "Return to the command line. You can close this page."})
		select {
		case codes <- q.Get("code"):
		default:
		}
	})}
	served := make(chan struct{})
	go func() { defer close(served); _ = srv.Serve(listener) }()
	defer func() {
		done, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second) // let the last page arrive
		defer cancel()
		_ = srv.Shutdown(done)
		<-served
	}()

	device, _ := os.Hostname()
	q := url.Values{"redirect_uri": {redirect}, "state": {state}, "code_challenge": {auth.CodeChallenge(verifier)}, "device": {device}}
	target := server + "/auth/cli?" + q.Encode()
	if noBrowser || c.OpenBrowser(ctx, target) != nil {
		fmt.Fprintf(c.Err, "Open this address in a browser on this machine:\n\n  %s\n\n", target)
	} else {
		fmt.Fprintln(c.Err, "Waiting for the sign-in in your browser.")
	}
	var code string
	select {
	case code = <-codes:
	case <-ctx.Done():
		if c.ctx.Err() != nil {
			return none, c.ctx.Err()
		}
		return none, core.Errorf(core.ReasonUnauthorized, "nobody signed in within %s", span(loginTimeout))
	}
	return redeem(ctx, server, auth.LoginRequest{Code: code, Verifier: verifier})
}

func redeem(ctx context.Context, server string, req auth.LoginRequest) (auth.LoginResponse, error) {
	var out auth.LoginResponse
	return out, postJSON(ctx, server+"/auth/token", req, &out)
}

// postJSON is for the calls that happen before there is a token.
func postJSON(ctx context.Context, target string, in, out any) error {
	raw, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := (&http.Client{Timeout: 30 * time.Second, Transport: urls.Transport}).Do(req)
	if err != nil {
		return fmt.Errorf("the server does not answer: %w", err)
	}
	defer res.Body.Close()
	body := json.NewDecoder(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != http.StatusOK {
		var e wire.ErrorBody
		if body.Decode(&e) == nil && e.Error.Reason != "" {
			return e.Error.Core()
		}
		return fmt.Errorf("the server answered with status %d", res.StatusCode)
	}
	return body.Decode(out)
}

func (c *call) logout() error {
	if _, err := c.parse(0, 0); err != nil {
		return err
	}
	creds, err := c.credentials()
	if err != nil {
		return err
	}
	server := creds.Current
	if c.server != "" {
		if server, err = serverURL(c.server); err != nil {
			return err
		}
	}
	delete(creds.Servers, server)
	if err := c.saveCredentials(creds); err != nil {
		return err
	}
	return c.done(nil, "Signed out of %s.", orDash(server))
}

func openBrowser(ctx context.Context, target string) error {
	name, args := "xdg-open", []string{target}
	switch runtime.GOOS {
	case "darwin":
		name = "open"
	case "windows":
		name, args = "rundll32", []string{"url.dll,FileProtocolHandler", target}
	}
	return exec.CommandContext(ctx, name, args...).Run()
}
