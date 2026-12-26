package local

import (
	"cmp"
	"context"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"bento/internal/core"
	"bento/internal/runner"
)

// fleet is every local environment of the process, as one set of operations.
type fleet struct {
	home     home
	settings settings
	port     int
	person   core.Identity
	docker   runner.Docker
	own      core.SecretSource
	log      *slog.Logger
	life     context.Context
	empty    func() // called when the last environment is gone

	changing sync.Mutex // held while the set of environments changes
	mu       sync.Mutex
	engines  map[string]*engine
}

// open starts everything that is on disk.
func (f *fleet) open(ctx context.Context) error {
	specs, damaged, err := f.home.specs()
	if err != nil {
		return err
	}
	for name, err := range damaged {
		f.log.Error("an environment does not start", "environment", name, "error", err)
	}
	for _, s := range specs {
		e, err := f.begin(s)
		if err == nil {
			err = e.resume(ctx)
		}
		if err != nil {
			// One damaged environment must not stop the others. Its next up reports it.
			f.log.Error("an environment does not start", "environment", s.Name, "error", err)
		}
	}
	var wg sync.WaitGroup
	for _, e := range f.all() {
		wg.Go(func() { e.reported(ctx) })
	}
	wg.Wait()
	return ctx.Err()
}

func (f *fleet) get(name string) *engine {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.engines[name]
}

func (f *fleet) all() []*engine {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.SortedFunc(maps.Values(f.engines), func(a, b *engine) int { return cmp.Compare(a.name, b.name) })
}

// begin runs with changing held, or before anybody else can call.
func (f *fleet) begin(s Spec) (*engine, error) {
	e := &engine{home: f.home, name: s.Name, person: f.person, docker: f.docker, log: f.log}
	if err := start(f.life, e, s, f.own, f.settings, f.port, f.retire); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.engines[s.Name] = e
	return e, nil
}

// put creates an environment or changes it to what s describes.
func (f *fleet) put(ctx context.Context, s Spec) (core.ChangeResult, error) {
	f.changing.Lock()
	defer f.changing.Unlock()
	e := f.get(s.Name)
	if e != nil {
		envs, err := e.store.Environments(ctx, true)
		if e.closing.Load() || err == nil && len(envs) > 0 && envs[0].Goal == core.GoalDestroyed {
			return core.ChangeResult{}, core.Errorf(core.ReasonConflict, "%s is being removed; repeat the command in a moment", s.Name)
		}
	}
	if err := f.home.save(s); err != nil {
		return core.ChangeResult{}, err
	}
	if e != nil && e.fits(s) {
		return e.change(ctx, s)
	}
	if e != nil {
		e.closing.Store(true)
		e.stop()
		<-e.ended
		f.drop(e) // the new one may not start
	}
	e, err := f.begin(s)
	if err != nil {
		return core.ChangeResult{}, err
	}
	return e.arrange(ctx, true)
}

const cleanupTime = 2 * time.Minute

// retire forgets an environment whose teardown is complete.
func (f *fleet) retire(e *engine) {
	e.closing.Store(true)
	e.retired.Do(func() { f.forget(e) })
}

// drop takes an engine that has ended out of the set. last says that it is empty now.
func (f *fleet) drop(e *engine) (last bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.engines, e.name)
	return len(f.engines) == 0
}

func (f *fleet) forget(e *engine) {
	f.changing.Lock()
	defer f.changing.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(f.life), cleanupTime)
	defer cancel()
	if err := e.remove(ctx); err != nil {
		f.log.Error("something of an environment is left", "environment", e.name, "error", err)
	}
	last := f.drop(e)
	close(e.gone)
	if last {
		f.empty()
	}
}

// find returns the operations of one environment.
func (f *fleet) find(name string) (*engine, core.Operations, error) {
	e := f.get(name)
	if e == nil && f.onDisk(name) {
		return nil, nil, core.Errorf(core.ReasonConflict, "the local environment %s did not start; bento local up tries it again, and bento local rm %s removes it. The reason is in %s", name, name, f.home.file(logFile))
	}
	if e == nil {
		return nil, nil, core.Errorf(core.ReasonNotFound, "there is no local environment %s; bento local ls shows the ones there are", name)
	}
	if err := e.failed.Load(); err != nil {
		return nil, nil, *err
	}
	if t := e.trouble.Load(); t != nil {
		return nil, nil, t
	}
	return e, e.system.Control, nil
}

func (f *fleet) onDisk(name string) bool {
	names, _ := f.home.names()
	return slices.Contains(names, name)
}

