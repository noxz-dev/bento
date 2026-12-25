package cli

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"bento/internal/blob"
	"bento/internal/catalog"
	"bento/internal/client"
	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/registry"
	"bento/internal/runner"
	"bento/internal/urls"
)

const (
	checkOK   = "ok"
	checkWarn = "warning"
	checkFail = "failed"

	checkTimeout = 10 * time.Second
)

type check struct {
	Name    string `json:"name"`
	Result  string `json:"result"`
	Message string `json:"message"`
	Fix     string `json:"fix,omitempty"`
}

func passed(name, format string, a ...any) check {
	return check{Name: name, Result: checkOK, Message: fmt.Sprintf(format, a...)}
}

func failed(name, message, fix string) check {
	return check{Name: name, Result: checkFail, Message: message, Fix: fix}
}

// doctor checks the installation when it runs on the server, and the connection
// to it everywhere else.
func (c *call) doctor() error {
	configPath := c.flags.String("config", c.path(config.DefaultPath), "config `file` of the control service")
	if _, err := c.parse(0, 0); err != nil {
		return err
	}
	var checks []check
	_, err := os.Stat(c.local(*configPath))
	if err == nil {
		checks = c.checkServer(c.local(*configPath))
	} else if *configPath != c.path(config.DefaultPath) {
		checks = []check{failed("config", err.Error(), "Name the config of the control service with --config, or run bento init to create one.")}
	} else if rc, rerr := LoadRunnerConfig(c.path(DefaultRunnerConfig)); rerr == nil {
		checks = append(c.checkHost(rc.NetworkPool), c.checkControl(rc.Server))
	} else {
		checks = c.checkClient()
	}

	bad := slices.ContainsFunc(checks, func(k check) bool { return k.Result == checkFail })
	if c.json {
		c.printJSON(checks)
	} else {
		for _, k := range checks {
			c.say("%-8s %-18s %s", k.Result, k.Name, k.Message)
			if k.Fix != "" {
				c.say("%-8s %-18s Fix: %s", "", "", k.Fix)
			}
		}
	}
	if bad {
		return exitError(1)
	}
	return nil
}

func (c *call) checkServer(path string) []check {
	cfg, err := config.Load(path)
	if err != nil {
		return []check{failed("config", err.Error(), "Correct the named setting in "+path+".")}
	}
	checks := []check{passed("config", "%s is valid.", path)}
	for _, text := range cfg.Misread() {
		checks = append(checks, check{"config", checkWarn, text, "Correct it in " + path + "."})
	}
	checks = append(checks, c.checkHost(cfg.NetworkPool)...)
	checks = append(checks, c.checkDNS(cfg)...)
	if !cfg.InsecureTLS {
		checks = append(checks, checkCertificate(cfg))
	}
	checks = append(checks, c.checkGit(cfg), c.checkRegistry(cfg))
	checks = append(checks, c.checkSnapshots(cfg), checkAlerts(cfg))
	checks = append(checks, c.checkShared(cfg)...)
	return append(checks, c.checkControl(urls.Control(cfg)))
}

func (c *call) checkHost(networkPool string) []check {
	var out []check
	for _, r := range runner.Check(c.ctx, c.Docker, runner.CheckOptions{NetworkPool: networkPool}) {
		k := check{Name: r.Name, Result: checkOK, Message: r.Message}
		if !r.OK {
			k.Result, k.Fix = checkWarn, r.Fix
			if r.Required {
				k.Result = checkFail
			}
		}
		out = append(out, k)
	}
	return out
}

func (c *call) checkDNS(cfg *config.Config) []check {
	var out []check
	for name, host := range map[string]string{"dns-dashboard": urls.ControlHostname(cfg), "dns-environments": "app-bento-doctor." + cfg.BaseDomain} {
		if strings.HasSuffix(host, ".localhost") {
			out = append(out, passed(name, "%s is this machine for every browser.", host))
			continue
		}
		ctx, cancel := context.WithTimeout(c.ctx, checkTimeout)
		addrs, err := c.Lookup(ctx, host)
		cancel()
		if err != nil || len(addrs) == 0 {
			record := host
			if name == "dns-environments" {
				record = "*." + cfg.BaseDomain
			}
			out = append(out, failed(name, host+" does not resolve.", "Create a DNS record for "+record+" that points at this server."))
			continue
		}
		out = append(out, passed(name, "%s resolves to %s.", host, strings.Join(addrs, ", ")))
	}
	slices.SortFunc(out, func(a, b check) int { return strings.Compare(a.Name, b.Name) })
	return out
}

