package proxy

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync"

	"bento/internal/core"
)

// route is one public hostname of one environment.
type route struct {
	component string
	port      int
	auth      core.ExposeAuth
	public    []string
	revision  int
}

// site is an environment with its routes by expose name.
type site struct {
	env    core.Environment
	routes map[string]route
	parts  []string // the services, sorted
	// cold: it has containers again but was not ready since it had none.
	cold bool
}

// starting reports whether people should wait instead of seeing half an application.
func (s site) starting() bool {
	return s.env.Goal == core.GoalRunning && s.env.State != core.StateFailed && (s.cold || !s.forwards())
}

// forwards reports whether containers should be there to answer. They also are
// while an update runs or was refused, because the old ones keep running.
func (s site) forwards() bool {
	return s.env.Goal == core.GoalRunning && s.env.Applied.StartedRev > 0 && s.env.Host != ""
}

// table holds the environments by name. Events keep it current, and a request
// that would otherwise be refused reads its environment again first, so nobody
// sees "not found" or "starting" after Bento said "ready".
type table struct {
	store Store

	mu     sync.RWMutex
	byName map[string]site
	byID   map[core.EnvID]string
}

func newTable(s Store) *table {
	return &table{store: s, byName: map[string]site{}, byID: map[core.EnvID]string{}}
}

func (t *table) cached(name string) (site, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	s, ok := t.byName[name]
	return s, ok
}

func (t *table) fresh(ctx context.Context, name string) (site, error) {
	env, err := t.store.EnvironmentByName(ctx, name)
	if err != nil {
		if core.IsReason(err, core.ReasonNotFound) {
			t.forget(name)
		}
		return site{}, err
	}
	return t.put(ctx, env)
}

// changed follows an event.
func (t *table) changed(ctx context.Context, id core.EnvID) error {
	env, err := t.store.Environment(ctx, id)
	if core.IsReason(err, core.ReasonNotFound) || err == nil && env.State == core.StateDestroyed {
		t.mu.Lock()
		defer t.mu.Unlock()
		if name, ok := t.byID[id]; ok {
			delete(t.byID, id)
			if t.byName[name].env.ID == id { // the name may belong to a newer environment already
				delete(t.byName, name)
			}
		}
		return nil
	}
	if err != nil {
		return err
	}
	_, err = t.put(ctx, env)
	return err
}

func (t *table) put(ctx context.Context, env core.Environment) (site, error) {
	number := env.Applied.StartedRev
	if number == 0 {
		number = env.Revision // not started yet: only the status page needs it
	}
	t.mu.RLock()
	old, ok := t.byName[env.Name]
	t.mu.RUnlock()
	s := site{env: env}
	if ok && old.env.ID == env.ID && old.revision() == number { // revisions never change
		s.routes, s.parts = old.routes, old.parts
	} else {
		rev, err := t.store.Revision(ctx, env.ID, number)
		if err != nil {
			return site{}, err
		}
		s.routes, s.parts = routesOf(rev), partsOf(rev)
	}
	if s.forwards() && !env.State.Settled() {
		same := ok && old.env.ID == env.ID
		s.cold = env.Applied.Revision == 0 || same && (old.cold || !old.forwards())
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if now, ok := t.byName[env.Name]; ok {
		if now.env.ID == env.ID && now.env.Version > env.Version {
			return now, nil // somebody else read a newer version meanwhile
		}
		if now.env.ID != env.ID && now.env.Goal != core.GoalDestroyed && env.Goal == core.GoalDestroyed {
			return now, nil // the name went to a newer environment while this one is torn down
		}
	}
	t.byName[env.Name], t.byID[env.ID] = s, env.Name
	return s, nil
}

func (s site) revision() int {
	for _, r := range s.routes {
		return r.revision
	}
	return 0
}

func (t *table) forget(name string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if s, ok := t.byName[name]; ok {
		delete(t.byName, name)
		delete(t.byID, s.env.ID)
	}
}

func (t *table) all(ctx context.Context) error {
	envs, err := t.store.Environments(ctx, false)
	if err != nil {
		return err
	}
	live := map[string]bool{}
	for _, env := range envs {
		live[env.Name] = true
		if _, err := t.put(ctx, env); err != nil {
			return err
		}
	}
	t.mu.RLock()
	known := maps.Clone(t.byName)
	t.mu.RUnlock()
	for name := range known {
		if !live[name] {
			if _, err := t.fresh(ctx, name); err != nil && !core.IsReason(err, core.ReasonNotFound) {
				return err
			}
		}
	}
	return nil
}

func partsOf(rev core.Revision) []string {
	var out []string
	for name, d := range rev.Descriptors {
		if d.Kind != core.KindJob && (d.Scope != core.ScopeShared || rev.Dependencies[name] == core.ModeDedicated) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

func routesOf(rev core.Revision) map[string]route {
	out := map[string]route{}
	for name, d := range rev.Descriptors {
		if d.Expose == nil || d.Kind == core.KindJob || d.Scope == core.ScopeShared && rev.Dependencies[name] != core.ModeDedicated {
			continue
		}
		port := d.Expose.Port
		if port == 0 {
			port = 8080
		}
		out[d.Expose.Name] = route{component: name, port: port, auth: d.Expose.Auth, public: d.Expose.PublicPaths, revision: rev.Number}
	}
	return out
}

// isPublic reports whether a declared public path covers the request. It looks at
// the path as it was sent, because that is what the service receives: anything the
// service might read as another path than Bento does is simply not public.
// "/hook" covers that path only, "/hooks/*" everything below it.
func (r route) isPublic(escapedPath string) bool {
	for _, p := range r.public {
		prefix, wildcard := strings.CutSuffix(p, "*")
		if !wildcard {
			if escapedPath == p {
				return true
			}
			continue
		}
		if rest, ok := strings.CutPrefix(escapedPath, prefix); ok && strings.HasSuffix(prefix, "/") && plain(rest) {
			return true
		}
	}
	return false
}

func plain(path string) bool {
	for c := range strings.SplitSeq(path, "/") {
		if c == "." || c == ".." {
			return false
		}
	}
	return !strings.Contains("/"+path, "//") && !strings.ContainsFunc(path, func(c rune) bool {
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("-._~/@:+=,", c)
		return !ok
	})
}
