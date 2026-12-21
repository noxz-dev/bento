package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"bento/internal/api/wire"
	"bento/internal/core"
)

const (
	keepAlive  = 15 * time.Second
	writeGrace = 30 * time.Second
	// streamAge ends a stream so that its reader authenticates again. Readers
	// reconnect with the last ID and miss nothing.
	streamAge = time.Hour
)

var commitRE = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

func writeOK(w http.ResponseWriter, v any) { wire.WriteJSON(w, http.StatusOK, v) }

func wire404(w http.ResponseWriter, r *http.Request) {
	wire.WriteError(w, core.Errorf(core.ReasonNotFound, "the API has no %s %s", r.Method, r.URL.Path))
}

// events streams core.Event as server-sent events: the sequence number is the ID
// and there is no event name, so EventSource.onmessage receives all of them.
// Without Last-Event-ID and ?after= the stream starts now; after=0 replays
// everything that is still stored.
func (s *server) events(w http.ResponseWriter, r *http.Request, actor core.Identity) error {
	ctx, env := r.Context(), r.PathValue("env")
	q := query(r, "after")
	after := q.number("after")
	resume := q.q.Has("after")
	if id := r.Header.Get("Last-Event-ID"); id != "" { // newer than the address of a reconnecting EventSource
		n, err := strconv.ParseInt(id, 10, 64)
		if err != nil || n < 0 {
			q.fail("Last-Event-ID", "a sequence number")
		}
		after, resume = n, true
	}
	if q.err != nil {
		return q.err
	}
	if !resume {
		newest, err := s.Ops.Timeline(ctx, actor, core.AuditFilter{Env: env, Limit: 1})
		if err != nil {
			return err
		}
		if len(newest) > 0 {
			after = newest[0].Seq
		}
	}
	events, err := s.Ops.Events(ctx, actor, env, after)
	if err != nil {
		return err
	}

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	out := http.NewResponseController(w)
	send := func(format string, a ...any) bool {
		_ = out.SetWriteDeadline(time.Now().Add(writeGrace)) // a reader that stopped reading must not hold the stream
		if _, err := fmt.Fprintf(w, format, a...); err != nil {
			return false
		}
		return out.Flush() == nil
	}
	if !send(": connected\n\n") {
		return nil
	}
	tick := time.NewTicker(keepAlive)
	defer tick.Stop()
	end := time.NewTimer(streamAge)
	defer end.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-end.C:
			return nil
		case <-tick.C:
			if !send(": ping\n\n") {
				return nil
			}
		case ev, ok := <-events:
			if !ok {
				return nil
			}
			raw, err := json.Marshal(ev)
			if err != nil {
				return nil
			}
			if !send("id: %d\ndata: %s\n\n", ev.Seq, raw) {
				return nil
			}
		}
	}
}
