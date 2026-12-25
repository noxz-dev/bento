package gate

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// park offers one connection as the runner does and connects it to addr.
func (w *world) park(key string, addr func(Dial) (string, error)) <-chan error {
	c := w.conn(IngressPort)
	done := make(chan error, 1)
	go func() {
		defer c.Close()
		d, err := Park(c, key)
		if err != nil {
			done <- err
			return
		}
		target, err := addr(d)
		if err != nil {
			Refuse(c, err)
			done <- err
			return
		}
		up, err := net.Dial("tcp", target)
		if err == nil {
			err = Accept(c)
		}
		if err == nil {
			Splice(c, c, up)
		}
		done <- err
	}()
	return done
}

func TestTunnel(t *testing.T) {
	w := start(t, Config{TunnelKey: "right", Forwards: []Forward{
		{Name: "postgres", Port: 5432, Upstream: "host.docker.internal:15432", Private: true, Tunnel: true},
	}}, nil, nil)
	db := echo(t)

	if err := <-w.park("wrong", nil); err == nil || !strings.Contains(err.Error(), "key") {
		t.Errorf("a wrong key: %v", err)
	}

	ask := func() string {
		c := w.conn(5432)
		io.WriteString(c, "query")
		c.(*net.TCPConn).CloseWrite()
		b, _ := io.ReadAll(c)
		return string(b)
	}
	// The client comes first and waits for the runner.
	early := make(chan string)
	go func() { early <- ask() }()
	first := w.park("right", func(d Dial) (string, error) {
		if d != (Dial{"postgres", 5432}) {
			return "", fmt.Errorf("asked for %+v", d)
		}
		return db, nil
	})
	if got := <-early; got != "got query" {
		t.Errorf("through the tunnel: %q", got)
	}
	if err := <-first; err != nil {
		t.Error(err)
	}

	// A connection of a runner that is gone is passed over.
	dead := w.conn(IngressPort)
	io.WriteString(dead, "TUNNEL right\n")
	if line, err := readLine(dead); line != "OK" || err != nil {
		t.Fatal(line, err)
	}
	dead.Close()
	w.park("right", func(Dial) (string, error) { return db, nil })
	if got := ask(); got != "got query" {
		t.Errorf("after a dead connection: %q", got)
	}

	w.park("right", func(Dial) (string, error) { return "", fmt.Errorf("not\nallowed") })
	if got := ask(); got != "" {
		t.Errorf("a refused connection carried %q", got)
	}
	if len(w.dials()) != 0 {
		t.Errorf("the gate dialed %v itself", w.dials())
	}
}

func TestNoTunnelWithoutAKey(t *testing.T) {
	w := start(t, Config{}, nil, nil)
	for _, line := range []string{"TUNNEL \n", "TUNNEL x\n"} {
		c := w.conn(IngressPort)
		io.WriteString(c, line)
		if got, _ := readLine(c); !strings.HasPrefix(got, "ERR ") {
			t.Errorf("%q was answered with %q", line, got)
		}
	}
}

func TestSharedServiceThroughTheTunnel(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s for %s", r.URL.Path, r.Header.Get("X-Bento-Environment"))
	}))
	defer s.Close()
	w := start(t, Config{Env: "login", TunnelKey: "k", Shared: []Shared{{Name: "auth", Port: 4000, Upstream: "http://host.docker.internal:4000", Tunnel: true}}}, nil, nil)
	w.park("k", func(d Dial) (string, error) {
		if d != (Dial{"auth", 4000}) {
			return "", fmt.Errorf("asked for %+v", d)
		}
		return s.Listener.Addr().String(), nil
	})
	c := w.conn(4000)
	fmt.Fprint(c, "GET /me HTTP/1.1\r\nHost: auth\r\nConnection: close\r\n\r\n")
	if b, _ := io.ReadAll(c); !strings.HasSuffix(string(b), "/me for login") {
		t.Errorf("got %q", b)
	}
}
