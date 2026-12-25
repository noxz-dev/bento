package logs

import (
	"cmp"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"bento/internal/core"
)

// maxRefused bounds the destinations that are remembered. A component can ask
// for any number of made-up names.
const maxRefused = 1000

// Refused counts the outbound calls the gates refused, per environment and
// destination, since the control process started or the destination was allowed.
// The zero value is ready.
type Refused struct {
	mu    sync.Mutex
	calls map[refusedKey]*core.RefusedCall
}

type refusedKey struct {
	env, host string
	port      int
}

// scan finds the lines a gate writes for each refused call.
func (r *Refused) scan(env string, lines []core.LogLine) {
	for _, l := range lines {
		if !strings.HasPrefix(l.Text, `{"bento":"refused"`) {
			continue
		}
		var call struct {
			Host string `json:"host"`
			Port int    `json:"port"`
		}
		if json.Unmarshal([]byte(l.Text), &call) == nil && len(call.Host) <= 253 {
			r.add(refusedKey{env, call.Host, call.Port}, l.At)
		}
	}
}

func (r *Refused) add(k refusedKey, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.calls[k]
	if c == nil {
		if r.calls == nil {
			r.calls = map[refusedKey]*core.RefusedCall{}
		}
		if len(r.calls) >= maxRefused {
			r.forgetOldest()
		}
		c = &core.RefusedCall{Env: k.env, Host: k.host, Port: k.port}
		r.calls[k] = c
	}
	c.Count++
	if at.After(c.Last) {
		c.Last = at
	}
}

func (r *Refused) forgetOldest() {
	var oldest refusedKey
	var at time.Time
	for k, c := range r.calls {
		if at.IsZero() || c.Last.Before(at) {
			oldest, at = k, c.Last
		}
	}
	delete(r.calls, oldest)
}

// Forget drops the calls that are allowed now. One that is still refused comes back.
func (r *Refused) Forget(allowed func(host string, port int) bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	maps.DeleteFunc(r.calls, func(k refusedKey, _ *core.RefusedCall) bool { return allowed(k.host, k.port) })
}

// List returns the refused calls, the newest first.
func (r *Refused) List() []core.RefusedCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]core.RefusedCall, 0, len(r.calls))
	for _, c := range r.calls {
		out = append(out, *c)
	}
	slices.SortFunc(out, func(a, b core.RefusedCall) int {
		return cmp.Or(b.Last.Compare(a.Last), cmp.Compare(a.Env, b.Env), cmp.Compare(a.Host, b.Host), cmp.Compare(a.Port, b.Port))
	})
	return out
}