func checkCertificate(cfg *config.Config) check {
	const name = "certificate"
	pair, err := tls.LoadX509KeyPair(cfg.Certificate.Cert, cfg.Certificate.Key)
	if err != nil {
		return failed(name, err.Error(), "Put a matching PEM certificate and key at certificate.cert and certificate.key.")
	}
	for _, host := range []string{"app-example." + cfg.BaseDomain, urls.ControlHostname(cfg)} {
		if pair.Leaf.VerifyHostname(host) != nil {
			return failed(name, "The certificate is not valid for "+host+".", "Request one for *."+cfg.BaseDomain+" and "+urls.ControlHostname(cfg)+".")
		}
	}
	left := time.Until(pair.Leaf.NotAfter)
	switch {
	case left <= 0:
		return failed(name, "The certificate expired on "+pair.Leaf.NotAfter.Format(time.DateOnly)+".", "Renew it. Bento takes the new files over within a minute.")
	case left < config.CertificateWarning:
		return check{name, checkWarn, "The certificate expires on " + pair.Leaf.NotAfter.Format(time.DateOnly) + ".", "Renew it. Bento takes the new files over within a minute."}
	}
	return passed(name, "Valid for *.%s until %s.", cfg.BaseDomain, pair.Leaf.NotAfter.Format(time.DateOnly))
}

// checkSnapshots writes to the bucket, because a key that may only read shows
// nowhere else before the first snapshot fails.
func (c *call) checkSnapshots(cfg *config.Config) check {
	const name = "snapshots"
	keep := "Keep a copy of " + cfg.KeyFile + " elsewhere, too: a restore needs it."
	if cfg.Blob.LostWith(cfg.DataDir) {
		return check{name, checkWarn, "Snapshots stay on this server, in " + cfg.Blob.Dir + ", and are lost together with it.",
			"Set blob.endpoint, blob.bucket, blob.access_key and blob.secret_key_file to an S3 bucket elsewhere. " + keep}
	}
	if cfg.Blob.Bucket == "" {
		return passed(name, "Snapshots go to %s. That has to be a disk of another machine. %s", cfg.Blob.Dir, keep)
	}
	ctx, cancel := context.WithTimeout(c.ctx, checkTimeout)
	defer cancel()
	store, err := blob.NewS3(cfg.Blob)
	if err == nil {
		err = probe(ctx, store)
	}
	if err != nil {
		return failed(name, "The bucket "+cfg.Blob.Bucket+" cannot be used: "+err.Error(), "Check the settings under blob, and that the access key may list, read, write and delete there.")
	}
	return passed(name, "The bucket %s takes snapshots. %s", cfg.Blob.Bucket, keep)
}

func probe(ctx context.Context, store core.BlobStore) error {
	const key = "doctor/probe"
	if err := store.Put(ctx, key, strings.NewReader("bento"), -1); err != nil {
		return err
	}
	if _, err := store.List(ctx, "doctor/"); err != nil {
		return err
	}
	body, err := store.Get(ctx, key)
	if err != nil {
		return err
	}
	body.Close()
	return store.Delete(ctx, key)
}

func checkAlerts(cfg *config.Config) check {
	const name, fix = "alerts", "Set alerts.webhook to the address of a chat channel, or alerts.smtp and alerts.operators for mail."
	if !cfg.Alerts.ReachOperators() {
		return check{name, checkWarn, "Alerts reach nobody. They are only in the log and on the System page.", fix}
	}
	if file := cfg.Alerts.WebhookFile; file != "" {
		if hook, err := config.Secret(file, ""); err != nil {
			return failed(name, "The chat address cannot be read: "+err.Error(), "Write the address into "+file+".")
		} else if hook == "" {
			return check{name, checkWarn, file + " is empty, so no alert reaches the chat.", "Write the address into it."}
		}
	}
	return passed(name, "Alerts have a channel. This check sends nothing.")
}

