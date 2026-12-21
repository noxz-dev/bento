// Package registry asks a Docker Registry v2 which images exist.
package registry

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"bento/internal/config"
	"bento/internal/core"
)

// accept lists indexes first, so a multi-architecture tag resolves to the
// index and every host can pull its own architecture from the same digest.
var accept = strings.Join([]string{
	"application/vnd.oci.image.index.v1+json",
	"application/vnd.docker.distribution.manifest.list.v2+json",
	"application/vnd.oci.image.manifest.v1+json",
	"application/vnd.docker.distribution.manifest.v2+json",
}, ", ")

const (
	maxManifest = 8 << 20
	dockerHub   = "registry-1.docker.io"
)

// Client implements core.Registry. It sends the configured credentials only to
// the configured registry; every other registry is read anonymously.
type Client struct {
	host     string
	user     string
	insecure bool
	token    func() (string, error)
	http     *http.Client

	mu     sync.Mutex
	bearer map[string]bearer // by registry host and repository
}

type bearer struct {
	token   string
	expires time.Time
}

var _ core.Registry = (*Client)(nil)

func New(cfg config.Registry, token func() (string, error)) *Client {
	host, _, _ := strings.Cut(trimScheme(cfg.URL), "/")
	return &Client{
		host: host, user: cfg.User, insecure: cfg.Insecure, token: token,
		http:   &http.Client{Timeout: 20 * time.Second},
		bearer: map[string]bearer{},
	}
}

func trimScheme(s string) string {
	return strings.TrimPrefix(strings.TrimPrefix(s, "https://"), "http://")
}

// split separates the registry host from the repository, by Docker's rule: the
// first segment is a host when it has a dot or a port, or is "localhost".
func split(image string) (host, repo string) {
	image = trimScheme(image)
	first, rest, ok := strings.Cut(image, "/")
	if ok && (strings.ContainsAny(first, ".:") || first == "localhost") {
		if first == "docker.io" || first == "index.docker.io" {
			host, repo = dockerHub, rest
		} else {
			return first, rest
		}
	} else {
		host, repo = dockerHub, image
	}
	if !strings.Contains(repo, "/") {
		repo = "library/" + repo
	}
	return host, repo
}

func unavailable(cause error, format string, a ...any) error {
	return core.Wrap(core.ReasonRegistryUnavailable, cause, format, a...)
}

// Resolve returns the digest of image:tag. found is false only on a 404.
func (c *Client) Resolve(ctx context.Context, image, tag string) (core.Digest, bool, error) {
	host, repo := split(image)
	resp, err := c.manifest(ctx, http.MethodHead, host, repo, tag)
	if err != nil {
		return "", false, err
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", false, nil
	}
	if d, ok := digest(resp.Header.Get("Docker-Content-Digest")); ok {
		return d, true, nil
	}
	// The header is optional. The digest is the hash of the manifest itself.
	resp, err = c.manifest(ctx, http.MethodGet, host, repo, tag)
	if err != nil {
		return "", false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", false, nil
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxManifest+1))
	if err != nil {
		return "", false, unavailable(err, "read the manifest of %s:%s", image, tag)
	}
	if len(b) > maxManifest {
		return "", false, unavailable(nil, "the manifest of %s:%s is too large", image, tag)
	}
	sum := sha256.Sum256(b)
	return core.Digest("sha256:" + hex.EncodeToString(sum[:])), true, nil
}

var digestRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

func digest(s string) (core.Digest, bool) { return core.Digest(s), digestRE.MatchString(s) }

