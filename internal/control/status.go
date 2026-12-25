package control

import (
	"cmp"
	"context"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"time"

	"bento/internal/catalog"
	"bento/internal/core"
	"bento/internal/reconciler"
	"bento/internal/reconciler/plan"
	"bento/internal/urls"
)

func (s *Service) List(ctx context.Context, actor core.Identity) ([]core.Summary, error) {
	if err := caller(actor); err != nil {
		return nil, err
	}
	envs, err := s.Store.Environments(ctx, false)
	if err != nil {
		return nil, err
	}
	out := make([]core.Summary, 0, len(envs))
	for _, e := range envs {
		if e.State == core.StateDestroyed {
			continue
		}
		sum, _, err := s.summary(ctx, e, actor)
		if err != nil {
			return nil, err
		}
		out = append(out, sum)
	}
	return out, nil
}

func (s *Service) summary(ctx context.Context, e core.Environment, actor core.Identity) (core.Summary, core.Revision, error) {
	rev, err := s.Store.Revision(ctx, e.ID, e.Revision)
	if err != nil {
		return core.Summary{}, rev, err
	}
	sum := core.Summary{
		ID: e.ID, Name: e.Name, State: e.State, Creator: e.Creator, Role: e.RoleOf(actor), Mine: e.Involves(actor), Host: e.Host, MoveTo: e.MoveTo, Reserved: e.Reserved, Revision: e.Revision,
		Branches: map[string]string{}, URLs: map[string]string{}, Problem: e.Problem, Behind: e.Behind, OldCatalog: s.oldCatalog(rev),
		CreatedAt: e.CreatedAt, ExpiresAt: e.ExpiresAt, LastUsed: e.LastUsed, Asleep: e.Asleep && e.Goal == core.GoalStopped,
	}
	for name, pin := range rev.Components {
		if pin.Override {
			sum.Branches[name] = cmp.Or(pin.Ref, pin.Commit.Short())
		}
	}
	for _, x := range plan.Exposes(rev) {
		sum.URLs[x.Name] = urls.Environment(s.Config(), x.Name, e.Name)
	}
	return sum, rev, nil
}

// oldCatalog lists the components that run with a description the central catalog
// no longer has. What a branch or a .bento folder describes moves with its commit.
func (s *Service) oldCatalog(rev core.Revision) []string {
	bare := func(d core.Descriptor) core.Descriptor { // without what the loader read at a commit
		d.Origin, d.NginxConf, d.SchemaVars = "", "", nil
		return catalog.WithDefaults(d)
	}
	var out []string
	central := s.Central().Components
	for _, name := range slices.Sorted(maps.Keys(rev.Descriptors)) {
		d := rev.Descriptors[name]
		if d.Origin != core.OriginCentral {
			continue
		}
		if now, has := central[name]; !has || !same(bare(now), bare(d)) {
			out = append(out, name)
		}
	}
	return out
}

func (s *Service) Describe(ctx context.Context, actor core.Identity, env string) (core.Status, error) {
	if err := caller(actor); err != nil {
		return core.Status{}, err
	}
	e, err := s.find(ctx, actor, env)
	if err != nil {
		return core.Status{}, err
	}
	return s.status(ctx, e, actor)
}

// status is everything about an environment that the caller may see. What only
// decorates it, such as the commits behind main, may be missing when its source
// does not answer.
func (s *Service) status(ctx context.Context, e core.Environment, actor core.Identity) (core.Status, error) {
	sum, rev, err := s.summary(ctx, e, actor)
	if err != nil {
		return core.Status{}, err
	}
	doing := s.Manager.Activity(e.ID)
	st := core.Status{
		Summary: sum, Step: doing.Step, Message: doing.Message, Dependencies: rev.Dependencies, Applied: e.Applied.Revision,
		WaitingFor: doing.WaitingFor, Policy: e.Layers.Policy, Baseline: e.Layers.Baseline, Members: []core.Member{},
	}
	for _, key := range slices.Sorted(maps.Keys(e.Layers.Members)) {
		st.Members = append(st.Members, e.Layers.Members[key])
	}
	switch p := e.Problem; {
	case p != nil:
		st.Step, st.Reason, st.Message, st.Output = cmp.Or(p.Step, doing.Step), p.Reason, p.Message, p.Output
	case e.Conflict != "":
		st.Reason, st.Message = core.ReasonTagConflict, e.Conflict
	}
	if st.Reason != "" {
		info := st.Reason.Info()
		st.Hint, st.NextActions = info.Hint, info.Actions
	}
	if e.QueuedAt != nil {
		if st.QueuePosition, err = s.position(ctx, e); err != nil {
			return core.Status{}, err
		}
	}
	runs, err := s.Store.JobRuns(ctx, e.ID, 0)
	if err != nil {
		return core.Status{}, err
	}
	st.Components = s.components(ctx, e, rev, doing, runs)
	if err := s.logLinks(ctx, &st, e, runs); err != nil {
		return core.Status{}, err
	}
	if e.Data != "" {
		if saved, err := s.Store.SavedData(ctx, e.Data); err == nil {
			st.Data = saved.Name
		} else if !core.IsReason(err, core.ReasonNotFound) {
			return core.Status{}, err
		}
	}
	if s.DataBytes != nil {
		if st.DataBytes, err = s.DataBytes(ctx, e.ID); err != nil {
			s.Log.Warn("read the data sizes", "env", e.Name, "error", err)
		}
	}
	if sum.Role != core.RoleReader && alive(e) {
		if st.Login, err = s.login(ctx, e, rev); err != nil {
			return core.Status{}, err
		}
	}
	return st, nil
}

