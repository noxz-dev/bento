package cli

import (
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"html"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"bento/internal/catalog"
	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/urls"
)

// access is what bento admin-link --json prints: a sign-in link, and what bento
// open needs to reach this server from a machine that cannot resolve its names,
// connect to it or verify its certificate.
type access struct {
	Link        string  `json:"link"`
	Routes      []route `json:"routes"`
	Certificate string  `json:"certificate,omitempty"` // PEM
}

// route says where the connections for a public address go.
type route struct {
	Address string `json:"address"`          // as browsers use it; the host may start with *.
	Dial    string `json:"dial"`             // the same service, seen from the server
	Direct  bool   `json:"direct,omitempty"` // not Bento's own; tunnelled only when it does not answer
}

func (c *call) access(cfg *config.Config, link string) access {
	a := access{Link: link}
	host, port, err := net.SplitHostPort(cfg.Listen)
	if err != nil {
		host, port = "", cfg.Listen
	}
	if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
		host = "127.0.0.1"
	}
	public := urls.Control(cfg)
	for _, name := range []string{urls.ControlHostname(cfg), "*." + cfg.BaseDomain} {
		a.Routes = append(a.Routes, route{Address: net.JoinHostPort(name, portOf(public)), Dial: net.JoinHostPort(host, port)})
	}
	if raw, err := os.ReadFile(cfg.Certificate.Cert); err == nil && !cfg.InsecureTLS {
		a.Certificate = string(raw)
	}
	// The link has to work while the catalog is broken, so its errors are for bento doctor.
	cat, err := catalog.LoadCentral(cfg.Catalog)
	if err != nil {
		return a
	}
	for _, d := range cat.Components {
		if d.Shared == nil || d.Shared.SignIn == "" {
			continue
		}
		u, err := url.Parse(d.Shared.SignIn)
		if err != nil {
			continue
		}
		r := route{Address: net.JoinHostPort(u.Hostname(), portOf(d.Shared.SignIn)), Direct: true}
		r.Dial = r.Address
		if _, err := c.Lookup(c.ctx, u.Hostname()); err != nil {
			r.Dial = net.JoinHostPort("127.0.0.1", portOf(d.Shared.SignIn))
		}
		if !slices.Contains(a.Routes, r) {
			a.Routes = append(a.Routes, r)
		}
	}
	return a
}

func portOf(address string) string {
	u, err := url.Parse(address)
	if err != nil {
		return ""
	}
	return cmp.Or(u.Port(), map[string]string{"http": "80", "https": "443"}[u.Scheme])
}

// remoteLink runs on the server, in whatever shell the login has. sudo gets the
// full path, because its own search path may lack /usr/local/bin.
const remoteLink = `sh -c 'PATH="$PATH:/usr/local/bin"; b=$(command -v bento) || { echo "bento is not installed there" >&2; exit 1; }; ` +
	`[ "$(id -u)" = 0 ] && exec "$b" admin-link --json; exec sudo -n "$b" admin-link --json'`

func (c *call) open() error {
	browser := c.flags.String("browser", "", "`path` of Chrome or a browser built on it; found by itself when left out")
	args, err := c.parse(1, 1)
	if err != nil {
		return err
	}
	host := args[0]
	if *browser == "" {
		if *browser = findBrowser(c.GOOS, c.Getenv); *browser == "" {
			return advise("Install one of them, or name the program with --browser.", core.Errorf(core.ReasonInvalidRequest, "Chrome, Chromium, Brave and Edge were not found"))
		}
	}
	a, err := c.askServer(host)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(c.ctx)
	defer cancel()
	var forwards, rules []string
	var first string
	for _, r := range a.Routes {
		if r.Direct && answers(ctx, r.Address) {
			continue
		}
		local, err := freeAddress()
		if err != nil {
			return err
		}
		first = cmp.Or(first, local)
		forwards = append(forwards, "-L", local+":"+r.Dial)
		rules = append(rules, "MAP "+r.Address+" "+local)
	}
	lost, err := c.tunnel(ctx, host, first, forwards)
	if err != nil {
		return err
	}
	defer func() { cancel(); <-lost }()

	// A profile of its own: the rules hold for a whole browser, and nothing of
	// the admin's session stays behind.
	profile, err := os.MkdirTemp("", "bento-open-")
	if err != nil {
		return err
	}
	defer removeProfile(profile)
	// The link is a credential, and every user of this machine can read command lines.
	start := filepath.Join(profile, "start.html")
	page := `<!doctype html><meta charset="utf-8"><title>Bento</title><meta http-equiv="refresh" content="0;url=` + html.EscapeString(a.Link) + `">`
	if err := os.WriteFile(start, []byte(page), 0o600); err != nil {
		return err
	}
	flags := []string{"--user-data-dir=" + profile, "--no-first-run", "--no-default-browser-check", "--host-resolver-rules=" + strings.Join(rules, ", ")}
	if pin := untrustedKey(a); pin != "" {
		flags = append(flags, "--ignore-certificate-errors-spki-list="+pin)
	}
	wait, err := c.Start(ctx, io.Discard, *browser, append(flags, start)...)
	if err != nil {
		return core.Wrap(core.ReasonInternal, err, "start %s", *browser)
	}
	c.say("%s is open in a separate browser window. The Bento addresses work only there.\nQuit that browser or press Ctrl+C here to end the tunnel.", strings.SplitN(a.Link, "/auth/", 2)[0])
	if err := wait(); err != nil && c.ctx.Err() == nil {
		return core.Wrap(core.ReasonInternal, err, "the browser ended")
	}
	return nil
}