// manifest sends the request, and once more with credentials when the registry
// asks for them. It returns only 200 and 404 answers.
func (c *Client) manifest(ctx context.Context, method, host, repo, tag string) (*http.Response, error) {
	scheme := "https"
	if c.insecure && host == c.host {
		scheme = "http"
	}
	u := scheme + "://" + host + "/v2/" + repo + "/manifests/" + url.PathEscape(tag)
	send := func(authorize string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, u, nil)
		if err != nil {
			return nil, unavailable(err, "build the request to registry %s", host)
		}
		req.Header.Set("Accept", accept)
		if authorize != "" {
			req.Header.Set("Authorization", authorize)
		}
		resp, err := c.http.Do(req)
		if err != nil {
			return nil, unavailable(err, "registry %s did not answer", host)
		}
		return resp, nil
	}

	key := host + "/" + repo
	resp, err := send(c.cached(key))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		resp.Body.Close()
		authorize, err := c.answer(ctx, host, key, scheme, resp.Header.Values("WWW-Authenticate"))
		if err != nil {
			return nil, err
		}
		if resp, err = send(authorize); err != nil {
			return nil, err
		}
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotFound {
		resp.Body.Close()
		return nil, unavailable(nil, "registry %s answered HTTP %d for %s:%s", host, resp.StatusCode, repo, tag)
	}
	return resp, nil
}

func (c *Client) cached(key string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if b, ok := c.bearer[key]; ok && time.Now().Before(b.expires) {
		return "Bearer " + b.token
	}
	return ""
}

// credentials returns the configured login, or empty strings for a foreign registry.
func (c *Client) credentials(host string) (user, pass string, err error) {
	if host != c.host || c.token == nil {
		return "", "", nil
	}
	if pass, err = c.token(); err != nil {
		return "", "", unavailable(err, "read the registry token")
	}
	return c.user, pass, nil
}

var challengeParam = regexp.MustCompile(`([a-zA-Z_]+)="([^"]*)"`)

// answer turns the registry's challenge into an Authorization header.
func (c *Client) answer(ctx context.Context, host, key, scheme string, challenges []string) (string, error) {
	user, pass, err := c.credentials(host)
	if err != nil {
		return "", err
	}
	basic := false
	for _, ch := range challenges {
		kind, rest, _ := strings.Cut(ch, " ")
		switch strings.ToLower(kind) {
		case "basic":
			basic = true
		case "bearer":
			params := map[string]string{}
			for _, m := range challengeParam.FindAllStringSubmatch(rest, -1) {
				params[strings.ToLower(m[1])] = m[2]
			}
			return c.fetchBearer(ctx, host, key, scheme, params, user, pass)
		}
	}
	if !basic || pass == "" {
		return "", unavailable(nil, "registry %s wants a login; check registry.user and registry.token_file", host)
	}
	req := http.Request{Header: http.Header{}}
	req.SetBasicAuth(user, pass)
	return req.Header.Get("Authorization"), nil
}

func (c *Client) fetchBearer(ctx context.Context, host, key, scheme string, params map[string]string, user, pass string) (string, error) {
	realm, err := url.Parse(params["realm"])
	if err != nil || realm.Host == "" {
		return "", unavailable(err, "registry %s names no token service", host)
	}
	if scheme == "https" && realm.Scheme != "https" {
		return "", unavailable(nil, "registry %s wants the login sent over plain HTTP", host)
	}
	q := realm.Query()
	for _, p := range []string{"service", "scope"} {
		if params[p] != "" {
			q.Set(p, params[p])
		}
	}
	realm.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, realm.String(), nil)
	if err != nil {
		return "", unavailable(err, "build the token request for registry %s", host)
	}
	if pass != "" {
		req.SetBasicAuth(user, pass)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", unavailable(err, "the token service of registry %s did not answer", host)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", unavailable(nil, "the token service of registry %s answered HTTP %d; check registry.user and registry.token_file", host, resp.StatusCode)
	}
	var t struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&t); err != nil {
		return "", unavailable(err, "read the token of registry %s", host)
	}
	if t.Token == "" {
		t.Token = t.AccessToken
	}
	if t.Token == "" {
		return "", unavailable(nil, "the token service of registry %s sent no token", host)
	}
	// The protocol's default lifetime is 60 seconds. Renew a little early.
	life := time.Duration(max(t.ExpiresIn, 60)) * time.Second
	c.mu.Lock()
	c.bearer[key] = bearer{token: t.Token, expires: time.Now().Add(life - 10*time.Second)}
	c.mu.Unlock()
	return "Bearer " + t.Token, nil
}
