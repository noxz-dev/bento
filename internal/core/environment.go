package core

import (
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

type IdentityKind string

const (
	IdentityUser     IdentityKind = "user"
	IdentityAgent    IdentityKind = "agent"
	IdentityPipeline IdentityKind = "pipeline"
	IdentityRunner   IdentityKind = "runner"
	IdentitySystem   IdentityKind = "system"
)

type Identity struct {
	Kind  IdentityKind `json:"kind"`
	ID    string       `json:"id"` // lowercased e-mail for users, agent name, repository or host
	Name  string       `json:"name,omitempty"`
	Admin bool         `json:"admin,omitempty"`
	// Responsible is the person behind an agent. They hear about its environments.
	Responsible string `json:"responsible,omitempty"`
}

func (i Identity) String() string { return string(i.Kind) + ":" + i.ID }

// Same compares who it is, ignoring display name and role.
func (i Identity) Same(o Identity) bool { return i.Kind == o.Kind && i.ID == o.ID }

var SystemIdentity = Identity{Kind: IdentitySystem, ID: "bento", Admin: true}

// MCPAgentPrefix and a person's ID make the ID of the agent that acts for that
// person over MCP. Its rights follow the ID, so nobody else may have it.
const MCPAgentPrefix = "mcp-"

type Role string

const (
	RoleEditor Role = "editor" // may do everything with the environment
	RoleReader Role = "reader"
)

type State string

const (
	StateRequested    State = "requested"
	StateResolving    State = "resolving"
	StateProvisioning State = "provisioning"
	StateMigrating    State = "migrating"
	StateStarting     State = "starting"
	StateReady        State = "ready"
	StateDegraded     State = "degraded"
	StateStopped      State = "stopped"
	StateFailed       State = "failed"
	StateDestroying   State = "destroying"
	StateDestroyed    State = "destroyed"
)

// Settled reports whether the reconciler has nothing in progress.
func (s State) Settled() bool {
	switch s {
	case StateReady, StateDegraded, StateStopped, StateFailed, StateDestroyed:
		return true
	}
	return false
}

// Goal is what the reconciler drives an environment towards.
type Goal string

const (
	GoalRunning   Goal = "running"
	GoalStopped   Goal = "stopped"
	GoalDestroyed Goal = "destroyed"
)

type Step string

const (
	StepResolve   Step = "resolve"
	StepPlace     Step = "place"
	StepProvision Step = "provision"
	StepRender    Step = "render"
	StepMigrate   Step = "migrate"
	StepBootstrap Step = "bootstrap"
	StepStart     Step = "start"
	StepSeed      Step = "seed"
	StepExpose    Step = "expose"
	StepReport    Step = "report"
	StepTeardown  Step = "teardown"
)

type JoinedBy string

const (
	JoinedByTag        JoinedBy = "tag"
	JoinedByComment    JoinedBy = "comment"
	JoinedBySuggestion JoinedBy = "suggestion"
	JoinedByCLI        JoinedBy = "cli"
)

type PRState string

const (
	PROpen      PRState = "open"
	PRCompleted PRState = "completed"
	PRAbandoned PRState = "abandoned"
)

type PRKey struct {
	Repo   RepoName `json:"repo"`
	Number int      `json:"number"`
}

// Member is one pull request that belongs to an environment (layer 2).
type Member struct {
	PRKey
	Title       string   `json:"title"`
	Branch      string   `json:"branch"`
	Head        Commit   `json:"head"`
	Author      Identity `json:"author"`
	URL         string   `json:"url,omitempty"`
	JoinedBy    JoinedBy `json:"joined_by"`
	State       PRState  `json:"state"`
	MergeCommit Commit   `json:"merge_commit,omitempty"` // completed: held until main has an image containing it
}

// Override points one component at a branch or commit (layer 3).
type Override struct {
	Ref    string `json:"ref,omitempty"`    // branch to follow
	Commit Commit `json:"commit,omitempty"` // resolved head, or the pinned commit
	Pinned bool   `json:"pinned,omitempty"`
	Source string `json:"source"` // "pr:api#412", "user:anna", "agent:review-bot"
}

// Policy is never partially set in a stored environment; defaults are applied on create.
type Policy struct {
	AutoUpdate       bool     `json:"auto_update"`
	IdleStopAfter    Duration `json:"idle_stop_after"`
	OnSchemaConflict string   `json:"on_schema_conflict"` // "ask" or "reset"
	SeedSet          string   `json:"seed"`               // default NoSeed
}

// NoSeed is the name of the empty seed set.
const NoSeed = "none"

// Layers is everything an environment's revisions are composed from. It is the
// only part intents write. Composition is a pure function of Layers, the
// baseline and the descriptors at the pinned commits.
type Layers struct {
	Members      map[string]Member   `json:"members"`      // key "repo#number"
	Overrides    map[string]Override `json:"overrides"`    // key component; wins over members
	Dependencies map[string]Mode     `json:"dependencies"` // only entries that differ from shared; includes shared services
	Policy       Policy              `json:"policy"`
	Baseline     Baseline            `json:"baseline"`
}

func (k PRKey) String() string { return string(k.Repo) + "#" + strconv.Itoa(k.Number) }

// ParsePRKey reads what String writes, such as api#412.
func ParsePRKey(s string) (PRKey, error) {
	repo, number, _ := strings.Cut(strings.TrimSpace(s), "#")
	n, err := strconv.Atoi(number)
	if repo == "" || err != nil || n < 1 {
		return PRKey{}, Errorf(ReasonInvalidRequest, "%q is no pull request; write the repository and the number, such as api#412", s)
	}
	return PRKey{Repo: RepoName(repo), Number: n}, nil
}

// Baseline pins every catalog component. A merged component moves on its own;
// a refresh replaces the whole map.
type Baseline struct {
	Ref      string            `json:"ref"`
	PinnedAt time.Time         `json:"pinned_at"`
	Commits  map[string]Commit `json:"commits"` // key component
}

type Cause struct {
	Actor  string `json:"actor"`
	Intent string `json:"intent"`
}

// Pin is one component of a revision.
type Pin struct {
	Commit   Commit `json:"commit"`
	Ref      string `json:"ref"`
	Source   string `json:"source"` // "baseline" or the override's source
	Override bool   `json:"override"`
	Pinned   bool   `json:"pinned,omitempty"`
}

// Revision is immutable once stored.
type Revision struct {
	Env          EnvID                 `json:"env"`
	Number       int                   `json:"revision"`
	Cause        Cause                 `json:"cause"`
	CreatedAt    time.Time             `json:"created_at"`
	Baseline     Baseline              `json:"baseline"`
	Components   map[string]Pin        `json:"components"`
	Descriptors  map[string]Descriptor `json:"descriptors"` // as read at the pinned commits
	Dependencies map[string]Mode       `json:"dependencies"`
	Policy       Policy                `json:"policy"`
	RollbackOf   int                   `json:"rollback_of,omitempty"`
}

// Problem is why an environment is not where its newest revision wants it.
type Problem struct {
	Step      Step      `json:"step,omitempty"`
	Reason    Reason    `json:"reason"`
	Message   string    `json:"message"`
	Component string    `json:"component,omitempty"`
	Revision  int       `json:"revision,omitempty"`
	Missing   []string  `json:"missing,omitempty"`
	Since     time.Time `json:"since"`
	Attempts  int       `json:"attempts,omitempty"`
	Output    string    `json:"output,omitempty"` // see Error.Output
}

// Applied is what the reconciler knows to be true about data and containers.
// Each field is written right after the step that made it true.
type Applied struct {
	Revision    int               `json:"revision"`              // last revision that reached ready
	StartedRev  int               `json:"started_revision"`      // last revision whose containers were applied
	Provisioned map[string]string `json:"provisioned,omitempty"` // dependency -> fingerprint of mode+databases
	// Names are the dedicated servers whose volume was saved from another
	// environment, with the environment whose names their databases carry.
	Names        map[string]EnvID  `json:"names,omitempty"`
	Migrations   []FileHash        `json:"migrations,omitempty"`    // applied by the migrate job
	MigratorPin  Commit            `json:"migrator_pin,omitempty"`  // fallback comparison without folders
	JobDigests   map[string]Digest `json:"job_digests,omitempty"`   // component -> digest it last succeeded with since the last reset
	DataEpoch    int               `json:"data_epoch"`              // increments on every reset
	Resetting    bool              `json:"resetting,omitempty"`     // a note about a reset lies in the bucket, see plan.ResetKey
	HookNotified bool              `json:"hook_notified,omitempty"` // shared services know about it
}

type FileHash struct {
	Path string `json:"path"`
	Hash string `json:"hash"`
}

// Environment is the aggregate root. Only the control service writes it,
// always through Store.UpdateEnvironment, one update after the other.
type Environment struct {
	ID       EnvID    `json:"id"`
	Name     string   `json:"name"`
	Version  int64    `json:"version"` // counts the updates; set by the store
	Creator  Identity `json:"creator"` // for a tag, the author of the first pull request
	Goal     Goal     `json:"goal"`
	State    State    `json:"state"`
	Layers   Layers   `json:"layers"`
	Revision int      `json:"revision"` // newest
	Applied  Applied  `json:"applied"`
	Problem  *Problem `json:"problem,omitempty"`
	Conflict string   `json:"conflict,omitempty"` // two PRs of one repository; set by intake
	Behind   []string `json:"behind,omitempty"`   // components behind main, and "baseline" when a refresh was skipped
	Host     HostID   `json:"host,omitempty"`     // placement; empty when none
	Reserved int64    `json:"reserved_bytes"`     // held on Host
	// Sleepers is the part of Reserved that a service gives back while it sleeps.
	Sleepers map[string]int64 `json:"sleepers,omitempty"`
	Limits   int64            `json:"limit_bytes"` // sum of hard limits on Host
	// MoveTo is the host that the environment is asked to go to. It is cleared when
	// the environment is there, and when that turned out to be impossible.
	MoveTo    HostID     `json:"move_to,omitempty"`
	MovedAt   *time.Time `json:"moved_at,omitempty"` // when it last changed its host while it ran
	QueuedAt  *time.Time `json:"queued_at,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
	// ExpiresAt is the lifetime set through the API; nil means pull requests alone keep it alive.
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	OrphanedAt *time.Time `json:"orphaned_at,omitempty"` // last reason to exist ended; grace period runs
	WarnedAt   *time.Time `json:"warned_at,omitempty"`
	StoppedAt  *time.Time `json:"stopped_at,omitempty"`
	// Asleep: nobody stopped it, Bento did because nobody used it. The next visit
	// starts it. It means nothing while Goal is running.
	Asleep      bool       `json:"asleep,omitempty"`
	DestroyedAt *time.Time `json:"destroyed_at,omitempty"`
	LastUsed    time.Time  `json:"last_used"`
	// Redeploy changes when a caller asks for containers to be recreated on the same revision.
	Redeploy map[string]int `json:"redeploy,omitempty"` // component, or "*" for all
	// ResetWanted is a data epoch to reach: a reset runs while Applied.DataEpoch < ResetWanted.
	ResetWanted int `json:"reset_wanted,omitempty"`
	// Data is the saved data that a reset loads; "" means empty databases.
	Data EnvID `json:"data,omitempty"`
	// Saving is the saved data that the databases are being copied to.
	Saving EnvID `json:"saving,omitempty"`
}

// Alive is false from the moment a teardown is decided, which gives the name free
// at once.
func (e *Environment) Alive() bool { return e.Goal != GoalDestroyed && e.State != StateDestroyed }

// RoleOf is what somebody may do. People share all environments. An agent changes
// only what it created. The environment that Bento keeps for itself is for admins.
func (e *Environment) RoleOf(id Identity) Role {
	switch {
	case id.Kind == IdentityAgent:
		if e.Creator.Same(id) {
			return RoleEditor
		}
	case id.Admin, id.Kind == IdentityUser && e.Creator.Kind != IdentitySystem:
		return RoleEditor
	}
	return RoleReader
}

// People are those whose work is in the environment: who created it, the person
// behind an agent that did, the authors of its pull requests, and who added a
// branch by hand.
func (e *Environment) People() []Identity {
	var out []Identity
	add := func(id Identity) {
		id.Admin = false
		if id.Kind == IdentityUser && id.ID != "" && !slices.ContainsFunc(out, id.Same) {
			out = append(out, id)
		}
	}
	add(e.Creator)
	if e.Creator.Kind == IdentityAgent {
		add(Identity{Kind: IdentityUser, ID: e.Creator.Responsible})
	}
	for _, key := range slices.Sorted(maps.Keys(e.Layers.Members)) {
		add(e.Layers.Members[key].Author)
	}
	for _, name := range slices.Sorted(maps.Keys(e.Layers.Overrides)) {
		if id, ok := strings.CutPrefix(e.Layers.Overrides[name].Source, string(IdentityUser)+":"); ok {
			add(Identity{Kind: IdentityUser, ID: id})
		}
	}
	return out
}

// Involves tells an environment that is somebody's concern from all the others.
func (e *Environment) Involves(id Identity) bool {
	return e.Creator.Same(id) || slices.ContainsFunc(e.People(), id.Same)
}

// HasBranch reports whether a pull request or an override brings in a branch of
// this name.
func (e *Environment) HasBranch(branch string) bool {
	for _, m := range e.Layers.Members {
		if m.Branch == branch {
			return true
		}
	}
	for _, o := range e.Layers.Overrides {
		if o.Ref == branch {
			return true
		}
	}
	return false
}

// Event is one record behind the timeline, the event stream and the audit view.
type Event struct {
	Seq      int64     `json:"seq"`
	At       time.Time `json:"at"`
	Env      EnvID     `json:"env,omitempty"`
	EnvName  string    `json:"env_name,omitempty"`
	Type     string    `json:"type"` // "state", "revision", "job", "action", "move", "admin", "sweep", "baseline", "tests"
	Actor    string    `json:"actor"`
	State    State     `json:"state,omitempty"`
	Step     Step      `json:"step,omitempty"`
	Reason   Reason    `json:"reason,omitempty"`
	Revision int       `json:"revision,omitempty"`
	Message  string    `json:"message"`
}

// States of a JobRun.
const (
	JobRunning   = "running"
	JobSucceeded = "succeeded"
	JobFailed    = "failed"
	JobTimeout   = "timeout"
	JobCancelled = "cancelled" // an automatic run that gave way; it says nothing about the job
)

type JobRun struct {
	ID         string     `json:"id"`
	Env        EnvID      `json:"env"`
	Component  string     `json:"component"`
	Stage      Stage      `json:"stage"`
	Revision   int        `json:"revision"`
	Commit     Commit     `json:"commit"`
	Digest     Digest     `json:"digest"`
	Actor      string     `json:"actor"`
	State      string     `json:"state"`
	ExitCode   *int       `json:"exit_code,omitempty"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	LogRef     string     `json:"log_ref,omitempty"`    // instance ID for the logs operation
	ReportRef  string     `json:"report_ref,omitempty"` // blob key
	// Automatic: bento started it by itself to check a revision. It gives way to
	// every change of the environment and does not count as use.
	Automatic bool   `json:"automatic,omitempty"`
	Attempt   int    `json:"attempt,omitempty"` // of the Verdict that an automatic run belongs to
	Problem   string `json:"problem,omitempty"` // why there is no exit code
}

// LogInstance is one container start.
type LogInstance struct {
	ID        string     `json:"id"` // container ID, 12 chars
	Env       EnvID      `json:"env"`
	Component string     `json:"component"`
	Revision  int        `json:"revision"`
	Host      HostID     `json:"host"`
	StartedAt time.Time  `json:"started_at"`
	EndedAt   *time.Time `json:"ended_at,omitempty"`
}

type LogLine struct {
	At     time.Time `json:"at"`
	Stream string    `json:"stream"` // "stdout" or "stderr"
	Text   string    `json:"text"`
}
