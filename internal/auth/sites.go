package auth

import (
	"net"
	"net/http"
	"net/url"
	"strings"

	"bento/internal/config"
)

// Sites knows which hostnames belong to an installation.
type Sites struct {
	Scheme  string
	Control string
	Base    string
}

func SitesOf(cfg *config.Config) Sites {
	s := Sites{Scheme: "https", Control: strings.ToLower(cfg.ControlHost), Base: strings.ToLower(cfg.BaseDomain)}
	if cfg.InsecureTLS {
		s.Scheme = "http"
	}
	return s
}

// Hostname is the request's host in lower case, without port and trailing dot.
func Hostname(r *http.Request) string {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.TrimSuffix(strings.ToLower(host), ".")
}

func (s Sites) IsControl(host string) bool { return host == s.Control }

// Environment splits <expose>-<environment>.<base domain>.
func (s Sites) Environment(host string) (expose, env string, ok bool) {
	if s.IsControl(host) {
		return "", "", false
	}
	label, found := strings.CutSuffix(host, "."+s.Base)
	if !found || strings.Contains(label, ".") {
		return "", "", false
	}
	expose, env, ok = strings.Cut(label, "-")
	return expose, env, ok && expose != "" && env != ""
}

// URL builds an address on another hostname of the installation, on the port the
// request came in on.
func (s Sites) URL(r *http.Request, host, pathAndQuery string) string {
	if _, port, err := net.SplitHostPort(r.Host); err == nil && port != "" {
		host = net.JoinHostPort(host, port)
	}
	return s.Scheme + "://" + host + pathAndQuery
}

// ReturnTo accepts a path on the control host, or a URL on the control host or
// on an environment's hostname, on the same scheme and port. Everything else
// would make the sign-in an open redirect.
func (s Sites) ReturnTo(r *http.Request, raw string) (*url.URL, bool) {
	if raw == "" || strings.ContainsFunc(raw, func(c rune) bool { return c < 0x20 || c == 0x7f || c == '\\' }) {
		return nil, false
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Opaque != "" {
		return nil, false
	}
	if u.Scheme == "" && u.Host == "" {
		if !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") {
			return nil, false
		}
		u, err = url.Parse(s.URL(r, s.Control, raw))
		return u, err == nil
	}
	if u.Scheme != s.Scheme {
		return nil, false
	}
	host := strings.ToLower(u.Hostname())
	_, _, env := s.Environment(host)
	if !env && !s.IsControl(host) {
		return nil, false
	}
	_, port, _ := net.SplitHostPort(r.Host)
	if u.Port() != port {
		return nil, false
	}
	return u, true
}

// LocalPath returns raw when it is a path on the current hostname, and / otherwise.
func LocalPath(raw string) string {
	if !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || strings.ContainsFunc(raw, func(c rune) bool { return c < 0x20 || c == 0x7f || c == '\\' }) {
		return "/"
	}
	return raw
}
