// Package intake turns pull request titles and comments into environment
// membership. It polls the Git host; webhooks only make it poll sooner.
//
// Every pass recomputes what should be true from titles, comments and the
// store, and applies the difference. A repository that could not be read keeps
// its members as they are.
package intake

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"bento/internal/config"
	"bento/internal/core"
)

// Control receives the intents. control.Service implements it.
type Control interface {
	// SyncMembers makes the environment's pull request layer equal to members. It
	// creates the environment when name is unknown and members is not empty; the
	// first member's author becomes the creator. Idempotent: equal members change
	// nothing.
	//
	// A pull request whose record says that it was dismissed, or that belongs to
	// an environment which is destroyed, is not taken in. The answer is
	// ReasonConflict: the pass began before the destroy, and the next one knows.
	//
	// A member takes over the overrides of its repository's components that
	// follow the same branch and are not pinned: they are removed in the same
	// change, so that the branch's end is the pull request's end.
	SyncMembers(ctx context.Context, name string, members []core.Member, cause core.Cause) (core.Environment, error)
	SetConflict(ctx context.Context, id core.EnvID, message string) error // "" clears
	// MoveMerged moves the baseline of the pull request's components to commit and removes the member.
	MoveMerged(ctx context.Context, id core.EnvID, key core.PRKey, commit core.Commit) error
	// FollowBranches reports new heads of the branches API overrides follow: by component, the
	// override with the newest commit. One that follows another branch by now stays.
	FollowBranches(ctx context.Context, id core.EnvID, heads map[string]core.Override) error
	Redeploy(ctx context.Context, id core.EnvID, components []string, actor core.Identity) error
	Retest(ctx context.Context, id core.EnvID, actor core.Identity) error // runs the tests of the newest revision again
	Status(ctx context.Context, id core.EnvID) (core.Status, error)       // the members in a fixed order
}

// Resolver is the part of resolver.Resolver the intake uses.
type Resolver interface {
	TrackMain(ctx context.Context, repo core.RepoName) error
	MainWith(ctx context.Context, repo core.RepoName, merge core.Commit) (at core.Commit, ok bool, err error)
}

type Deps struct {
	Provider core.Provider
	Store    core.Store
	Resolver Resolver
	Control  Control
	Config   *config.Config
	Central  func() core.Catalog
	// Identity matches an account on the Git host to a sign-in.
	Identity func(core.GitUser) (core.Identity, bool)
}

// Health is the state of the polling, for alerts.
type Health struct {
	LastPoll      time.Time // last pass that read every repository
	TokenRejected bool
	Failing       map[core.RepoName]string
}

type Intake struct {
	Deps
	passing chan struct{} // one pass at a time; a channel, because it is held across I/O

	mu     sync.Mutex
	poked  map[core.RepoName]bool
	health Health
	open   map[core.RepoName]Reading
	wake   chan struct{}

	lastPass atomic.Int64 // Unix nanoseconds, 0 before the first
}

// Reading is what the last successful read of a repository found.
type Reading struct {
	At           time.Time
	PullRequests []core.PullRequest // open ones
}

func New(d Deps) *Intake {
	return &Intake{
		Deps: d, passing: make(chan struct{}, 1), poked: map[core.RepoName]bool{}, wake: make(chan struct{}, 1),
		health: Health{Failing: map[core.RepoName]string{}}, open: map[core.RepoName]Reading{},
	}
}

// Poke asks for a poll of one repository now. It never blocks, and unknown
// names do nothing.
func (in *Intake) Poke(repo core.RepoName) {
	repo, known := in.Central().Repository(repo)
	if !known {
		return
	}
	in.mu.Lock()
	in.poked[repo] = true
	in.mu.Unlock()
	select {
	case in.wake <- struct{}{}:
	default:
	}
}

func (in *Intake) Health() Health {
	in.mu.Lock()
	defer in.mu.Unlock()
	h := in.health
	h.Failing = maps.Clone(h.Failing)
	return h
}

// Open returns the open pull requests as they were read last, by repository.
// Callers must not change the lists.
func (in *Intake) Open() map[core.RepoName]Reading {
	in.mu.Lock()
	defer in.mu.Unlock()
	return maps.Clone(in.open)
}

// LastPass is when the last pass of Run ended, well or not, for the liveness
// check. An outage of the Git host is not a hung loop; Health tells about it.
func (in *Intake) LastPass() time.Time {
	if at := in.lastPass.Load(); at != 0 {
		return time.Unix(0, at)
	}
	return time.Time{}
}

// pokeDelay lets the webhooks of one push arrive together, and bounds how
// often a flood of webhooks can make the intake poll.
const pokeDelay = time.Second

// Run polls until ctx ends.
func (in *Intake) Run(ctx context.Context) error {
	pollEvery, commentsEvery := in.Config.Intake.PollEvery.D(), in.Config.Intake.CommentsEvery.D()
	tick := time.NewTicker(pollEvery)
	defer tick.Stop()
	pass := func(sc scope) {
		in.log(in.pass(ctx, sc))
		in.lastPass.Store(time.Now().UnixNano())
	}
	comments := time.Now()
	pass(scope{comments: true})
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
			// A tick comes a little early or late, and must not put it off to the next one.
			sc := scope{comments: time.Since(comments) > commentsEvery-pollEvery/2}
			if sc.comments {
				comments = time.Now()
			}
			pass(sc)
		case <-in.wake:
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(pokeDelay):
			}
			in.mu.Lock()
			repos := in.poked
			in.poked = map[core.RepoName]bool{}
			in.mu.Unlock()
			pass(scope{repos: repos, comments: true})
		}
	}
}

func (in *Intake) log(err error) {
	if err != nil && !errors.Is(err, context.Canceled) {
		slog.Warn("intake poll incomplete; what could not be read is unchanged", "error", err)
	}
}

// PollOnce reads every repository and every comment once and applies the
// result. The error lists what could not be read or applied; everything else
// was still done.
func (in *Intake) PollOnce(ctx context.Context) error { return in.pass(ctx, scope{comments: true}) }

// scope limits a pass. A repository outside it counts as not read.
type scope struct {
	repos    map[core.RepoName]bool // nil: all
	comments bool                   // read comments again, not only for new pull requests
}