func (f *fleet) List(ctx context.Context, id core.Identity) ([]core.Summary, error) {
	out := []core.Summary{}
	for _, e := range f.all() {
		some, err := e.system.Control.List(ctx, id)
		if err != nil && e.closing.Load() {
			continue // it is being removed, or starts again
		}
		if err != nil {
			return nil, err
		}
		if t := e.trouble.Load(); t != nil {
			for i := range some {
				some[i].State = core.StateDegraded
				some[i].Problem = &core.Problem{Reason: t.Reason, Message: t.Message, Since: time.Now()}
			}
		}
		out = append(out, some...)
	}
	return out, nil
}

// Destroy returns when nothing is left, because a person or an agent on the same
// machine sees at once what would remain.
func (f *fleet) Destroy(ctx context.Context, id core.Identity, env string, req core.ConfirmRequest) (core.ChangeResult, error) {
	if f.get(env) == nil && f.onDisk(env) {
		if req.DryRun {
			return core.ChangeResult{Name: env, Changed: true, DryRun: true}, nil
		}
		if err := f.salvage(ctx, env); err != nil {
			return core.ChangeResult{}, err
		}
	}
	e, ops, err := f.find(env)
	if err != nil {
		return core.ChangeResult{}, err
	}
	res, err := ops.Destroy(ctx, id, env, req)
	if core.IsReason(err, core.ReasonNotFound) { // its first up failed before there was anything
		if res, err = (core.ChangeResult{Name: env, Changed: true, DryRun: req.DryRun}), nil; !req.DryRun {
			go f.retire(e)
		}
	}
	if err != nil || res.DryRun {
		return res, err
	}
	select {
	case <-e.gone:
		return res, nil
	case <-ctx.Done():
		return res, ctx.Err()
	case <-time.After(cleanupTime):
		err := core.Errorf(core.ReasonConflict, "%s is still being removed; bento local describe shows what holds it up", env)
		if st, derr := ops.Describe(ctx, id, env); derr == nil && st.Message != "" {
			err.Message += ": " + st.Message
		}
		return res, err
	}
}

// salvage starts an environment that did not start with the others, so that it can
// be removed. What a removal needs is in its store, not in its description.
func (f *fleet) salvage(ctx context.Context, name string) error {
	f.changing.Lock()
	defer f.changing.Unlock()
	s, err := f.home.spec(name)
	if f.get(name) != nil || core.IsReason(err, core.ReasonNotFound) {
		return nil // somebody else was faster
	}
	if err == nil {
		if _, err = f.begin(s); err == nil {
			return nil
		}
	}
	f.log.Warn("an environment is removed without its description", "environment", name, "error", err)
	bare := Spec{Name: name, Host: s.Host}
	if bare.Host == "" {
		if bare.Host, err = f.home.hostOf(ctx, name); err != nil {
			return err
		}
	}
	_, err = f.begin(bare)
	return err
}

func on[T any](f *fleet, env string, call func(core.Operations) (T, error)) (T, error) {
	_, ops, err := f.find(env)
	if err != nil {
		var none T
		return none, err
	}
	return call(ops)
}

func (f *fleet) Describe(ctx context.Context, id core.Identity, env string) (core.Status, error) {
	return on(f, env, func(o core.Operations) (core.Status, error) { return o.Describe(ctx, id, env) })
}

func (f *fleet) Wait(ctx context.Context, id core.Identity, env string, req core.WaitRequest) (core.WaitResult, error) {
	return on(f, env, func(o core.Operations) (core.WaitResult, error) { return o.Wait(ctx, id, env, req) })
}

func (f *fleet) Events(ctx context.Context, id core.Identity, env string, after int64) (<-chan core.Event, error) {
	return on(f, env, func(o core.Operations) (<-chan core.Event, error) { return o.Events(ctx, id, env, after) })
}

func (f *fleet) Timeline(ctx context.Context, id core.Identity, q core.AuditFilter) ([]core.Event, error) {
	return on(f, q.Env, func(o core.Operations) ([]core.Event, error) { return o.Timeline(ctx, id, q) })
}

func (f *fleet) Revisions(ctx context.Context, id core.Identity, env string) ([]core.Revision, error) {
	return on(f, env, func(o core.Operations) ([]core.Revision, error) { return o.Revisions(ctx, id, env) })
}

func (f *fleet) Logs(ctx context.Context, id core.Identity, env string, q core.LogsRequest) (core.LogPage, error) {
	return on(f, env, func(o core.Operations) (core.LogPage, error) { return o.Logs(ctx, id, env, q) })
}

