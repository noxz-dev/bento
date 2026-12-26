// Package apitest is a core.Operations for tests that remembers its calls.
package apitest

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"bento/internal/core"
)

type Call struct {
	Method string
	Actor  core.Identity
	Args   []any
}

// Ops answers each method with Answer[method]: a value of the method's result
// type, an error, or a func(Call) (result, error). Without an answer it returns
// the zero value. Events come from Answer["Events"] as []core.Event; the channel
// stays open until the context ends.
type Ops struct {
	mu     sync.Mutex
	calls  []Call
	Answer map[string]any
}

var _ core.Operations = (*Ops)(nil)

func New() *Ops { return &Ops{Answer: map[string]any{}} }

func (o *Ops) Set(method string, answer any) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.Answer[method] = answer
}

func (o *Ops) Calls(method string) []Call {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(o.calls), func(c Call) bool { return method != "" && c.Method != method })
}

func call[T any](o *Ops, method string, actor core.Identity, args ...any) (T, error) {
	c := Call{method, actor, args}
	o.mu.Lock()
	o.calls = append(o.calls, c)
	answer := o.Answer[method]
	o.mu.Unlock()
	var zero T
	switch a := answer.(type) {
	case nil:
		return zero, nil
	case error:
		return zero, a
	case func(Call) (T, error):
		return a(c)
	case T:
		return a, nil
	}
	panic(fmt.Sprintf("apitest: answer of %s has type %T, want %T", method, answer, zero))
}

func only(_ struct{}, err error) error { return err }

type (
	ident  = core.Identity
	change = core.ChangeResult
	ctx    = context.Context
)

// Report is the answer type of JobReport.
type Report struct {
	Name    string
	Content []byte
}

