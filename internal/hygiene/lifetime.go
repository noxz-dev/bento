package hygiene

import (
	"context"
	"errors"
	"fmt"
	"time"

	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/reconciler/plan"
)

const (
	warnPeople = 24 * time.Hour
	warnAgents = time.Hour
	// useDelay is how late the proxy may store the last request.
	useDelay = time.Minute
)

var actor = core.SystemIdentity.String()

// fate is how an environment ends if nothing changes. The zero value is an
// environment that nothing ends.
type fate struct {
	at     time.Time
	why    string // completes "will be destroyed at ..., because"
	advice string
	// warn is when the owners hear about it; zero for never.
	warn time.Time
}

func (f fate) over(now time.Time) bool { return !f.at.IsZero() && !now.Before(f.at) }

func (f fate) before(o fate) bool { return !f.at.IsZero() && (o.at.IsZero() || f.at.Before(o.at)) }

// warned reports whether the owners were told about this end. An extension
// moves warn past an earlier warning, so they are told again.
func (f fate) warned(e core.Environment) bool {
	return f.warn.IsZero() || (e.WarnedAt != nil && !e.WarnedAt.Before(f.warn))
}

func openMembers(e core.Environment) bool {
	for _, m := range e.Layers.Members {
		if m.State != core.PRCompleted && m.State != core.PRAbandoned {
			return true
		}
	}
	return false
}

// orphaned says whether the grace period of the pull requests has to be
// started or taken back. A lifetime set through the API needs no grace period.
func orphaned(e core.Environment) (start, end bool) {
	open := openMembers(e)
	start = !open && e.OrphanedAt == nil && (e.ExpiresAt == nil || len(e.Layers.Members) > 0)
	return start, open && e.OrphanedAt != nil
}

func noticePeriod(e core.Environment) time.Duration {
	if e.CarriedBy().Kind == core.IdentityAgent {
		return warnAgents
	}
	return warnPeople
}

// fateOf finds what ends an environment first: the last reason for it to exist
// is over, or it was forgotten in the stopped state.
func fateOf(e core.Environment, cfg config.Lifetime, now time.Time) fate {
	notice := noticePeriod(e)
	var over fate
	if !openMembers(e) {
		if e.ExpiresAt != nil {
			at := *e.ExpiresAt
			over = fate{at: at, warn: at.Add(-notice), why: "its lifetime ends", advice: "Run bento extend " + e.Name + " 24h to keep it."}
		}
		if e.OrphanedAt != nil {
			grace := fate{at: e.OrphanedAt.Add(cfg.Grace.D()), why: "its last pull request is closed", advice: "Run bento extend " + e.Name + " 24h to keep it."}
			if over.at.IsZero() || grace.at.After(over.at) { // it lives until both reasons are over
				over = grace
			}
		}
	}
	if e.Goal != core.GoalStopped || e.State != core.StateStopped || e.StoppedAt == nil {
		return over
	}
	at := e.StoppedAt.Add(cfg.StoppedDestroy.D())
	forgotten := fate{at: at, warn: at.Add(-notice), why: "it has been stopped since " + e.StoppedAt.Format(time.DateOnly), advice: "Start it to keep it."}
	// Nobody asked for this end, so it never comes without the full notice.
	told := now
	if forgotten.warned(e) {
		told = *e.WarnedAt
	}
	if earliest := told.Add(notice); earliest.After(at) {
		forgotten.at = earliest
	}
	if forgotten.before(over) {
		return forgotten
	}
	return over
}

// Lifetimes looks at every environment once: it starts and ends grace periods,
// warns owners, destroys what is over and stops what is idle.
func (h *Hygiene) Lifetimes(ctx context.Context) error {
	envs, err := h.Store.Environments(ctx, false)
	if err != nil {
		return err
	}
	var errs []error
	alive := map[core.EnvID]bool{}
	for _, e := range envs {
		if e.Name == core.MainEnvName || e.Goal == core.GoalDestroyed {
			continue
		}
		alive[e.ID] = true
		if err := h.lifetime(ctx, e.ID); err != nil && !core.IsReason(err, core.ReasonNotFound) {
			errs = append(errs, fmt.Errorf("%s: %w", e.Name, err))
		}
	}
	errs = append(errs, h.deliver(ctx, alive))
	return errors.Join(errs...)
}

