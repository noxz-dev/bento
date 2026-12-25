package core

import (
	"context"
	"time"
)

// Store is the only writer of orchestrator state. Reads return copies. Lookups
// of one missing thing return ReasonNotFound.
type Store interface {
	// CreateEnvironment stores e with its first revision and event atomically.
	// ReasonConflict when a live environment already has the name.
	CreateEnvironment(ctx context.Context, e Environment, first Revision, ev Event) error
	Environment(ctx context.Context, id EnvID) (Environment, error)
	// EnvironmentByName finds the one that holds the name, else one whose teardown
	// still runs (Goal destroyed). A new one may take the name of the latter.
	EnvironmentByName(ctx context.Context, name string) (Environment, error)
	Environments(ctx context.Context, includeDestroyed bool) ([]Environment, error)
	// UpdateEnvironment reads, calls fn, and writes fn's changes with a new
	// revision (if fn returns one; its Number is assigned) and events in one
	// transaction. fn may run again on a conflict, so it must be pure. It may
	// read the store but not write to it: it holds the only writer. Returning
	// ErrNoChange writes nothing and returns the current value with a nil error.
	UpdateEnvironment(ctx context.Context, id EnvID, fn func(e *Environment) (*Revision, []Event, error)) (Environment, error)

	Revision(ctx context.Context, id EnvID, number int) (Revision, error)
	Revisions(ctx context.Context, id EnvID, limit int) ([]Revision, error) // newest first

	AppendEvent(ctx context.Context, ev Event) error
	// Events returns records after seq in order; env "" means all.
	Events(ctx context.Context, env EnvID, afterSeq int64, limit int) ([]Event, error)
	RecentEvents(ctx context.Context, f EventFilter) ([]Event, error) // newest first
	// Subscribe delivers every event committed after the call. Slow readers miss
	// events and must re-read with Events; the channel closes with ctx.
	Subscribe(ctx context.Context) <-chan Event

	// Dismissals: open pull requests that no longer count after a destroy or expiry.
	PRRecord(ctx context.Context, key PRKey) (PRRecord, error) // zero record when unknown
	// UpdatePRRecord applies fn to the current record in one transaction, because
	// intake and the operations both write it. fn must not use the store.
	UpdatePRRecord(ctx context.Context, key PRKey, fn func(*PRRecord)) (PRRecord, error)
	PRRecords(ctx context.Context) ([]PRRecord, error)

	// Image index: a cache of the registry's answers plus the newest main image.
	Image(ctx context.Context, image string, commit Commit) (Digest, bool, error)
	SaveImage(ctx context.Context, image string, commit Commit, d Digest) error
	SaveBuildResult(ctx context.Context, repo RepoName, commit Commit, ok bool) error
	BuildFailed(ctx context.Context, repo RepoName, commit Commit) (bool, error)
	NewestMain(ctx context.Context) (map[string]Commit, error) // component -> commit with an image
	SaveNewestMain(ctx context.Context, component string, commit Commit) error
	VerifiedBaseline(ctx context.Context) (Baseline, bool, error)
	SaveVerifiedBaseline(ctx context.Context, b Baseline) error

	// Cached reads from the Git host; immutable per commit. key e.g. "bento-dir", "hashes:db/postgres".
	GitCache(ctx context.Context, repo RepoName, commit Commit, key string) ([]byte, bool, error)
	SaveGitCache(ctx context.Context, repo RepoName, commit Commit, key string, v []byte) error

	SaveHost(ctx context.Context, h Host) error
	Hosts(ctx context.Context) ([]Host, error)
	DeleteHost(ctx context.Context, id HostID) error

	SaveSavedData(ctx context.Context, d SavedData) error
	SavedData(ctx context.Context, id EnvID) (SavedData, error)
	AllSavedData(ctx context.Context) ([]SavedData, error) // by name
	DeleteSavedData(ctx context.Context, id EnvID) error

	SaveJobRun(ctx context.Context, j JobRun) error
	JobRun(ctx context.Context, id string) (JobRun, error)
	JobRuns(ctx context.Context, env EnvID, limit int) ([]JobRun, error)
	SaveLogInstance(ctx context.Context, l LogInstance) error
	LogInstances(ctx context.Context, env EnvID, component string) ([]LogInstance, error) // newest first

	// Tokens are stored as SHA-256 hashes.
	SaveToken(ctx context.Context, t Token) error
	TokenByHash(ctx context.Context, hash string) (Token, error)
	Tokens(ctx context.Context) ([]Token, error)
	DeleteToken(ctx context.Context, id string) error // ReasonNotFound when gone; one-time tokens are redeemed by deleting

	// People who may sign in.
	Users(ctx context.Context) ([]User, error)
	User(ctx context.Context, id string) (User, error) // ReasonNotFound when unknown
	// UpdateUser changes a record, or creates it, in one transaction. fn must not
	// use the store; ErrNoChange from it writes nothing.
	UpdateUser(ctx context.Context, id string, fn func(u *User, exists bool) error) (User, error)
	TouchUser(ctx context.Context, id string, at time.Time) error
	DeleteUser(ctx context.Context, id string) error

	// Encrypted secret rows, used only by the secret package.
	PutSecret(ctx context.Context, scope, name string, ciphertext []byte, meta []byte) error
	GetSecret(ctx context.Context, scope, name string) (ciphertext, meta []byte, err error)
	ListSecrets(ctx context.Context, scope string) (map[string][]byte, error) // name -> meta
	DeleteSecrets(ctx context.Context, scope, name string) error              // name "" deletes the scope

	// KV holds small singletons (last snapshot, sweep state, admin link hash).
	SetKV(ctx context.Context, key string, v []byte) error
	KV(ctx context.Context, key string) ([]byte, bool, error)

	// PruneHistory removes what ended before the cutoff and nothing needs any more:
	// destroyed environments, events, runs, revisions, closed pull requests.
	PruneHistory(ctx context.Context, before time.Time) error
	// Backup writes a consistent copy of the database to path while it is in use.
	Backup(ctx context.Context, path string) error
	Close() error
}

