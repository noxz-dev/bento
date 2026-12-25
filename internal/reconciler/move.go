package reconciler

import (
	"context"
	"errors"
	"io"
	"maps"
	"slices"
	"time"

	"bento/internal/core"
	"bento/internal/reconciler/plan"
)

const (
	// prefetchLimit bounds how long images are fetched before a move is given up.
	prefetchLimit = 20 * time.Minute
	// stuckFor is how long nothing tries again to carry data that did not get
	// through. Every attempt stops the environment.
	stuckFor = time.Hour
)

// holdsData: the environment keeps data on its host that has to go where it goes.
func holdsData(e core.Environment) bool {
	return e.Host != "" && plan.Pinned(e) && !plan.ResetPending(e)
}

// canCarry reports whether the data can be read from its host now.
func (m *Manager) canCarry(e core.Environment) bool {
	_, connected := m.Pool.Runner(e.Host)
	m.mu.Lock()
	defer m.mu.Unlock()
	h := m.hosts[e.Host]
	failed, stuck := m.stuck[e.ID]
	return connected && h != nil && !h.lost() && !(stuck && time.Since(failed) < stuckFor)
}

// untilChanged ends with the intent that the run works for.
func (r *run) untilChanged(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		select {
		case <-r.changed:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

func (r *run) superseded(err error) error {
	select {
	case <-r.changed:
		if err != nil {
			return errSuperseded
		}
	default:
	}
	return err
}

// prefetch gets the images onto the next host while the environment still
// serves from this one, so that the pause is short.
func (r *run) prefetch(ctx context.Context, to core.HostID) error {
	runner, err := r.m.runner(to)
	if err != nil {
		return err
	}
	there := r.e
	there.Host = to // the gate of an environment is not the same on every host
	out, err := r.m.render(ctx, there, r.rev, r.plan.Digests)
	if err != nil {
		return err
	}
	r.w.setActivity(Activity{Step: core.StepPlace, Message: "Fetching the images on host " + string(to)})
	wait, cancel := r.untilChanged(ctx)
	defer cancel()
	wait, stop := context.WithTimeout(wait, prefetchLimit)
	defer stop()
	if err := runner.Prepare(wait, out.Project); err != nil && !core.Unsupported(err) {
		return r.superseded(err)
	}
	return nil
}

// carry stops the environment and copies its volumes to the next host. The
// present host keeps everything until the new placement is stored.
func (r *run) carry(ctx context.Context, to core.HostID) error {
	source, err := r.m.runner(r.e.Host)
	if err != nil {
		return err
	}
	target, err := r.m.runner(to)
	if err != nil {
		return err
	}
	if err := r.quiesce(ctx, "the environment moves to another host"); err != nil {
		return err
	}
	copying, cancel := r.untilChanged(ctx)
	defer cancel()
	for _, name := range slices.Sorted(maps.Keys(r.e.Applied.Provisioned)) {
		if plan.ModeOf(r.e.Applied.Provisioned[name]) != core.ModeDedicated {
			continue
		}
		r.w.setActivity(Activity{Step: core.StepPlace, Message: "Copying the data of " + name + " to host " + string(to)})
		project, volume := r.m.project(r.e), core.DataVolume(name)
		err := pipe(
			func(w io.Writer) error { return source.ReadVolume(copying, project, volume, r.m.limit(w)) },
			func(in io.Reader) error { return target.WriteVolume(copying, project, volume, in) },
		)
		if core.IsReason(err, core.ReasonNotFound) {
			// The data is lost already. The mark makes the next step notice that, and
			// the jobs run again.
			err = r.record(ctx, func(e *core.Environment) []core.Event {
				one := plan.Stale(map[string]string{name: e.Applied.Provisioned[name]})
				e.Applied.Provisioned = maps.Clone(e.Applied.Provisioned)
				maps.Copy(e.Applied.Provisioned, one)
				return nil
			})
		}
		if err != nil {
			return r.superseded(tooOld(err, r.e.Host))
		}
	}
	return nil
}

// stay ends a move that did not work. The environment starts again where it was.
func (r *run) stay(ctx context.Context, to core.HostID, cause error) error {
	if errors.Is(cause, errSuperseded) {
		return cause
	}
	r.m.log(r.e).Warn("the environment could not move", "from", r.e.Host, "to", to, "error", cause)
	r.m.mu.Lock()
	r.m.stuck[r.e.ID] = time.Now()
	r.m.mu.Unlock()
	if runner, err := r.m.runner(to); err == nil {
		if err := runner.Remove(ctx, r.m.project(r.e)); err != nil && ctx.Err() == nil {
			r.m.log(r.e).Warn("remove what a move left", "host", to, "error", err) // removeStrays tries again
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	err := r.record(ctx, func(e *core.Environment) []core.Event {
		e.MoveTo = ""
		return []core.Event{{Type: "move", Actor: actor, State: e.State, Step: core.StepPlace,
			Message: "Stays on host " + string(e.Host) + ", because the move to " + string(to) + " failed: " + plan.Message(cause)}}
	})
	if err != nil {
		return err
	}
	return errSuperseded
}