func (o *Ops) Create(_ ctx, a ident, r core.CreateRequest) (change, error) {
	return call[change](o, "Create", a, r)
}
func (o *Ops) Update(_ ctx, a ident, env string, r core.UpdateRequest) (change, error) {
	return call[change](o, "Update", a, env, r)
}
func (o *Ops) List(_ ctx, a ident) ([]core.Summary, error) {
	return call[[]core.Summary](o, "List", a)
}
func (o *Ops) Describe(_ ctx, a ident, env string) (core.Status, error) {
	return call[core.Status](o, "Describe", a, env)
}
func (o *Ops) Wait(_ ctx, a ident, env string, r core.WaitRequest) (core.WaitResult, error) {
	return call[core.WaitResult](o, "Wait", a, env, r)
}
func (o *Ops) Events(c ctx, a ident, env string, after int64) (<-chan core.Event, error) {
	events, err := call[[]core.Event](o, "Events", a, env, after)
	if err != nil {
		return nil, err
	}
	out := make(chan core.Event)
	go func() {
		defer close(out)
		for _, ev := range events {
			if ev.Seq <= after {
				continue
			}
			select {
			case out <- ev:
			case <-c.Done():
				return
			}
		}
		<-c.Done()
	}()
	return out, nil
}
func (o *Ops) Timeline(_ ctx, a ident, f core.AuditFilter) ([]core.Event, error) {
	return call[[]core.Event](o, "Timeline", a, f)
}
func (o *Ops) Revisions(_ ctx, a ident, env string) ([]core.Revision, error) {
	return call[[]core.Revision](o, "Revisions", a, env)
}
func (o *Ops) Logs(_ ctx, a ident, env string, q core.LogsRequest) (core.LogPage, error) {
	return call[core.LogPage](o, "Logs", a, env, q)
}
func (o *Ops) LogInstances(_ ctx, a ident, env, component string) ([]core.LogInstance, error) {
	return call[[]core.LogInstance](o, "LogInstances", a, env, component)
}
func (o *Ops) RunJob(_ ctx, a ident, env string, r core.RunJobRequest) (core.JobRun, error) {
	return call[core.JobRun](o, "RunJob", a, env, r)
}
func (o *Ops) JobRun(_ ctx, a ident, env, id string) (core.JobRun, error) {
	return call[core.JobRun](o, "JobRun", a, env, id)
}
func (o *Ops) JobRuns(_ ctx, a ident, env string) ([]core.JobRun, error) {
	return call[[]core.JobRun](o, "JobRuns", a, env)
}
func (o *Ops) JobReport(_ ctx, a ident, env, id string) (string, []byte, error) {
	r, err := call[Report](o, "JobReport", a, env, id)
	return r.Name, r.Content, err
}
func (o *Ops) JobTests(_ ctx, a ident, env, id string) (core.JobTests, error) {
	return call[core.JobTests](o, "JobTests", a, env, id)
}
func (o *Ops) ReportFile(_ ctx, a ident, env, id, file string) ([]byte, error) {
	return call[[]byte](o, "ReportFile", a, env, id, file)
}
func (o *Ops) Retest(_ ctx, a ident, env string) (core.Verdict, error) {
	return call[core.Verdict](o, "Retest", a, env)
}
func (o *Ops) Redeploy(_ ctx, a ident, env string, r core.RedeployRequest) (change, error) {
	return call[change](o, "Redeploy", a, env, r)
}
func (o *Ops) Refresh(_ ctx, a ident, env string, dry bool) (change, error) {
	return call[change](o, "Refresh", a, env, dry)
}
func (o *Ops) Rollback(_ ctx, a ident, env string, rev int, r core.ConfirmRequest) (change, error) {
	return call[change](o, "Rollback", a, env, rev, r)
}
func (o *Ops) Stop(_ ctx, a ident, env string, dry bool) (change, error) {
	return call[change](o, "Stop", a, env, dry)
}
func (o *Ops) Start(_ ctx, a ident, env string, dry bool) (change, error) {
	return call[change](o, "Start", a, env, dry)
}
func (o *Ops) ResetData(_ ctx, a ident, env string, r core.ResetRequest) (change, error) {
	return call[change](o, "ResetData", a, env, r)
}
func (o *Ops) SaveData(_ ctx, a ident, env string, r core.SaveDataRequest) (change, error) {
	return call[change](o, "SaveData", a, env, r)
}
func (o *Ops) Move(_ ctx, a ident, env string, r core.MoveRequest) (change, error) {
	return call[change](o, "Move", a, env, r)
}
func (o *Ops) SavedData(_ ctx, a ident) ([]core.SavedDataView, error) {
	return call[[]core.SavedDataView](o, "SavedData", a)
}
func (o *Ops) DeleteSavedData(_ ctx, a ident, name string) error {
	return only(call[struct{}](o, "DeleteSavedData", a, name))
}
func (o *Ops) Extend(_ ctx, a ident, env string, by core.Duration, dry bool) (change, error) {
	return call[change](o, "Extend", a, env, by, dry)
}
func (o *Ops) Destroy(_ ctx, a ident, env string, r core.ConfirmRequest) (change, error) {
	return call[change](o, "Destroy", a, env, r)
}
func (o *Ops) JoinPullRequest(_ ctx, a ident, env string, key core.PRKey, dry bool) (change, error) {
	return call[change](o, "JoinPullRequest", a, env, key, dry)
}
func (o *Ops) LeavePullRequest(_ ctx, a ident, env string, key core.PRKey, dry bool) (change, error) {
	return call[change](o, "LeavePullRequest", a, env, key, dry)
}
func (o *Ops) PullRequests(_ ctx, a ident) (core.PullRequestsView, error) {
	return call[core.PullRequestsView](o, "PullRequests", a)
}
func (o *Ops) CommentOnPreview(_ ctx, a ident, env string, c core.PreviewComment) (core.PreviewCommentResult, error) {
	return call[core.PreviewCommentResult](o, "CommentOnPreview", a, env, c)
}
func (o *Ops) Catalog(_ ctx, a ident) (core.CatalogView, error) {
	return call[core.CatalogView](o, "Catalog", a)
}
func (o *Ops) Capacity(_ ctx, a ident) (core.CapacityView, error) {
	return call[core.CapacityView](o, "Capacity", a)
}
func (o *Ops) DrainHost(_ ctx, a ident, h core.HostID, drain bool) error {
	return only(call[struct{}](o, "DrainHost", a, h, drain))
}
func (o *Ops) RemoveHost(_ ctx, a ident, h core.HostID) error {
	return only(call[struct{}](o, "RemoveHost", a, h))
}
func (o *Ops) SetSecret(_ ctx, a ident, name string, r core.SecretRequest) error {
	return only(call[struct{}](o, "SetSecret", a, name, r))
}
func (o *Ops) Secrets(_ ctx, a ident) ([]core.SecretInfo, error) {
	return call[[]core.SecretInfo](o, "Secrets", a)
}
func (o *Ops) DeleteSecret(_ ctx, a ident, name string) error {
	return only(call[struct{}](o, "DeleteSecret", a, name))
}
func (o *Ops) Tokens(_ ctx, a ident) ([]core.Token, error) {
	return call[[]core.Token](o, "Tokens", a)
}
func (o *Ops) CreateToken(_ ctx, a ident, r core.TokenRequest) (core.TokenResponse, error) {
	return call[core.TokenResponse](o, "CreateToken", a, r)
}
func (o *Ops) DeleteToken(_ ctx, a ident, id string) error {
	return only(call[struct{}](o, "DeleteToken", a, id))
}
func (o *Ops) AllowEgress(_ ctx, a ident, r core.EgressRequest) error {
	return only(call[struct{}](o, "AllowEgress", a, r))
}
func (o *Ops) RefusedEgress(_ ctx, a ident) ([]core.RefusedCall, error) {
	return call[[]core.RefusedCall](o, "RefusedEgress", a)
}
func (o *Ops) ConfirmSweep(_ ctx, a ident) (core.SweepReport, error) {
	return call[core.SweepReport](o, "ConfirmSweep", a)
}
func (o *Ops) System(_ ctx, a ident) (core.SystemView, error) {
	return call[core.SystemView](o, "System", a)
}
func (o *Ops) UpdateHost(_ ctx, a ident, h core.HostID) error {
	return only(call[struct{}](o, "UpdateHost", a, h))
}
func (o *Ops) Snapshot(_ ctx, a ident) error {
	return only(call[struct{}](o, "Snapshot", a))
}
func (o *Ops) Users(_ ctx, a ident) (core.UsersView, error) {
	return call[core.UsersView](o, "Users", a)
}
func (o *Ops) InviteUser(_ ctx, a ident, r core.InviteRequest) (core.Invitation, error) {
	return call[core.Invitation](o, "InviteUser", a, r)
}
func (o *Ops) UserLink(_ ctx, a ident, id string) (core.Invitation, error) {
	return call[core.Invitation](o, "UserLink", a, id)
}
func (o *Ops) ChangeUser(_ ctx, a ident, id string, p core.UserPatch) (core.UserInfo, error) {
	return call[core.UserInfo](o, "ChangeUser", a, id, p)
}
func (o *Ops) RemoveUser(_ ctx, a ident, id string) error {
	return only(call[struct{}](o, "RemoveUser", a, id))
}
func (o *Ops) SignOutUser(_ ctx, a ident, id string) error {
	return only(call[struct{}](o, "SignOutUser", a, id))
}
func (o *Ops) SetAccess(_ ctx, a ident, r core.AccessRequest) error {
	return only(call[struct{}](o, "SetAccess", a, r))
}
func (o *Ops) VerifyBaseline(_ ctx, a ident) error {
	return only(call[struct{}](o, "VerifyBaseline", a))
}
