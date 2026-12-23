package reconciler_test

import (
	"io"
	"net"
	"strconv"
	"testing"
	"time"

	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/protocol"
	"bento/internal/reconciler/reconcilertest"
)

func TestDialShared(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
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
			io.WriteString(c, "postgres")
			c.Close()
		}
	}()
	_, port, _ := net.SplitHostPort(l.Addr().String())
	published, _ := strconv.Atoi(port)

	w := reconcilertest.NewWith(t, reconcilertest.Options{Config: func(c *config.Config) {
		c.Shared.Bind = "127.0.0.1"
		c.Shared.Ports = map[string]map[int]int{"postgres": {5432: published}}
	}})
	w.AddHost("h1", 16*gib)
	w.Start()
	id := w.Create("shop")
	w.Await(id, time.Minute, core.StateReady)

	c, err := w.Manager().DialShared(t.Context(), "h1", protocol.DialShared{Env: id, Name: "postgres", Port: 5432})
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(c); string(b) != "postgres" {
		t.Errorf("got %q", b)
	}
	c.Close()
	for name, d := range map[string]struct {
		host core.HostID
		ask  protocol.DialShared
	}{
		"another host":           {"h2", protocol.DialShared{Env: id, Name: "postgres", Port: 5432}},
		"an unknown environment": {"h1", protocol.DialShared{Env: "nobody", Name: "postgres", Port: 5432}},
		"another port":           {"h1", protocol.DialShared{Env: id, Name: "postgres", Port: 22}},
		"a server it lacks":      {"h1", protocol.DialShared{Env: id, Name: "mongodb", Port: 27017}},
		"a component":            {"h1", protocol.DialShared{Env: id, Name: "api", Port: 80}},
	} {
		if _, err := w.Manager().DialShared(t.Context(), d.host, d.ask); !core.IsReason(err, core.ReasonForbidden) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
