package runner

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"bento/internal/core"
)

const controlSilence = 2 * time.Minute

// alert tells the operators that the control process cannot be reached. The
// control process cannot do that itself.
type alert struct {
	notifier core.Notifier // nil: none
	host     core.HostID

	mu   sync.Mutex
	wake chan struct{}
	up   bool
	last error
}

func newAlert(notifier core.Notifier, host core.HostID) *alert {
	return &alert{notifier: notifier, host: host, wake: make(chan struct{}, 1)}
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
	if a.notifier == nil {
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
		var message core.Notification
		switch {
		case up && raised:
			message.Subject = fmt.Sprintf("host %s reaches the control process again", a.host)
			message.Body = fmt.Sprintf("It was cut off for %s.", now.Sub(down).Round(time.Second))
		case up:
			down = time.Time{}
		case !raised:
			next = later(next, down.Add(controlSilence))
			reason := "no connection"
			if last != nil {
				reason = last.Error()
			}
			message.Subject = fmt.Sprintf("host %s has not reached the control process for %s", a.host, now.Sub(down).Round(time.Second))
			message.Body = reason + ". Environments keep running, but their URLs do not answer and nothing changes."
		}
		var due <-chan time.Time
		if message.Subject != "" {
			if wait := next.Sub(now); wait > 0 {
				due = time.After(wait)
			} else if err := a.notifier.Notify(ctx, message); err != nil {
				slog.Error("alert not delivered", "error", err)
				next = now.Add(time.Minute)
				continue
			} else {
				raised, next = !raised, time.Time{}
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
