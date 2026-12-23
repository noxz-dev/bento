package runner_test

import (
	"context"
	"io"
	"net"
	"strings"
	"sync"
	"testing"

	"bento/internal/core"
	"bento/internal/gate"
	"bento/internal/protocol"
)

// A gate on a host without the shared servers reaches one through the runner,
// again after the runner has restarted, and only what control allows.
func TestTunnelToASharedServer(t *testing.T) {
	h := newHost(t)
	l, err := net.Listen("tcp", "127.0.0.1:0") // not reachable from a container
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				b := make([]byte, 5)
				io.ReadFull(c, b)
				io.WriteString(c, "database got "+string(b))
			}()
		}
	}()
	var mu sync.Mutex
	var asked []protocol.DialShared
	h.pool.DialShared = func(ctx context.Context, host core.HostID, d protocol.DialShared) (net.Conn, error) {
		mu.Lock()
		asked = append(asked, d)
		mu.Unlock()
		if host != h.opts.HostID || d.Name != "postgres" {
			return nil, core.Errorf(core.ReasonForbidden, "not yours")
		}
		return (&net.Dialer{}).DialContext(ctx, "tcp", l.Addr().String())
	}
	p := h.project("tunnel", "tunnel")
	p.add(h.prefix, "box", shell("sleep 1000"), nil)
	p.gate(h.prefix, gate.Config{Env: "tunnel", TunnelKey: "sesame", Forwards: []gate.Forward{
		{Name: "postgres", Port: 5432, Upstream: "host.docker.internal:1", Private: true, Tunnel: true},
		{Name: "mongo", Port: 27017, Upstream: "host.docker.internal:1", Private: true, Tunnel: true},
	}})
	h.apply(p)
	query := func(port string) string {
		out, _ := docker("exec", p.container("box"), "sh", "-c", "echo hello | nc -w 15 gate "+port)
		return strings.TrimSpace(out)
	}
	for i := range 10 { // more than wait at once
		if got := query("5432"); got != "database got hello" {
			t.Fatalf("connection %d: %q", i, got)
		}
	}
	if got := query("27017"); got != "" {
		t.Errorf("a refused server answered %q", got)
	}
	h.stop()
	h.start()
	if got := query("5432"); got != "database got hello" {
		t.Errorf("after a restart of the runner: %q", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if asked[0] != (protocol.DialShared{Env: "tunnel", Name: "postgres", Port: 5432}) {
		t.Errorf("control was asked for %+v", asked[0])
	}
}
