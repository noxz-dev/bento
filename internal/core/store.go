package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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
	// transaction. fn runs once. It may read the store but not write to it: it
	// holds the only writer. Returning ErrNoChange writes nothing and returns the
	// current value with a nil error.
	UpdateEnvironment(ctx context.Context, id EnvID, fn func(e *Environment) (*Revision, []Event, error)) (Environment, error)

	Revision(ctx context.Context, id EnvID, number int) (Revision, error)
	Revisions(ctx context.Context, id EnvID) ([]Revision, error) // newest first

	AppendEvent(ctx context.Context, ev Event) error
	// Events returns records after seq in order; env "" means all.
	Events(ctx context.Context, env EnvID, afterSeq int64, limit int) ([]Event, error)
	RecentEvents(ctx context.Context, f EventFilter) ([]Event, error) // newest first
	// Subscribe delivers every event committed after the call. Slow readers miss
	// events and must re-read with Events; the channel closes with ctx.
	Subscribe(ctx context.Context) <-chan Event

	PRRecord(ctx context.Context, key PRKey) (PRRecord, error) // zero record when unknown
	// UpdatePRRecord applies fn to the current record in one transaction, because
	// intake and the operations both write it. fn must not use the store.
	UpdatePRRecord(ctx context.Context, key PRKey, fn func(*PRRecord)) error
	PRRecords(ctx context.Context) ([]PRRecord, error)

	// Image index: a cache of the registry's answers plus the newest main image.
	Image(ctx context.Context, image string, commit Commit) (Digest, bool, error)
	SaveImage(ctx context.Context, image string, commit Commit, d Digest) error
	SaveBuildResult(ctx context.Context, repo RepoName, commit Commit, ok bool) error
	BuildFailed(ctx context.Context, repo RepoName, commit Commit) (bool, error)
	NewestMain(ctx context.Context) (map[string]Commit, error) // component -> commit with an image
	SaveNewestMain(ctx context.Context, component string, commit Commit) error
	VerifiedBaseline(ctx context.Context) (Baseline, bool, error)
	// SaveVerifiedBaseline stores a baseline together with what the test jobs said about it.
	SaveVerifiedBaseline(ctx context.Context, b Baseline, tests MainTests) error
	// MainTests belong to the verified baseline; empty when no job tested it.
	MainTests(ctx context.Context) (MainTests, error)

	// Cached reads from the Git host; immutable per commit. key e.g. "bento-dir", "hashes:db/postgres".
	GitCache(ctx context.Context, repo RepoName, commit Commit, key string) ([]byte, bool, error)
	SaveGitCache(ctx context.Context, repo RepoName, commit Commit, key string, v []byte) error

	SaveHost(ctx context.Context, h Host) error
	Hosts(ctx context.Context) ([]Host, error) // by ID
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

	// KV holds small values without a table of their own, such as the last
	// snapshot, the sweep's state and what intake remembers of each pull request.
	SetKV(ctx context.Context, key string, v []byte) error
	KV(ctx context.Context, key string) ([]byte, bool, error)

	// PruneHistory removes what ended before the cutoff and nothing needs any more:
	// destroyed environments, events, runs, revisions, closed pull requests.
	PruneHistory(ctx context.Context, before time.Time) error
	// Backup writes a consistent copy of the database to path while it is in use.
	Backup(ctx context.Context, path string) error
	Close() error
}

// Prefixes of the KV keys that belong to one record. The rest of the key is its
// ID, and PruneHistory removes the entry when the record is gone.
const (
	KVPullRequest = "intake-pr:"  // PRKey
	KVJobRun      = "job/"        // JobRun.ID
	KVContainers  = "containers/" // EnvID
	KVVerdict     = "verdict/"    // EnvID
)