// ---- components ---------------------------------------------------------------

func (s *Service) components(ctx context.Context, e core.Environment, rev core.Revision, doing reconciler.Activity, runs []core.JobRun) map[string]core.ComponentStatus {
	behind, err := s.Resolver.Behind(ctx, rev)
	if err != nil {
		s.Log.Warn("compare with the baseline", "env", e.Name, "error", err)
	}
	containers := map[string]core.ContainerState{}
	if e.Host != "" {
		if p, ok := s.Pool.Observed(e.Host, e.ID); ok {
			for _, c := range p.Containers {
				containers[c.Service] = c
			}
		}
	}
	last := map[string]core.JobRun{}
	for _, r := range runs { // newest first
		if _, ok := last[r.Component]; !ok {
			last[r.Component] = r
		}
	}
	cfg := s.Config()
	out := map[string]core.ComponentStatus{}
	for name, pin := range rev.Components {
		d, limit := rev.Descriptors[name], cfg.Limit(name)
		c := core.ComponentStatus{
			Kind: d.Kind, Commit: pin.Commit, Ref: pin.Ref, Source: pin.Source, Override: pin.Override, Pinned: pin.Pinned,
			Behind: behind[name], Origin: d.Origin, Reserve: limit.Reserve, Limit: limit.Memory,
		}
		// What is not there yet waits for its image or for its turn.
		c.State = "pending"
		if slices.Contains(doing.WaitingFor, d.Image+":"+string(pin.Commit)) {
			c.State = "waiting_image"
		}
		if d.Kind == core.KindJob {
			jobState(&c, last[name], e.Applied.JobDigests[name] != "")
			out[name] = c
			continue
		}
		box, found := containers[name]
		if found {
			c.Instance, c.Restarts, c.Memory = box.Instance, box.Restarts, box.MemoryBytes
		}
		switch {
		case e.Goal == core.GoalStopped && e.State == core.StateStopped:
			c.State, c.Memory = "stopped", 0
		case found && (box.Commit == "" || box.Commit == pin.Commit):
			c.State = containerState(box, d.Health != nil)
			if c.State == "exited" {
				c.ExitCode = &box.ExitCode
			}
		}
		out[name] = c
	}
	return out
}

func containerState(c core.ContainerState, probed bool) string {
	switch c.State {
	case "running":
		switch {
		case c.Health == "healthy", c.Health == "" && !probed:
			return "healthy"
		case c.Health == "unhealthy":
			return "unhealthy"
		}
		return "starting"
	case "restarting":
		return "restarting"
	case "exited", "dead", "removing":
		return "exited"
	case "paused":
		return "unhealthy"
	}
	return "starting"
}

func jobState(c *core.ComponentStatus, run core.JobRun, done bool) {
	switch {
	case run.ID == "" || run.Commit != c.Commit:
		// The image of this commit can be the one that ran for another commit.
		if done && c.State == "pending" && run.State != reconciler.JobRunning {
			c.State = "succeeded"
		}
		return
	case run.State == reconciler.JobRunning:
		c.State = "starting"
	case run.State == reconciler.JobSucceeded:
		c.State = "succeeded"
	default:
		c.State = "failed"
	}
	c.ExitCode, c.Instance = run.ExitCode, run.LogRef
}

