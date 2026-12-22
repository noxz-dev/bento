package reconciler

import (
	"errors"
	"time"

	"bento/internal/core"
	"bento/internal/reconciler/plan"
)

const (
	maxAttempts = 5
	backoffMin  = 5 * time.Second
	backoffMax  = 5 * time.Minute
)

// errSuperseded ends a run because the environment wants something else now.
var errSuperseded = errors.New("superseded by a newer intent")

// waiting ends a run that can only go on when something outside happens. It
// gives the slot back and does not count as a failure.
type waiting struct {
	message string
	images  []string
	every   time.Duration // look again after this, at the latest
}

func (w *waiting) Error() string { return w.message }

// failure is an error with the row it happened in.
type failure struct {
	key  plan.Key
	step core.Step
	err  error
}

func (f *failure) Error() string { return string(f.step) + ": " + f.err.Error() }
func (f *failure) Unwrap() error { return f.err }

func asObstacle(err error) (*plan.Obstacle, bool) { return errors.AsType[*plan.Obstacle](err) }

// wrap adds the row to an error, except to those that are not failures.
func wrap(item plan.Item, err error) error {
	if _, ok := errors.AsType[*waiting](err); ok || errors.Is(err, errSuperseded) {
		return err
	}
	return &failure{item.Key, item.Step, err}
}

type retry int

const (
	retryLater  retry = iota // with backoff, a limited number of times
	retryNever               // nothing changes by trying again
	retryAlways              // an outage or a full pool, which ends by itself
)

var retries = map[core.Reason]retry{
	core.ReasonJobExitNonzero:         retryNever,
	core.ReasonJobTimeout:             retryNever,
	core.ReasonHealthTimeout:          retryNever, // Docker restarts the container by itself; waiting again only holds a slot
	core.ReasonCatalogInvalid:         retryNever,
	core.ReasonSandboxViolation:       retryNever,
	core.ReasonImageBuildFailed:       retryNever,
	core.ReasonImageTimeout:           retryNever,
	core.ReasonOverrideBehindBaseline: retryNever,
	core.ReasonDataResetRequired:      retryNever,
	core.ReasonSecretMissing:          retryNever,
	core.ReasonRefNotFound:            retryNever,

	core.ReasonNoCapacity:          retryAlways,
	core.ReasonNoHost:              retryAlways,
	core.ReasonRunnerUnavailable:   retryAlways,
	core.ReasonSharedServerDown:    retryAlways,
	core.ReasonGitUnavailable:      retryAlways,
	core.ReasonRegistryUnavailable: retryAlways,
}

// defaultReasons name failures that came without a reason.
var defaultReasons = map[plan.Key]core.Reason{
	plan.Reset: core.ReasonProvisionFailed, plan.Provision: core.ReasonProvisionFailed, plan.Cleanup: core.ReasonProvisionFailed,
	plan.Drop: core.ReasonProvisionFailed, plan.Prepare: core.ReasonApplyFailed, plan.Start: core.ReasonApplyFailed,
	plan.Stop: core.ReasonApplyFailed, plan.Remove: core.ReasonApplyFailed, plan.Unhook: core.ReasonSharedHookFailed,
	plan.Expose: core.ReasonRouteFailed,
}

// problem describes a failure for the environment's status.
func (f *failure) problem() core.Problem {
	p := core.Problem{Step: f.step, Reason: core.ReasonOf(f.err), Message: f.err.Error(), Since: time.Now()}
	if e, ok := errors.AsType[*core.Error](f.err); ok {
		p.Message, p.Component, p.Missing, p.Output = plan.Message(e), e.Component, e.Missing, core.OutputOf(e)
	}
	if d, ok := defaultReasons[f.key]; ok && p.Reason == core.ReasonInternal {
		p.Reason = d
	}
	return p
}

func schemaReason(r core.Reason) bool {
	return r == core.ReasonDataResetRequired || r == core.ReasonOverrideBehindBaseline
}

// degradation reasons describe the health of running containers and clear by themselves.
func degradation(r core.Reason) bool {
	switch r {
	case core.ReasonServiceUnhealthy, core.ReasonGateDown, core.ReasonSharedServerDown, core.ReasonRunnerUnavailable:
		return true
	}
	return false
}

// current reports whether the problem belongs to the newest revision.
func current(e core.Environment) bool { return e.Problem != nil && e.Problem.Revision == e.Revision }

// exhausted reports whether nothing happens until somebody changes something.
func exhausted(e core.Environment) bool {
	if e.Goal != core.GoalRunning || !current(e) {
		return false
	}
	switch retries[e.Problem.Reason] {
	case retryNever:
		return !schemaReason(e.Problem.Reason) || e.Applied.Revision == 0 || e.Problem.Attempts >= maxAttempts
	case retryLater:
		return e.Problem.Attempts >= maxAttempts
	}
	return false
}

// target is the revision to run. When the schema rules refuse the newest one,
// the last good one stays.
func target(e core.Environment) int {
	if current(e) && schemaReason(e.Problem.Reason) && e.Applied.Revision > 0 {
		return e.Applied.Revision
	}
	return e.Revision
}

func backoff(attempts int) time.Duration {
	d := backoffMin
	for range attempts - 1 {
		d = min(d*2, backoffMax)
	}
	return d
}