// LoadKV reads a JSON record. ok is false when there is none, or an empty one.
func LoadKV[T any](ctx context.Context, st interface {
	KV(ctx context.Context, key string) ([]byte, bool, error)
}, key string) (v T, ok bool, err error) {
	raw, ok, err := st.KV(ctx, key)
	if err != nil || !ok || len(raw) == 0 {
		return v, false, err
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return v, false, Wrap(ReasonInternal, err, "read the record %s", key)
	}
	return v, true, nil
}

func SaveKV(ctx context.Context, st Store, key string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return Wrap(ReasonInternal, err, "write the record %s", key)
	}
	return st.SetKV(ctx, key, raw)
}

// Cached returns what read answers for a commit, and asks it once: the store keeps
// the answer. An entry that cannot be read is replaced.
func Cached[T any](ctx context.Context, st Store, repo RepoName, commit Commit, key string, read func() (T, error)) (T, error) {
	var v T
	raw, ok, err := st.GitCache(ctx, repo, commit, key)
	if err != nil {
		return v, err
	}
	if ok && json.Unmarshal(raw, &v) == nil {
		return v, nil
	}
	if v, err = read(); err != nil {
		return v, err
	}
	if raw, err = json.Marshal(v); err != nil {
		return v, fmt.Errorf("encode cache entry %s: %w", key, err)
	}
	return v, st.SaveGitCache(ctx, repo, commit, key, raw)
}

// ErrNoChange aborts UpdateEnvironment and UpdateUser without an error.
var ErrNoChange = errors.New("no change")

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
	DismissedTag  string   `json:"dismissed_tag,omitempty"` // tag in the title at dismissal; a different tag ends it
	DismissedCmd  string   `json:"dismissed_cmd,omitempty"` // stamp of the last dismissal or join by click; only a command above it counts
	StoreJoin     EnvID    `json:"store_join,omitempty"`    // joined by click or CLI
	Suggested     bool     `json:"suggested,omitempty"`     // the one suggestion was posted
	LastReport    string   `json:"last_report,omitempty"`   // hash of the last report posted
	LastStatus    string   `json:"last_status,omitempty"`   // hash of the status in it, without the comment
	LastTests     string   `json:"last_tests,omitempty"`    // hash of the last status of the tests; "" when there was none
	TestsPending  bool     `json:"tests_pending,omitempty"` // that status says that a verdict will follow
	LastCommentAt string   `json:"last_comment,omitempty"`  // stamp of the newest comment already read
	// ClosedAt is when intake first missed it among the open ones; zero while it is open.
	ClosedAt time.Time `json:"closed_at,omitzero"`
	// Final is the report on the merge until the Git host has taken it.
	Final *PRReport `json:"final,omitempty"`
}

// HostTokenLife is how long a runner can be away before it has to join again. A
// running one renews its token every day.
const HostTokenLife = 90 * 24 * time.Hour

// Token purposes that several packages handle. They are stored.
const (
	PurposeJoin   = "join" // a new host proves itself with it once
	PurposeRunner = string(IdentityRunner)
)

type Token struct {
	ID       string   `json:"id"`
	Hash     string   `json:"-"`
	Identity Identity `json:"identity"`
	Purpose  string   `json:"purpose"` // one of internal/auth's purposes, "join", or the kind of an agent, pipeline or runner
	// Platform lets a join or runner token register the host that runs the shared servers. Nothing else decides that role.
	Platform  bool       `json:"platform,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

func (t Token) Expired(now time.Time) bool { return t.ExpiresAt != nil && !now.Before(*t.ExpiresAt) }

// HashToken is the form in which every token is stored: hex SHA-256.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// DeleteTokens deletes the tokens that match. One that is gone already is no error.
func DeleteTokens(ctx context.Context, st interface {
	Tokens(ctx context.Context) ([]Token, error)
	DeleteToken(ctx context.Context, id string) error
}, match func(Token) bool) error {
	all, err := st.Tokens(ctx)
	if err != nil {
		return err
	}
	for _, t := range all {
		if !match(t) {
			continue
		}
		if err := st.DeleteToken(ctx, t.ID); err != nil && !IsReason(err, ReasonNotFound) {
			return err
		}
	}
	return nil
}
