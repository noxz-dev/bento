package gate

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"time"
)

const dialTimeout = 10 * time.Second

// blockedRanges are not public but not covered by the predicates of netip.
var blockedRanges = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), // CGNAT
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"), // NAT64 wraps any IPv4 address, private ones included
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2002::/16"), // 6to4, the same
}

// public reports whether an address is reachable without an admin's permission.
func public(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsGlobalUnicast() || a.IsPrivate() {
		return false
	}
	for _, p := range blockedRanges {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

// allows reports whether the allowlist entry covers host and port.
func (a Allow) allows(host string, port int) bool {
	if a.Port != port && (a.Port != 0 || (port != 80 && port != 443)) {
		return false
	}
	want := normalHost(a.Host)
	if suffix, wild := strings.CutPrefix(want, "*."); wild {
		if _, err := netip.ParseAddr(host); err == nil {
			return false
		}
		return strings.HasSuffix(host, "."+suffix) && len(host) > len(suffix)+1
	}
	return want == host
}

func normalHost(h string) string { return strings.ToLower(strings.TrimSuffix(h, ".")) }

type refusedError struct{ msg string }

func (e *refusedError) Error() string { return e.msg }

// dialer resolves a name once and connects to the address it checked, so a
// second lookup cannot move the connection elsewhere.
type dialer struct {
	lookup func(ctx context.Context, host string) ([]netip.Addr, error)
	dial   func(ctx context.Context, network, addr string) (net.Conn, error)
}

func (d dialer) connect(ctx context.Context, host string, port int, permitted func(netip.Addr) bool) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	addrs, err := d.lookup(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("resolve %s: %w", host, err)
	}
	var last error
	for _, a := range addrs {
		a = a.Unmap()
		if a.IsUnspecified() || a.IsMulticast() || !permitted(a) {
			last = &refusedError{fmt.Sprintf("%s resolves to %s, which is not a public address", host, a)}
			continue
		}
		c, err := d.dial(ctx, "tcp", netip.AddrPortFrom(a, uint16(port)).String())
		if err == nil {
			return c, nil
		}
		last = err
	}
	if last == nil {
		last = fmt.Errorf("%s has no address", host)
	}
	return nil, last
}

func outside(private bool) func(netip.Addr) bool {
	return func(a netip.Addr) bool { return private || public(a) }
}

func systemLookup(ctx context.Context, host string) ([]netip.Addr, error) {
	if a, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{a}, nil
	}
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

// attached reports whether an address is on a network this container is
// attached to. A service that is not running does not resolve inside, and the
// lookup then falls through to the host's DNS; its answer must not be dialed.
func attached(a netip.Addr) bool {
	ifs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, i := range ifs {
		if p, err := netip.ParsePrefix(i.String()); err == nil && p.Masked().Contains(a) {
			return true
		}
	}
	return false
}