func (f *fleet) LogInstances(ctx context.Context, id core.Identity, env, component string) ([]core.LogInstance, error) {
	return on(f, env, func(o core.Operations) ([]core.LogInstance, error) { return o.LogInstances(ctx, id, env, component) })
}

func (f *fleet) RunJob(ctx context.Context, id core.Identity, env string, req core.RunJobRequest) (core.JobRun, error) {
	return on(f, env, func(o core.Operations) (core.JobRun, error) { return o.RunJob(ctx, id, env, req) })
}

func (f *fleet) JobRun(ctx context.Context, id core.Identity, env, run string) (core.JobRun, error) {
	return on(f, env, func(o core.Operations) (core.JobRun, error) { return o.JobRun(ctx, id, env, run) })
}

func (f *fleet) JobRuns(ctx context.Context, id core.Identity, env string) ([]core.JobRun, error) {
	return on(f, env, func(o core.Operations) ([]core.JobRun, error) { return o.JobRuns(ctx, id, env) })
}

func (f *fleet) JobReport(ctx context.Context, id core.Identity, env, run string) (string, []byte, error) {
	_, ops, err := f.find(env)
	if err != nil {
		return "", nil, err
	}
	return ops.JobReport(ctx, id, env, run)
}

func (f *fleet) JobTests(ctx context.Context, id core.Identity, env, run string) (core.JobTests, error) {
	return on(f, env, func(o core.Operations) (core.JobTests, error) { return o.JobTests(ctx, id, env, run) })
}

func (f *fleet) ReportFile(ctx context.Context, id core.Identity, env, run, file string) ([]byte, error) {
	return on(f, env, func(o core.Operations) ([]byte, error) { return o.ReportFile(ctx, id, env, run, file) })
}

func (f *fleet) Retest(ctx context.Context, id core.Identity, env string) (core.Verdict, error) {
	return on(f, env, func(o core.Operations) (core.Verdict, error) { return o.Retest(ctx, id, env) })
}

func (f *fleet) Redeploy(ctx context.Context, id core.Identity, env string, req core.RedeployRequest) (core.ChangeResult, error) {
	if req.RefreshBaseline {
		return f.Refresh(ctx, id, env, req.DryRun)
	}
	return on(f, env, func(o core.Operations) (core.ChangeResult, error) { return o.Redeploy(ctx, id, env, req) })
}

func (f *fleet) Stop(ctx context.Context, id core.Identity, env string, dryRun bool) (core.ChangeResult, error) {
	return on(f, env, func(o core.Operations) (core.ChangeResult, error) { return o.Stop(ctx, id, env, dryRun) })
}

func (f *fleet) Start(ctx context.Context, id core.Identity, env string, dryRun bool) (core.ChangeResult, error) {
	return on(f, env, func(o core.Operations) (core.ChangeResult, error) { return o.Start(ctx, id, env, dryRun) })
}

func (f *fleet) ResetData(ctx context.Context, id core.Identity, env string, req core.ResetRequest) (core.ChangeResult, error) {
	if req.Data != "" {
		return refused[core.ChangeResult]()
	}
	return on(f, env, func(o core.Operations) (core.ChangeResult, error) { return o.ResetData(ctx, id, env, req) })
}

// ---- what one machine does not have ---------------------------------------------------

func notHere() error {
	return core.Errorf(core.ReasonInvalidRequest, "local mode does not have this; use the Bento server")
}

func refused[T any]() (T, error) {
	var none T
	return none, notHere()
}

func (f *fleet) Create(context.Context, core.Identity, core.CreateRequest) (core.ChangeResult, error) {
	return core.ChangeResult{}, core.Errorf(core.ReasonInvalidRequest, "a local environment is created from a checkout; run bento local up in it")
}
func (f *fleet) Update(context.Context, core.Identity, string, core.UpdateRequest) (core.ChangeResult, error) {
	return core.ChangeResult{}, core.Errorf(core.ReasonInvalidRequest, "a local environment is changed from a checkout; run bento local up in it")
}
func (f *fleet) Refresh(context.Context, core.Identity, string, bool) (core.ChangeResult, error) {
	return core.ChangeResult{}, core.Errorf(core.ReasonInvalidRequest, "a local environment gets the newest main with: bento local up --refresh")
}
func (f *fleet) Rollback(context.Context, core.Identity, string, int, core.ConfirmRequest) (core.ChangeResult, error) {
	return refused[core.ChangeResult]()
}
func (f *fleet) Extend(context.Context, core.Identity, string, core.Duration, bool) (core.ChangeResult, error) {
	return core.ChangeResult{}, core.Errorf(core.ReasonInvalidRequest, "a local environment does not expire")
}
func (f *fleet) JoinPullRequest(context.Context, core.Identity, string, core.PRKey, bool) (core.ChangeResult, error) {
	return refused[core.ChangeResult]()
}
func (f *fleet) LeavePullRequest(context.Context, core.Identity, string, core.PRKey, bool) (core.ChangeResult, error) {
	return refused[core.ChangeResult]()
}
func (f *fleet) SaveData(context.Context, core.Identity, string, core.SaveDataRequest) (core.ChangeResult, error) {
	return refused[core.ChangeResult]()
}

