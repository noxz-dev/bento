package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"bento/internal/core"
	"bento/internal/gate"
)

const controlSilence = 2 * time.Minute

// alert tells the operators that the control process cannot be reached. The
// control process cannot do that itself.
type alert struct {
	webhook string
	client  *http.Client
	host    core.HostID

	mu   sync.Mutex
	wake chan struct{}
	up   bool
	last error
}

func newAlert(webhook string, client *http.Client, host core.HostID) *alert {
	return &alert{webhook: webhook, client: client, host: host, wake: make(chan struct{}, 1)}
}

func (a *alert) link(err error) {
	a.mu.Lock()
	a.up, a.last = err == nil, err
	a.mu.Unlock()
	signal(a.wake)
}

func (a *alert) state() (up bool, last error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.up, a.last
}

func (a *alert) watch(ctx context.Context) {
	if a.webhook == "" {
		return
	}
	down := time.Now() // since when; zero while connected
	raised := false
	var next time.Time // no attempt before, after one that failed
	for {
		up, last := a.state()
		now := time.Now()
		if !up && down.IsZero() {
			down = now
		}
		var message string
		switch {
		case up && raised:
			message = fmt.Sprintf("bento: host %s reaches the control process again after %s.", a.host, now.Sub(down).Round(time.Second))
		case up:
			down = time.Time{}
		case !raised:
			next = later(next, down.Add(controlSilence))
			reason := "no connection"
			if last != nil {
				reason = last.Error()
			}
			message = fmt.Sprintf("bento: host %s has not reached the control process for %s: %s. Environments keep running, but their URLs do not answer and nothing changes.", a.host, now.Sub(down).Round(time.Second), reason)
		}
		var due <-chan time.Time
		if message != "" {
			if wait := next.Sub(now); wait > 0 {
				due = time.After(wait)
			} else if a.post(ctx, message) {
				raised, next = !raised, time.Time{}
				continue
			} else {
				next = now.Add(time.Minute)
				continue
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-a.wake:
		case <-due:
		}
	}
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// post sends a chat webhook message; Slack, Teams and Mattermost read "text".
func (a *alert) post(ctx context.Context, text string) bool {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	body, _ := json.Marshal(map[string]string{"text": text})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.webhook, bytes.NewReader(body))
	if err != nil {
		slog.Error("alert webhook", "error", err)
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.client.Do(req)
	if err == nil {
		resp.Body.Close()
		if resp.StatusCode >= 300 {
			err = errors.New(resp.Status)
		}
	}
	if err != nil {
		slog.Error("alert not delivered", "error", err)
	}
	return err == nil
}

func asRefusal(err error) (string, bool) {
	e, ok := errors.AsType[*gate.ConnectError](err)
	if !ok {
		return "", false
	}
	return e.Message, true
}
