// Package control is the one place where intents enter bento. The API, the CLI,
// the MCP server, the dashboard and the pull request intake all end here. It
// checks who asks and what they may do, writes the intent and its event into the
// store, and tells the reconciler. It never touches a host or a server itself.
package control

import (
	"cmp"
	"context"
	"io"
	"log/slog"
	"slices"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/intake"
	"bento/internal/logs"
	"bento/internal/reconciler"
	"bento/internal/resolver"
)

type Deps struct {
	Store    core.Store
	Manager  *reconciler.Manager
	Pool     core.RunnerPool
	Resolver *resolver.Resolver
	Provider core.Provider
	Secrets  core.SecretSource
	Blobs    core.BlobStore
	Config   func() *config.Config
	Central  func() core.Catalog
	// Identity matches an account on the Git host to a sign-in.
	Identity func(core.GitUser) (core.Identity, bool)
	// TestLogin asks a shared service for a token of the test identity:
	// auth.Platform.TestLogin. nil when nothing offers one.
	TestLogin func(ctx context.Context, service core.Descriptor, env string) (*core.Login, error)
	Refused   *logs.Refused // the same one as in logs.Archive
	Rand      io.Reader
	Log       *slog.Logger // nil: the default logger

	// These may stay nil; then the views lack what they report.
	DataBytes    func(ctx context.Context, id core.EnvID) (map[string]int64, error)
	SharedHealth func() map[string]core.SharedHealth // of what the platform project runs
	LastSnapshot func() time.Time
	// OpenPullRequests is what the intake read last, and why it could not read a
	// repository. nil: no Git host is polled.
	OpenPullRequests func() (map[core.RepoName]intake.Reading, map[core.RepoName]string)
	// PokeIntake makes the intake read a repository now. nil: its next pass does.
	PokeIntake func(repo core.RepoName)
	// PokePlatform makes the platform project take up a change now, see
	// platform.Platform.Poke. nil: its next pass does.
	PokePlatform func()
	Version      string // of this program
	// UpdateRunner makes a connected runner continue as this program.
	UpdateRunner func(ctx context.Context, host core.HostID) error
	Alerts       func(ctx context.Context) ([]core.Alert, error) // that are out
	Files        func() core.FileState
	TakeSnapshot func(ctx context.Context) error
}

// Hygiene is the part of hygiene.Hygiene that admins start by hand.
type Hygiene interface {
	RequestBaselineCheck(ctx context.Context) error
	ConfirmSweep(ctx context.Context, by core.Identity) (core.SweepReport, error)
}

// Service implements core.Operations.
type Service struct {
	Deps
	hygiene Hygiene
	started time.Time

	// naming is held while an environment comes to life or ends: from the check of
	// its name and the dismissals to the commit.
	naming chan struct{}
	egress chan struct{} // held while the list of allowed calls is changed

	mu     sync.Mutex
	limits map[string]*rate.Limiter // changes and dry runs per minute, by who they count for
	tokens map[string]core.Login    // test tokens by service and environment
}

var _ core.Operations = (*Service)(nil)

func New(d Deps) *Service {
	if d.Log == nil {
		d.Log = slog.Default()
	}
	if d.Refused == nil {
		d.Refused = &logs.Refused{}
	}
	return &Service{
		Deps: d, started: time.Now(), naming: make(chan struct{}, 1), egress: make(chan struct{}, 1),
		limits: map[string]*rate.Limiter{}, tokens: map[string]core.Login{},
	}
}

// UseHygiene sets what ConfirmSweep and VerifyBaseline call. It is set after
// New, because hygiene needs the service too. Call it before serving.
func (s *Service) UseHygiene(h Hygiene) { s.hygiene = h }

// hold takes a channel used as a lock.
func hold(ctx context.Context, lock chan struct{}) (release func(), err error) {
	select {
	case lock <- struct{}{}:
		return func() { <-lock }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// ---- finding an environment --------------------------------------------------

// find looks an environment up by name, then by ID. The holder of a name comes
// before one that is being destroyed. For the system the ID comes first, because
// a person may name an environment like another one's ID.
func (s *Service) find(ctx context.Context, actor core.Identity, name string) (core.Environment, error) {
	byName := func() (core.Environment, error) { return s.Store.EnvironmentByName(ctx, name) }
	byID := func() (core.Environment, error) {
		e, err := s.Store.Environment(ctx, core.EnvID(name))
		if err == nil && e.State == core.StateDestroyed {
			return e, core.Errorf(core.ReasonNotFound, "environment %s is destroyed", name)
		}
		return e, err
	}
	ways := []func() (core.Environment, error){byName, byID}
	if actor.Kind == core.IdentitySystem {
		slices.Reverse(ways)
	}
	for _, way := range ways {
		if e, err := way(); err == nil || !core.IsReason(err, core.ReasonNotFound) {
			return e, err
		}
	}
	return core.Environment{}, core.Errorf(core.ReasonNotFound, "there is no environment %s", name)
}

// findAny also finds the newest destroyed one, for its history and logs.
func (s *Service) findAny(ctx context.Context, actor core.Identity, name string) (core.Environment, error) {
	e, err := s.find(ctx, actor, name)
	if !core.IsReason(err, core.ReasonNotFound) {
		return e, err
	}
	all, listErr := s.Store.Environments(ctx, true)
	if listErr != nil {
		return core.Environment{}, listErr
	}
	for _, e := range slices.Backward(all) {
		if e.Name == name || e.ID == core.EnvID(name) {
			return e, nil
		}
	}
	return core.Environment{}, err
}

func alive(e core.Environment) bool {
	return e.Goal != core.GoalDestroyed && e.State != core.StateDestroyed
}

// ---- small helpers ----------------------------------------------------------

func invalid(format string, a ...any) error {
	return core.Errorf(core.ReasonInvalidRequest, format, a...)
}

// repositoryOf names the repository of a component, or "" when only a branch knows it.
func (s *Service) repositoryOf(rev core.Revision, component string) core.RepoName {
	return cmp.Or(s.Central().Components[component].Repository, rev.Descriptors[component].Repository)
}