func (h *Hygiene) lifetime(ctx context.Context, id core.EnvID) error {
	now, cfg := time.Now(), h.Config().Lifetime
	// Read again: the list may be older than what somebody just did.
	e, err := h.Store.Environment(ctx, id)
	if err != nil {
		return err
	}
	if start, end := orphaned(e); start || end {
		e, err = h.Store.UpdateEnvironment(ctx, id, func(e *core.Environment) (*core.Revision, []core.Event, error) {
			switch start, end := orphaned(*e); {
			case start:
				e.OrphanedAt = &now
			case end:
				e.OrphanedAt = nil
			default:
				return nil, nil, core.ErrNoChange
			}
			return nil, nil, nil
		})
		if err != nil {
			return err
		}
	}
	if e.Goal == core.GoalDestroyed {
		return nil
	}
	f := fateOf(e, cfg, now)
	switch {
	case f.over(now):
		h.Log.Info("destroying an environment", "env", e.Name, "because", f.why)
		return h.Control.End(ctx, e.ID, core.GoalDestroyed, func(e core.Environment) bool {
			now := time.Now()
			return fateOf(e, cfg, now).over(now)
		})
	case !f.at.IsZero() && !now.Before(f.warn) && !f.warned(e):
		if err := h.warn(ctx, e, f, now); err != nil {
			return err
		}
	}
	if !h.idle(e, now) {
		return nil
	}
	h.Log.Info("stopping an idle environment", "env", e.Name, "last_used", e.LastUsed)
	return h.Control.End(ctx, e.ID, core.GoalStopped, func(e core.Environment) bool { return h.idle(e, time.Now()) })
}

// idle: no use for longer than the policy allows, and nothing in progress.
func (h *Hygiene) idle(e core.Environment, now time.Time) bool {
	limit := e.Layers.Policy.IdleStopAfter.D()
	if limit <= 0 || now.Sub(e.LastUsed) < limit+useDelay {
		return false
	}
	if e.Goal != core.GoalRunning || !e.State.Settled() || e.QueuedAt != nil || len(e.Redeploy) > 0 || plan.ResetPending(e) || h.Reconciler.JobRunning(e.ID) {
		return false
	}
	a := h.Reconciler.Activity(e.ID)
	return a.Step == "" && len(a.WaitingFor) == 0
}

// warn records the warning first, so that a crash cannot make it repeat every
// minute. The timeline shows it even if the delivery fails.
func (h *Hygiene) warn(ctx context.Context, e core.Environment, f fate, now time.Time) error {
	text := fmt.Sprintf("%s will be destroyed at %s, because %s.", e.Name, f.at.Format("2006-01-02 15:04 MST"), f.why)
	_, err := h.Store.UpdateEnvironment(ctx, e.ID, func(e *core.Environment) (*core.Revision, []core.Event, error) {
		if e.Goal == core.GoalDestroyed || f.warned(*e) {
			return nil, nil, core.ErrNoChange
		}
		e.WarnedAt = &now
		return nil, []core.Event{{Type: "action", Actor: actor, Message: text}}, nil
	})
	if err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.unsent[e.ID] = core.Notification{
		Audience: e.Name, To: Recipients(e), Subject: "Environment " + e.Name + " will be destroyed",
		Body: text + " All of its data is deleted then. " + f.advice,
	}
	return nil
}

// deliver sends the warnings and keeps those that fail for the next pass.
func (h *Hygiene) deliver(ctx context.Context, alive map[core.EnvID]bool) error {
	h.mu.Lock()
	waiting := h.unsent
	h.unsent = map[core.EnvID]core.Notification{}
	h.mu.Unlock()
	var errs []error
	for id, n := range waiting {
		if !alive[id] {
			continue
		}
		if err := h.Notifier.Notify(ctx, n); err != nil {
			errs = append(errs, fmt.Errorf("warn the owners of %s: %w", n.Audience, err))
			h.mu.Lock()
			h.unsent[id] = n
			h.mu.Unlock()
		}
	}
	return errors.Join(errs...)
}