func (f *fleet) Move(context.Context, core.Identity, string, core.MoveRequest) (core.ChangeResult, error) {
	return refused[core.ChangeResult]()
}

func (f *fleet) SavedData(context.Context, core.Identity) ([]core.SavedDataView, error) {
	return refused[[]core.SavedDataView]()
}

func (f *fleet) DeleteSavedData(context.Context, core.Identity, string) error {
	return notHere()
}

func (f *fleet) CommentOnPreview(context.Context, core.Identity, string, core.PreviewComment) (core.PreviewCommentResult, error) {
	return refused[core.PreviewCommentResult]()
}

func (f *fleet) PullRequests(context.Context, core.Identity) (core.PullRequestsView, error) {
	return refused[core.PullRequestsView]()
}
func (f *fleet) Catalog(context.Context, core.Identity) (core.CatalogView, error) {
	return refused[core.CatalogView]()
}
func (f *fleet) Capacity(context.Context, core.Identity) (core.CapacityView, error) {
	return refused[core.CapacityView]()
}
func (f *fleet) DrainHost(context.Context, core.Identity, core.HostID, bool) error {
	return notHere()
}
func (f *fleet) RemoveHost(context.Context, core.Identity, core.HostID) error {
	return notHere()
}
func (f *fleet) SetSecret(context.Context, core.Identity, string, core.SecretRequest) error {
	return notHere()
}
func (f *fleet) Secrets(context.Context, core.Identity) ([]core.SecretInfo, error) {
	return refused[[]core.SecretInfo]()
}
func (f *fleet) DeleteSecret(context.Context, core.Identity, string) error {
	return notHere()
}
func (f *fleet) Tokens(context.Context, core.Identity) ([]core.Token, error) {
	return refused[[]core.Token]()
}
func (f *fleet) CreateToken(context.Context, core.Identity, core.TokenRequest) (core.TokenResponse, error) {
	return refused[core.TokenResponse]()
}
func (f *fleet) DeleteToken(context.Context, core.Identity, string) error {
	return notHere()
}
func (f *fleet) AllowEgress(context.Context, core.Identity, core.EgressRequest) error {
	return notHere()
}
func (f *fleet) RefusedEgress(context.Context, core.Identity) ([]core.RefusedCall, error) {
	return refused[[]core.RefusedCall]()
}
func (f *fleet) ConfirmSweep(context.Context, core.Identity) (core.SweepReport, error) {
	return refused[core.SweepReport]()
}
func (f *fleet) VerifyBaseline(context.Context, core.Identity) error { return notHere() }

func (f *fleet) System(context.Context, core.Identity) (core.SystemView, error) {
	return refused[core.SystemView]()
}
func (f *fleet) UpdateHost(context.Context, core.Identity, core.HostID) error {
	return notHere()
}
func (f *fleet) Snapshot(context.Context, core.Identity) error { return notHere() }
func (f *fleet) Users(context.Context, core.Identity) (core.UsersView, error) {
	return refused[core.UsersView]()
}
func (f *fleet) InviteUser(context.Context, core.Identity, core.InviteRequest) (core.Invitation, error) {
	return refused[core.Invitation]()
}
func (f *fleet) UserLink(context.Context, core.Identity, string) (core.Invitation, error) {
	return refused[core.Invitation]()
}
func (f *fleet) ChangeUser(context.Context, core.Identity, string, core.UserPatch) (core.UserInfo, error) {
	return refused[core.UserInfo]()
}
func (f *fleet) RemoveUser(context.Context, core.Identity, string) error {
	return notHere()
}
func (f *fleet) SignOutUser(context.Context, core.Identity, string) error {
	return notHere()
}
func (f *fleet) SetAccess(context.Context, core.Identity, core.AccessRequest) error {
	return notHere()
}

var _ core.Operations = (*fleet)(nil)