// ---- queue --------------------------------------------------------------------

// queue lists the environments that wait for room, in order.
func queue(envs []core.Environment) []core.Environment {
	var out []core.Environment
	for _, e := range envs {
		if e.QueuedAt != nil && e.Goal == core.GoalRunning {
			out = append(out, e)
		}
	}
	slices.SortFunc(out, func(a, b core.Environment) int {
		return cmp.Or(a.QueuedAt.Compare(*b.QueuedAt), cmp.Compare(a.ID, b.ID))
	})
	return out
}

func (s *Service) position(ctx context.Context, e core.Environment) (int, error) {
	envs, err := s.Store.Environments(ctx, false)
	return slices.IndexFunc(queue(envs), func(o core.Environment) bool { return o.ID == e.ID }) + 1, err
}

// ---- logs ---------------------------------------------------------------------

// logLinks points to the log that explains the problem, and to the one before
// it: a container that crashes says why before it restarts.
func (s *Service) logLinks(ctx context.Context, st *core.Status, e core.Environment, runs []core.JobRun) error {
	if e.Problem == nil || e.Problem.Component == "" {
		return nil
	}
	name := e.Problem.Component
	if _, known := st.Components[name]; !known && name != core.GateService {
		return nil
	}
	instances, err := s.instances(ctx, e, name, runs)
	if err != nil {
		return err
	}
	st.Logs = logLink(e.Name, name, "")
	if len(instances) > 1 {
		st.PreviousLogs = logLink(e.Name, name, instances[1].ID)
	}
	return nil
}

func logLink(env, component, instance string) string {
	link := "/environments/" + env + "/logs?component=" + url.QueryEscape(component)
	if instance != "" {
		link += "&instance=" + url.QueryEscape(instance)
	}
	return link + "&tail=" + strconv.Itoa(200)
}

// ---- login --------------------------------------------------------------------

// login is how those who may change it get into the environment: the generated
// administrator, a token of the test identity, or both.
func (s *Service) login(ctx context.Context, e core.Environment, rev core.Revision) (*core.Login, error) {
	var out core.Login
	if len(plan.Jobs(rev, core.StageBootstrap)) > 0 && !plan.SharedLogin(s.Config(), s.Central()) {
		l, err := plan.Credentials{Secrets: s.Deps.Secrets}.Login(ctx, e)
		if err != nil {
			return nil, err
		}
		out = *l
	}
	if t := s.testToken(ctx, e, rev); t != nil {
		out.Token, out.ExpiresAt = t.Token, t.ExpiresAt
	}
	if out == (core.Login{}) {
		return nil, nil
	}
	return &out, nil
}

const (
	tokenWait = 5 * time.Second // describe must not hang on a shared service
	tokenKept = time.Minute     // when the service names no end
	maxTokens = 500
)

// testToken asks the shared service that offers one. Without an answer the
// status has no token.
func (s *Service) testToken(ctx context.Context, e core.Environment, rev core.Revision) *core.Login {
	if s.TestLogin == nil {
		return nil
	}
	shared := s.Central().Shared()
	for _, name := range slices.Sorted(maps.Keys(shared)) {
		d := shared[name]
		if _, used := rev.Dependencies[name]; d.Shared == nil || d.Shared.TestToken == "" || (!used && s.Config().Auth.Service != name) {
			continue
		}
		if d.Component == "" {
			d.Component = name
		}
		key, now := name+"/"+string(e.ID), time.Now()
		s.mu.Lock()
		t, ok := s.tokens[key]
		s.mu.Unlock()
		if ok && t.ExpiresAt.After(now.Add(tokenWait)) {
			return &t
		}
		ask, cancel := context.WithTimeout(ctx, tokenWait)
		got, err := s.TestLogin(ask, d, e.Name)
		cancel()
		if err != nil || got == nil {
			s.Log.Warn("get a test token", "env", e.Name, "service", name, "error", err)
			return nil
		}
		kept := *got
		if kept.ExpiresAt == nil || kept.ExpiresAt.After(now.Add(time.Hour)) {
			until := now.Add(tokenKept)
			kept.ExpiresAt = &until
		}
		s.mu.Lock()
		maps.DeleteFunc(s.tokens, func(_ string, t core.Login) bool { return !t.ExpiresAt.After(now) || len(s.tokens) > maxTokens })
		s.tokens[key] = kept
		s.mu.Unlock()
		return got
	}
	return nil
}