func (c *call) askServer(host string) (access, error) {
	var a access
	out, err := c.Exec(c.ctx, c.Dir, "ssh", "--", host, remoteLink)
	if err != nil {
		e := core.Wrap(core.ReasonInternal, err, "get a sign-in link from %s", host)
		if strings.Contains(err.Error(), "sudo:") {
			return a, advise("Your user there needs sudo without a password for this one command. In sudoers: <user> ALL=(root) NOPASSWD: /usr/local/bin/bento admin-link --json", e)
		}
		return a, advise("Check that ssh "+host+" works and that Bento's control service is installed there.", e)
	}
	// A login script may print something first.
	if err := json.Unmarshal([]byte(out[max(0, strings.Index(out, "{")):]), &a); err != nil {
		return a, core.Wrap(core.ReasonInternal, err, "read the answer of %s", host)
	}
	if len(a.Routes) == 0 {
		return a, advise("Update bento on "+host+".", core.Errorf(core.ReasonInvalidRequest, "bento on %s is too old for bento open", host))
	}
	return a, nil
}

// tunnel returns once the forwards work, and connects again whenever the
// connection breaks, such as after the machine slept. The channel closes when
// ctx is done and ssh has ended.
func (c *call) tunnel(ctx context.Context, host, local string, forwards []string) (<-chan struct{}, error) {
	// ControlPath=none: a shared connection would keep the forwards after the end.
	args := append([]string{"-N", "-o", "ExitOnForwardFailure=yes", "-o", "ControlPath=none", "-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=3"}, forwards...)
	wait, err := c.Start(ctx, c.Err, "ssh", append(slices.Clone(args), "--", host)...)
	if err != nil {
		return nil, core.Wrap(core.ReasonInternal, err, "start ssh")
	}
	ended := make(chan error, 1)
	go func() { ended <- wait() }()
	for !answers(ctx, local) {
		select {
		case err := <-ended:
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, advise("Read what ssh printed above.", core.Errorf(core.ReasonInternal, "the tunnel to %s did not open: %v", host, err))
		case <-time.After(100 * time.Millisecond):
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-ended
		again := append([]string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10"}, args...)
		for ctx.Err() == nil {
			c.say("The connection to %s is lost. Connecting again.", host)
			for ctx.Err() == nil {
				began := time.Now()
				if wait, err := c.Start(ctx, io.Discard, "ssh", append(slices.Clone(again), "--", host)...); err == nil {
					_ = wait()
				}
				if time.Since(began) > time.Minute {
					break // it was connected in between
				}
				select {
				case <-ctx.Done():
				case <-time.After(2 * time.Second):
				}
			}
		}
	}()
	return done, nil
}

func answers(ctx context.Context, address string) bool {
	conn, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "tcp", address)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func freeAddress() (string, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	defer l.Close()
	return l.Addr().String(), nil
}

// untrustedKey returns the hash of the server's public key when this machine
// does not trust its certificate, and nothing when it does. The certificate came
// over SSH, so the browser may accept exactly this key.
func untrustedKey(a access) string {
	var chain []*x509.Certificate
	for rest := []byte(a.Certificate); ; {
		var block *pem.Block
		if block, rest = pem.Decode(rest); block == nil {
			break
		}
		if cert, err := x509.ParseCertificate(block.Bytes); err == nil {
			chain = append(chain, cert)
		}
	}
	if len(chain) == 0 {
		return ""
	}
	between := x509.NewCertPool()
	for _, cert := range chain[1:] {
		between.AddCert(cert)
	}
	for _, r := range a.Routes {
		if r.Direct {
			continue
		}
		name, _, _ := net.SplitHostPort(r.Address)
		if _, err := chain[0].Verify(x509.VerifyOptions{DNSName: strings.Replace(name, "*", "app", 1), Intermediates: between}); err != nil {
			sum := sha256.Sum256(chain[0].RawSubjectPublicKeyInfo)
			return base64.StdEncoding.EncodeToString(sum[:])
		}
	}
	return ""
}

// findBrowser looks for a browser that knows Chrome's flags.
func findBrowser(goos string, getenv func(string) string) string {
	var paths []string
	switch goos {
	case "darwin":
		for _, dir := range []string{"/Applications", filepath.Join(getenv("HOME"), "Applications")} {
			for _, app := range []string{"Google Chrome", "Chromium", "Brave Browser", "Microsoft Edge"} {
				paths = append(paths, filepath.Join(dir, app+".app", "Contents", "MacOS", app))
			}
		}
	case "windows":
		for _, dir := range []string{getenv("ProgramFiles"), getenv("ProgramFiles(x86)"), getenv("LocalAppData")} {
			for _, app := range []string{`Google\Chrome\Application\chrome.exe`, `BraveSoftware\Brave-Browser\Application\brave.exe`, `Microsoft\Edge\Application\msedge.exe`} {
				paths = append(paths, dir+`\`+app)
			}
		}
	default:
		paths = []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser", "brave-browser", "microsoft-edge"}
	}
	for _, p := range paths {
		if found, err := exec.LookPath(p); err == nil {
			return found
		}
	}
	return ""
}

// removeProfile tries more than once, because helpers of the browser may still write.
func removeProfile(dir string) {
	for range 10 {
		if os.RemoveAll(dir) == nil {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// startCommand starts a program and returns the function that waits for its end.
// When ctx is done the program is asked to stop, and killed if it does not.
func startCommand(ctx context.Context, stderr io.Writer, name string, args ...string) (func() error, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if stderr != io.Discard { // else exec makes a pipe, and waits for every helper that inherits it
		cmd.Stderr = stderr
	}
	cmd.WaitDelay = 5 * time.Second
	cmd.Cancel = func() error {
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			return cmd.Process.Kill() // Windows has no signals
		}
		return nil
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return cmd.Wait, nil
}
