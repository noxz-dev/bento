// Package urls builds the public addresses of an installation from its config,
// and reaches the ones that only exist on the own machine.
package urls

import (
	"cmp"
	"context"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"bento/internal/config"
	"bento/internal/core"
)

// Scheme is http in development mode (insecure_http) and https otherwise.
func Scheme(cfg *config.Config) string {
	if cfg.InsecureTLS {
		return "http"
	}
	return "https"
}

// ControlHostname is control_host in lower case and without a port.
func ControlHostname(cfg *config.Config) string {
	host, _ := split(cfg.ControlHost)
	return strings.ToLower(host)
}

// Control is the address of the dashboard and API, such as
// https://bento.example.internal or http://bento.localhost:8080.
func Control(cfg *config.Config) string { return build(cfg, ControlHostname(cfg)) }

// Environment is the address of an exposed component.
func Environment(cfg *config.Config, expose, env string) string {
	return build(cfg, core.Hostname(expose, env, cfg.BaseDomain))
}

func build(cfg *config.Config, host string) string {
	scheme := Scheme(cfg)
	if p := port(cfg); p != "" && p != "0" && p != defaultPorts[scheme] {
		host = net.JoinHostPort(host, p)
	}
	return scheme + "://" + host
}

var defaultPorts = map[string]string{"http": "80", "https": "443"}

// Port is where an address leads, such as 443 for https without a port.
func Port(address string) string {
	u, err := url.Parse(address)
	if err != nil {
		return ""
	}
	return cmp.Or(u.Port(), defaultPorts[u.Scheme])
}

// port is what clients connect to: the port written in control_host, for a
// server behind a port forwarding, else the one Bento listens on.
func port(cfg *config.Config) string {
	if _, p := split(cfg.ControlHost); p != "" {
		return p
	}
	_, p := split(cfg.Listen)
	return p
}

func split(addr string) (host, port string) {
	if h, p, err := net.SplitHostPort(addr); err == nil {
		return h, p
	}
	return addr, ""
}

// Transport is the default transport of net/http that also knows that every name
// below .localhost is this machine. Browsers and curl know it. The resolver of a
// static binary asks a DNS server, which does not.
var Transport http.RoundTripper = transport()

func transport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DialContext = dial
	t.Proxy = func(r *http.Request) (*url.URL, error) {
		if below(r.URL.Hostname()) {
			return nil, nil
		}
		return http.ProxyFromEnvironment(r)
	}
	return t
}

func dial(ctx context.Context, network, addr string) (net.Conn, error) {
	if host, port := split(addr); below(host) {
		addr = net.JoinHostPort("localhost", port)
	}
	return (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext(ctx, network, addr)
}

// OwnMachine reports whether a host name always leads to this machine, so that
// what is sent there crosses no network.
func OwnMachine(host string) bool {
	ip, err := netip.ParseAddr(strings.Trim(host, "[]"))
	return err == nil && ip.Unmap().IsLoopback() || strings.EqualFold(host, "localhost") || below(host)
}

func below(host string) bool {
	return strings.HasSuffix(strings.ToLower(strings.TrimSuffix(host, ".")), ".localhost")
}
