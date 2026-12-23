package runner

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"

	"bento/internal/core"
	"bento/internal/gate"
	"bento/internal/protocol"
)

const (
	// offered is how many connections wait at each gate. Another one is offered
	// whenever one is taken, so this is no limit on those in use.
	offered      = 4
	offerRetry   = time.Second
	sharedDialed = 10 * time.Second
)

// tunnels offers the gates of this host connections to the shared servers. See
// gate.Park for the way it goes.
type tunnels struct {
	dial func(ctx context.Context, d protocol.DialShared) (net.Conn, error)

	mu    sync.Mutex
	gates map[string]context.CancelFunc // by container and address
}

// sync follows the containers: it begins with new gates and ends with those that
// are gone.
func (t *tunnels) sync(ctx context.Context, wg *sync.WaitGroup, list []container) {
	t.mu.Lock()
	defer t.mu.Unlock()
	here := map[string]bool{}
	for _, c := range list {
		if c.label(labelService) != core.GateService || !c.State.Running {
			continue
		}
		addr, key := c.published(gate.IngressPort), tunnelKey(c)
		if addr == "" || key == "" {
			continue
		}
		id := c.ID + " " + addr
		here[id] = true
		if t.gates[id] != nil {
			continue
		}
		ctx, cancel := context.WithCancel(ctx)
		t.gates[id] = cancel
		env := core.EnvID(c.label(labelEnv))
		for range offered {
			wg.Go(func() { t.offer(ctx, wg, addr, key, env) })
		}
	}
	for id, cancel := range t.gates {
		if !here[id] {
			cancel()
			delete(t.gates, id)
		}
	}
}

func tunnelKey(c container) string {
	for _, kv := range c.Config.Env {
		if raw, ok := strings.CutPrefix(kv, gate.ConfigEnv+"="); ok {
			var cfg gate.Config
			_ = json.Unmarshal([]byte(raw), &cfg)
			return cfg.TunnelKey
		}
	}
	return ""
}

func (t *tunnels) offer(ctx context.Context, wg *sync.WaitGroup, addr, key string, env core.EnvID) {
	for ctx.Err() == nil {
		c, err := (&net.Dialer{Timeout: sharedDialed}).DialContext(ctx, "tcp", addr)
		var want gate.Dial
		if err == nil {
			stop := context.AfterFunc(ctx, func() { c.Close() })
			if want, err = gate.Park(c, key); err == nil {
				wg.Go(func() {
					defer stop()
					t.connect(ctx, c, protocol.DialShared{Env: env, Name: want.Name, Port: want.Port})
				})
				continue
			}
			stop()
			c.Close()
		}
		if ctx.Err() == nil {
			slog.Debug("the gate takes no connection", "env", env, "error", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(offerRetry):
		}
	}
}

func (t *tunnels) connect(ctx context.Context, c net.Conn, d protocol.DialShared) {
	defer c.Close()
	dialing, cancel := context.WithTimeout(ctx, sharedDialed)
	up, err := t.dial(dialing, d)
	cancel()
	if err != nil {
		slog.Warn("no connection to a shared server", "env", d.Env, "server", d.Name, "error", err)
		if e, ok := errors.AsType[*core.Error](err); ok {
			err = errors.New(e.Message)
		}
		gate.Refuse(c, err)
		return
	}
	if gate.Accept(c) != nil {
		up.Close()
		return
	}
	gate.Splice(c, c, up)
}
