package control

import (
	"context"
	"slices"
	"strings"
	"time"

	"bento/internal/core"
)

const defaultWait = time.Minute

// Wait returns when the environment has come to rest at the wanted commits,
// good or bad, or with Done=false when the time is over.
func (s *Service) Wait(ctx context.Context, actor core.Identity, env string, req core.WaitRequest) (core.WaitResult, error) {
	if err := caller(actor); err != nil {
		return core.WaitResult{}, err
	}
	for repo, c := range req.Commits {
		if len(c) < 7 {
			return core.WaitResult{}, invalid("the commit of %s needs at least 7 characters", repo)
		}
	}
	e, err := s.find(ctx, actor, env)
	if err != nil {
		return core.WaitResult{}, err
	}
	limit := req.Timeout.D()
	if limit <= 0 {
		limit = defaultWait
	}
	watch, stop := context.WithTimeout(ctx, limit)
	defer stop()
	// Subscribed before the first look, so that nothing falls in between.
	events := s.Store.Subscribe(watch)
	for {
		if e, err = s.Store.Environment(ctx, e.ID); err != nil {
			return core.WaitResult{}, err
		}
		done := settled(e)
		if done && len(req.Commits) > 0 && alive(e) {
			if done, err = s.has(ctx, e, req.Commits); err != nil {
				return core.WaitResult{}, err
			}
		}
		if done || watch.Err() != nil {
			if ctx.Err() != nil {
				return core.WaitResult{}, ctx.Err()
			}
			st, err := s.status(ctx, e, actor)
			return core.WaitResult{Done: done, Status: st}, err
		}
		for ours := false; !ours; {
			ev, ok := <-events
			ours = !ok || ev.Env == e.ID || len(events) > 0 // with a backlog, some may have been lost
		}
	}
}

// settled: the environment is where its goal wants it, or cannot get there.
func settled(e core.Environment) bool {
	switch e.Goal {
	case core.GoalDestroyed:
		return e.State == core.StateDestroyed
	case core.GoalStopped:
		return e.State == core.StateStopped
	}
	if e.MoveTo != "" && e.State != core.StateFailed {
		return false
	}
	return e.State == core.StateReady || e.State == core.StateDegraded || e.State == core.StateFailed
}

// has reports whether the newest revision contains every wanted commit: each
// repository runs some component at it, or at a later one.
func (s *Service) has(ctx context.Context, e core.Environment, wanted map[core.RepoName]core.Commit) (bool, error) {
	rev, err := s.Store.Revision(ctx, e.ID, e.Revision)
	if err != nil {
		return false, err
	}
	for repo, want := range wanted {
		want = core.Commit(strings.ToLower(string(want)))
		var pins []core.Commit
		found := false
		for name, pin := range rev.Components {
			if rev.Descriptors[name].Repository == repo {
				found = found || strings.HasPrefix(string(pin.Commit), string(want))
				pins = append(pins, pin.Commit)
			}
		}
		slices.Sort(pins)
		for _, pin := range slices.Compact(pins) {
			if found || !commitRE.MatchString(string(want)) {
				break
			}
			later, err := s.Resolver.Contains(ctx, repo, want, pin)
			if err != nil {
				s.Log.Warn("compare commits", "env", e.Name, "repository", repo, "error", err)
				continue
			}
			found = later
		}
		if !found {
			return false, nil
		}
	}
	return true, nil
}

// ---- events -------------------------------------------------------------------

const eventPage = 500

// Events replays what came after a sequence number and then follows. Every
// event is read from the store, so a slow reader misses none.
func (s *Service) Events(ctx context.Context, actor core.Identity, env string, after int64) (<-chan core.Event, error) {
	if err := caller(actor); err != nil {
		return nil, err
	}
	var id core.EnvID
	if env != "" {
		e, err := s.findAny(ctx, actor, env)
		if err != nil {
			return nil, err
		}
		id = e.ID
	}
	news := s.Store.Subscribe(ctx)
	out := make(chan core.Event)
	go func() {
		defer close(out)
		for {
			page, err := s.Store.Events(ctx, id, after, eventPage)
			if err != nil {
				if ctx.Err() == nil {
					s.Log.Error("read events", "env", env, "error", err)
				}
				return
			}
			for _, ev := range page {
				select {
				case out <- ev:
					after = ev.Seq
				case <-ctx.Done():
					return
				}
			}
			if len(page) == eventPage {
				continue
			}
			for more := false; !more; {
				ev, ok := <-news
				if !ok {
					return
				}
				more = ev.Seq > after && (id == "" || ev.Env == id || len(news) > 0)
			}
		}
	}()
	return out, nil
}

func (s *Service) Timeline(ctx context.Context, actor core.Identity, f core.AuditFilter) ([]core.Event, error) {
	if err := caller(actor); err != nil {
		return nil, err
	}
	filter := core.EventFilter{Actor: f.Actor, Type: f.Type, Before: f.Before, Limit: f.Limit}
	if filter.Limit <= 0 || filter.Limit > eventPage {
		filter.Limit = 100
	}
	if f.Env != "" {
		e, err := s.findAny(ctx, actor, f.Env)
		if err != nil {
			return nil, err
		}
		filter.Env = e.ID
	}
	return s.Store.RecentEvents(ctx, filter)
}

func (s *Service) Revisions(ctx context.Context, actor core.Identity, env string) ([]core.Revision, error) {
	if err := caller(actor); err != nil {
		return nil, err
	}
	e, err := s.findAny(ctx, actor, env)
	if err != nil {
		return nil, err
	}
	return s.Store.Revisions(ctx, e.ID, 0)
}