var doctorClient = &http.Client{Timeout: checkTimeout, Transport: urls.Transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (c *call) fetch(target, user, password string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(c.ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	if password != "" {
		req.SetBasicAuth(user, password)
	}
	res, err := doctorClient.Do(req)
	if err != nil {
		return nil, errors.Unwrap(err) // the outer error repeats the address
	}
	return res, nil
}

// tokenPlace says where config.Secret takes a token from.
func tokenPlace(file, env string) string {
	if env != "" && (file == "" || os.Getenv(env) != "") {
		return "the environment variable " + env
	}
	return file
}

func (c *call) checkGit(cfg *config.Config) check {
	const name = "git-host"
	token, err := config.Secret(cfg.Git.TokenFile, cfg.Git.TokenEnv)
	if err == nil && token == "" {
		err = errors.New("it is empty")
	}
	if err != nil {
		return failed(name, "The Git token cannot be read: "+err.Error(), "Write an access token with read access to code and write access to pull request comments and status into "+tokenPlace(cfg.Git.TokenFile, cfg.Git.TokenEnv)+".")
	}
	res, err := c.fetch(strings.TrimSuffix(cfg.Git.URL, "/")+"/_apis/git/repositories?api-version="+url.QueryEscape(cfg.Git.APIVersion), "", token)
	if err != nil {
		return failed(name, cfg.Git.URL+" does not answer: "+err.Error(), "Check git.url and that this server may connect to it.")
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode == http.StatusOK:
		return passed(name, "%s accepts the token.", cfg.Git.URL)
	case res.StatusCode == http.StatusNotFound:
		return failed(name, cfg.Git.URL+" is not an Azure DevOps project.", "Set git.url to the address of the project, collection included.")
	case res.StatusCode >= 500:
		return failed(name, fmt.Sprintf("%s answers with status %d.", cfg.Git.URL, res.StatusCode), "Wait until the Git host works again. Bento keeps retrying.")
	}
	// A rejected token is answered with 401, 403, or a redirect or page to sign in.
	return failed(name, "The Git host rejects the token.", "Create a new access token and write it into "+tokenPlace(cfg.Git.TokenFile, cfg.Git.TokenEnv)+".")
}

func (c *call) checkRegistry(cfg *config.Config) check {
	const name = "registry"
	token, err := config.Secret(cfg.Registry.TokenFile, cfg.Registry.TokenEnv)
	if err != nil {
		return failed(name, "The registry token cannot be read: "+err.Error(), "Write a read-only token into "+cfg.Registry.TokenFile+".")
	}
	scheme := "https"
	if cfg.Registry.Insecure {
		scheme = "http"
	}
	host := registry.Host(cfg.Registry.URL)
	res, err := c.fetch(scheme+"://"+host+"/v2/", cfg.Registry.User, token)
	if err != nil {
		return failed(name, host+" does not answer: "+err.Error(), "Check registry.url and that this server may connect to it.")
	}
	res.Body.Close()
	challenge := res.Header.Get("WWW-Authenticate")
	if res.StatusCode == http.StatusUnauthorized && strings.HasPrefix(challenge, "Bearer ") {
		// The registry has a token server; the login is checked there.
		q, realm := url.Values{}, ""
		for name, value := range registry.ChallengeParams(challenge) {
			if name == "realm" {
				realm = value
			} else {
				q.Set(name, value)
			}
		}
		if res, err = c.fetch(realm+"?"+q.Encode(), cfg.Registry.User, token); err != nil {
			return failed(name, "The registry's token server does not answer: "+err.Error(), "Check that this server may connect to "+realm+".")
		}
		res.Body.Close()
	}
	switch {
	case res.StatusCode == http.StatusOK:
		return passed(name, "%s accepts the login.", host)
	case res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden:
		return failed(name, "The registry rejects the login.", "Set registry.user and write a valid read-only token into "+cmp.Or(tokenPlace(cfg.Registry.TokenFile, cfg.Registry.TokenEnv), "a file that registry.token_file names")+".")
	}
	return failed(name, fmt.Sprintf("%s answers with status %d.", host, res.StatusCode), "Check that registry.url is a container registry.")
}

func (c *call) checkShared(cfg *config.Config) []check {
	cat, err := catalog.LoadCentral(cfg.Catalog)
	if err != nil {
		return []check{failed("catalog", err.Error(), "Correct "+cfg.Catalog+", or run bento init to draft one.")}
	}
	var out []check
	if errs := catalog.Validate(cat.Components, cat, cfg.Registry.URL, cfg.BaseDomain); len(errs) > 0 {
		var problems []string
		for _, e := range errs {
			problems = append(problems, e.Message)
		}
		out = append(out, failed("catalog", strings.Join(problems, "; "), "Correct "+cfg.Catalog+". The control service does not start with it."))
	} else {
		out = append(out, passed("catalog", "%d components and %d dependencies.", len(cat.Components), len(cat.Dependencies)))
	}
	if cfg.Auth.Kind == "shared" {
		if err := catalog.CheckSignIn(cfg.Auth.Service, cat); err != nil {
			out = append(out, failed("sign-in", "Nobody can sign in to Bento: "+errMessage(err), "Complete the shared service in "+cfg.Catalog+". Until then bento admin-link signs an admin in."))
		} else {
			out = append(out, passed("sign-in", "People sign in through the shared service %s.", cfg.Auth.Service))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(cat.Dependencies)) {
		d := cat.Dependencies[name]
		if len(d.Ports) == 0 || !slices.Contains(d.Modes, core.ModeShared) {
			continue
		}
		addr, fix := cfg.Shared.ServerAddress(name, d.Ports[0]), "Bento starts this server itself. Read its log with docker logs, or restart the control service."
		if d.Server != nil {
			addr, fix = net.JoinHostPort(d.Server.Host, strconv.Itoa(d.Ports[0])), "Start the server, or correct dependencies."+name+".server in the catalog."
		}
		conn, err := (&net.Dialer{Timeout: checkTimeout}).DialContext(c.ctx, "tcp", addr)
		if err != nil {
			out = append(out, failed("server-"+name, "The shared "+string(d.Engine)+" server at "+addr+" does not answer.", fix))
			continue
		}
		_ = conn.Close()
		out = append(out, passed("server-"+name, "The shared %s server at %s answers.", d.Engine, addr))
	}
	return out
}

func (c *call) checkControl(server string) check {
	const name = "control-service"
	res, err := c.fetch(server+"/readyz", "", "")
	if err != nil {
		fix := "Start it with systemctl start bento, and read its log with journalctl -u bento."
		if _, ok := errors.AsType[x509.UnknownAuthorityError](err); ok {
			fix = "Install the certificate authority of your certificate on this machine."
		}
		return failed(name, server+" does not answer: "+err.Error(), fix)
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusOK {
		return passed(name, "%s is ready.", server)
	}
	detail, _ := io.ReadAll(io.LimitReader(res.Body, 2000))
	return failed(name, fmt.Sprintf("%s is not ready: %s", server, strings.Join(strings.Fields(string(detail)), " ")), "Fix the check it names. journalctl -u bento shows more.")
}

func (c *call) checkClient() []check {
	server, token, err := c.connection()
	if err != nil {
		return []check{failed("login", err.Error(), "Run bento login with the address of your Bento server.")}
	}
	control := c.checkControl(server)
	if control.Result == checkFail {
		control.Fix = "Check your network connection or VPN. If others cannot reach it either, ask an admin."
		return []check{control}
	}
	out := []check{control}
	if _, err := token(c.ctx); err != nil {
		out = append(out, failed("login", errMessage(err), "Run bento login."))
	} else if me, err := client.New(server, token).Me(c.ctx); err != nil {
		out = append(out, failed("login", errMessage(err), "Run bento login."))
	} else {
		out = append(out, passed("login", "Signed in as %s.", me.Identity.ID))
	}
	if k, err := c.readCheckout(); err != nil {
		out = append(out, check{"repository", checkWarn, errMessage(err) + ".", "bento up needs a checkout with a branch. Other commands work anywhere."})
	} else {
		out = append(out, passed("repository", "%s on branch %s.", k.repo, k.branch))
	}
	return out
}

func errMessage(err error) string {
	if e, ok := errors.AsType[*core.Error](err); ok {
		return e.Message
	}
	return err.Error()
}