type noChange struct{}

func (noChange) Error() string { return "no change" }

// ErrNoChange aborts UpdateEnvironment without an error.
var ErrNoChange error = noChange{}

type EventFilter struct {
	Env    EnvID
	Actor  string
	Type   string
	Before int64 // seq; 0 for newest
	Limit  int
}

// PRRecord is what intake remembers about a pull request between polls.
type PRRecord struct {
	PRKey
	Env           EnvID    `json:"env,omitempty"` // current membership
	JoinedBy      JoinedBy `json:"joined_by,omitempty"`
	Dismissed     bool     `json:"dismissed,omitempty"`
	DismissedTag  string   `json:"dismissed_tag,omitempty"` // raw tag at dismissal; a different tag ends it
	DismissedCmd  string   `json:"dismissed_cmd,omitempty"` // stamp of the dismissal; a command above it ends it
	StoreJoin     EnvID    `json:"store_join,omitempty"`    // joined by click or CLI
	Suggested     bool     `json:"suggested,omitempty"`     // the one suggestion was posted
	LastReport    string   `json:"last_report,omitempty"`   // hash of the last report posted
	LastCommentAt string   `json:"last_comment,omitempty"`  // newest comment ID already read
	Left          bool     `json:"left,omitempty"`          // last command was leave
	// ClosedAt is when intake first missed it among the open ones; zero while it is open.
	ClosedAt time.Time `json:"closed_at,omitzero"`
}

// HostTokenLife is how long a runner can be away before it has to join again. A
// running one renews its token every day.
const HostTokenLife = 90 * 24 * time.Hour

type Token struct {
	ID       string   `json:"id"`
	Hash     string   `json:"-"`
	Identity Identity `json:"identity"`
	Purpose  string   `json:"purpose"` // "login", "agent", "pipeline", "runner", "join", "admin-link", "session"
	OneTime  bool     `json:"one_time,omitempty"`
	// Platform lets a join or runner token register the host that runs the shared servers. Nothing else decides that role.
	Platform  bool       `json:"platform,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}
