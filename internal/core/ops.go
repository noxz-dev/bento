package core

import (
	"context"
	"time"
)

// Operations is the one set of operations behind the HTTP API, CLI, MCP server,
// dashboard and intake. control.Service implements it in process; client.Client
// implements it over HTTP (and ignores actor, which the token decides).
type Operations interface {
	Create(ctx context.Context, actor Identity, req CreateRequest) (ChangeResult, error)
	Update(ctx context.Context, actor Identity, env string, req UpdateRequest) (ChangeResult, error)
	List(ctx context.Context, actor Identity) ([]Summary, error)
	Describe(ctx context.Context, actor Identity, env string) (Status, error)
	// Wait blocks until the environment is settled at the wanted commits, or timeout.
	// A timeout returns the current status and Done=false, not an error.
	Wait(ctx context.Context, actor Identity, env string, req WaitRequest) (WaitResult, error)
	Events(ctx context.Context, actor Identity, env string, afterSeq int64) (<-chan Event, error) // env "" for all; replays, then follows until ctx ends
	Timeline(ctx context.Context, actor Identity, f AuditFilter) ([]Event, error)
	Revisions(ctx context.Context, actor Identity, env string) ([]Revision, error)
	Logs(ctx context.Context, actor Identity, env string, q LogsRequest) (LogPage, error)
	LogInstances(ctx context.Context, actor Identity, env, component string) ([]LogInstance, error)

	RunJob(ctx context.Context, actor Identity, env string, req RunJobRequest) (JobRun, error) // returns at start
	JobRun(ctx context.Context, actor Identity, env, id string) (JobRun, error)
	JobRuns(ctx context.Context, actor Identity, env string) ([]JobRun, error)
	JobReport(ctx context.Context, actor Identity, env, id string) (name string, content []byte, err error)
	// JobTests returns the report of a run case by case, next to main and to the
	// other run of its verdict.
	JobTests(ctx context.Context, actor Identity, env, id string) (JobTests, error)
	// ReportFile returns one file of a report that holds several, by its name in the
	// Verdict. A program of a branch wrote it.
	ReportFile(ctx context.Context, actor Identity, env, id, file string) ([]byte, error)
	// Retest forgets the verdict on the newest revision and runs its test jobs
	// again. It returns at once; the verdict is a part of the status.
	Retest(ctx context.Context, actor Identity, env string) (Verdict, error)

	Redeploy(ctx context.Context, actor Identity, env string, req RedeployRequest) (ChangeResult, error)
	Refresh(ctx context.Context, actor Identity, env string, dryRun bool) (ChangeResult, error)
	Rollback(ctx context.Context, actor Identity, env string, revision int, req ConfirmRequest) (ChangeResult, error)
	Stop(ctx context.Context, actor Identity, env string, dryRun bool) (ChangeResult, error)
	Start(ctx context.Context, actor Identity, env string, dryRun bool) (ChangeResult, error)
	// ResetData replaces the data by what the environment started with, by other
	// saved data, or by nothing.
	ResetData(ctx context.Context, actor Identity, env string, req ResetRequest) (ChangeResult, error)
	// SaveData copies the data of an environment under a name, for others to start
	// from. Its services stop meanwhile.
	SaveData(ctx context.Context, actor Identity, env string, req SaveDataRequest) (ChangeResult, error)
	SavedData(ctx context.Context, actor Identity) ([]SavedDataView, error)
	// DeleteSavedData leaves the environments that started from it as they are;
	// their next reset brings empty databases.
	DeleteSavedData(ctx context.Context, actor Identity, name string) error
	// Move brings a running environment to another host, with its data. Its
	// services pause meanwhile.
	Move(ctx context.Context, actor Identity, env string, req MoveRequest) (ChangeResult, error)
	Extend(ctx context.Context, actor Identity, env string, by Duration, dryRun bool) (ChangeResult, error)
	Destroy(ctx context.Context, actor Identity, env string, req ConfirmRequest) (ChangeResult, error)
	// PullRequests lists the open pull requests of the catalog's repositories, as
	// the intake read them last, with the environment each one is in.
	PullRequests(ctx context.Context, actor Identity) (PullRequestsView, error)
	// JoinPullRequest confirms a suggested join or a click in the dashboard.
	JoinPullRequest(ctx context.Context, actor Identity, env string, key PRKey, dryRun bool) (ChangeResult, error)
	// LeavePullRequest takes one out again. Its tag and the comments so far count
	// no longer, as after a destroy.
	LeavePullRequest(ctx context.Context, actor Identity, env string, key PRKey, dryRun bool) (ChangeResult, error)

	// CommentOnPreview writes what a reviewer says about a page of an environment
	// to one of its pull requests.
	CommentOnPreview(ctx context.Context, actor Identity, env string, c PreviewComment) (PreviewCommentResult, error)

	Catalog(ctx context.Context, actor Identity) (CatalogView, error)
	Capacity(ctx context.Context, actor Identity) (CapacityView, error)

	// Admin only.
	DrainHost(ctx context.Context, actor Identity, host HostID, drain bool) error
	RemoveHost(ctx context.Context, actor Identity, host HostID) error
	SetSecret(ctx context.Context, actor Identity, name string, req SecretRequest) error
	Secrets(ctx context.Context, actor Identity) ([]SecretInfo, error)
	DeleteSecret(ctx context.Context, actor Identity, name string) error
	Tokens(ctx context.Context, actor Identity) ([]Token, error)
	// CreateToken: persons may create agent tokens for themselves; everything else is admin only.
	CreateToken(ctx context.Context, actor Identity, req TokenRequest) (TokenResponse, error)
	DeleteToken(ctx context.Context, actor Identity, id string) error
	AllowEgress(ctx context.Context, actor Identity, req EgressRequest) error
	RefusedEgress(ctx context.Context, actor Identity) ([]RefusedCall, error)
	ConfirmSweep(ctx context.Context, actor Identity) (SweepReport, error)
	VerifyBaseline(ctx context.Context, actor Identity) error // start the check now

	// Admin only: how this installation is doing, and its upkeep.
	System(ctx context.Context, actor Identity) (SystemView, error)
	// UpdateHost lets a runner continue as the program of the control service. It
	// returns when the runner has the program and is about to restart.
	UpdateHost(ctx context.Context, actor Identity, host HostID) error
	Snapshot(ctx context.Context, actor Identity) error // save the database now

	// People who may use Bento. Admin only, except SignOutUser for oneself.
	Users(ctx context.Context, actor Identity) (UsersView, error)
	InviteUser(ctx context.Context, actor Identity, req InviteRequest) (Invitation, error)
	UserLink(ctx context.Context, actor Identity, id string) (Invitation, error) // a new link to choose a password
	ChangeUser(ctx context.Context, actor Identity, id string, patch UserPatch) (UserInfo, error)
	RemoveUser(ctx context.Context, actor Identity, id string) error
	SignOutUser(ctx context.Context, actor Identity, id string) error
	SetAccess(ctx context.Context, actor Identity, req AccessRequest) error
}

type CreateRequest struct {
	Name         string              `json:"name,omitempty"`
	Overrides    map[string]Override `json:"overrides"`              // key component; ref or commit
	Repositories map[RepoName]string `json:"repositories,omitempty"` // repository -> branch, covers all its components
	// PullRequests become members, at most one of each repository. The environment
	// follows them and ends with the last one, unless a branch or a lifetime keeps it.
	PullRequests []PRKey         `json:"pull_requests,omitempty"`
	Dependencies map[string]Mode `json:"dependencies,omitempty"`
	Policy       *PolicyPatch    `json:"policy,omitempty"`
	Lifetime     Duration        `json:"lifetime,omitempty"`
	// Data is the name of saved data that a new environment starts with.
	Data    string `json:"data,omitempty"`
	Confirm bool   `json:"confirm,omitempty"` // needed when a mode of an existing environment changes
	DryRun  bool   `json:"dry_run,omitempty"`
	// Join adds to an existing environment instead of requiring equal content (bento up <name>).
	Join bool `json:"join,omitempty"`
}

type PolicyPatch struct {
	AutoUpdate       *bool     `json:"auto_update,omitempty"`
	IdleStopAfter    *Duration `json:"idle_stop_after,omitempty"`
	OnSchemaConflict *string   `json:"on_schema_conflict,omitempty"`
	SeedSet          *string   `json:"seed,omitempty"`
}

type UpdateRequest struct {
	Set          map[string]Override `json:"set,omitempty"`
	Repositories map[RepoName]string `json:"repositories,omitempty"`
	Remove       []string            `json:"remove,omitempty"` // components
	Dependencies map[string]Mode     `json:"dependencies,omitempty"`
	Policy       *PolicyPatch        `json:"policy,omitempty"`
	Confirm      bool                `json:"confirm,omitempty"` // needed when a mode changes
	DryRun       bool                `json:"dry_run,omitempty"`
}

type RedeployRequest struct {
	Component       string `json:"component,omitempty"` // empty: all
	RefreshBaseline bool   `json:"refresh_baseline,omitempty"`
	SkipJobWait     bool   `json:"skip_job_wait,omitempty"`
	DryRun          bool   `json:"dry_run,omitempty"`
}

type ConfirmRequest struct {
	Confirm bool `json:"confirm,omitempty"`
	DryRun  bool `json:"dry_run,omitempty"`
}

type WaitRequest struct {
	Commits map[RepoName]Commit `json:"commits,omitempty"` // prefix match, at least 7 characters
	Timeout Duration            `json:"timeout,omitempty"`
}

type WaitResult struct {
	Done   bool   `json:"done"`
	Status Status `json:"status"`
}

type LogsRequest struct {
	Component string    `json:"component"`
	Instance  string    `json:"instance,omitempty"`
	Revision  int       `json:"revision,omitempty"`
	Since     time.Time `json:"since,omitzero"`
	Until     time.Time `json:"until,omitzero"`
	Tail      int       `json:"tail,omitempty"`
}

type RunJobRequest struct {
	Component string            `json:"component"`
	Commit    Commit            `json:"commit,omitempty"` // image override, same registry image
	Params    map[string]string `json:"params,omitempty"` // BENTO_PARAM_<NAME>
}

type AuditFilter struct {
	Env    string `json:"env,omitempty"`
	Actor  string `json:"actor,omitempty"`
	Type   string `json:"type,omitempty"`
	Before int64  `json:"before,omitempty"`
	Limit  int    `json:"limit,omitempty"`
}

type PlanAction struct {
	Step        Step   `json:"step"`
	Component   string `json:"component,omitempty"`
	Description string `json:"description"`
	Destructive bool   `json:"destructive,omitempty"`
}

type Plan struct {
	Actions     []PlanAction `json:"actions"`
	Recreates   []string     `json:"recreates"`
	Destructive bool         `json:"destructive"`
	DataEffect  string       `json:"data_effect,omitempty"` // what is lost, in words
	MemoryBytes int64        `json:"memory_bytes"`          // reservation after the change
	Notes       []string     `json:"notes,omitempty"`       // writable root, capabilities, public paths, egress, limits
	Problems    []Problem    `json:"problems,omitempty"`    // would stop the plan
}

type ChangeResult struct {
	Name     string `json:"name"`
	ID       EnvID  `json:"id,omitempty"`
	Revision int    `json:"revision,omitempty"`
	Changed  bool   `json:"changed"`
	DryRun   bool   `json:"dry_run,omitempty"`
	Plan     Plan   `json:"plan"`
	// Others are the people besides the caller whose work is in the environment.
	Others []Identity `json:"others,omitempty"`
}

type Summary struct {
	ID       EnvID             `json:"id"`
	Name     string            `json:"name"`
	State    State             `json:"state"`
	Creator  Identity          `json:"creator"`
	Role     Role              `json:"role"` // of the caller
	Mine     bool              `json:"mine"` // the caller created it or has work in it
	Host     HostID            `json:"host,omitempty"`
	MoveTo   HostID            `json:"move_to,omitempty"` // the host it is on its way to
	Reserved int64             `json:"reserved_bytes"`
	Revision int               `json:"revision"`
	Branches map[string]string `json:"branches"` // overridden component -> ref
	URLs     map[string]string `json:"urls"`     // expose name -> URL
	Problem  *Problem          `json:"problem,omitempty"`
	Behind   []string          `json:"behind,omitempty"`
	// OldCatalog are components that the central catalog describes differently by
	// now. A refresh takes the present description over.
	OldCatalog []string   `json:"old_catalog,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	LastUsed   time.Time  `json:"last_used"`
	Asleep     bool       `json:"asleep,omitempty"` // stopped because nobody used it; a visit starts it
	// TestState is the state of the Verdict on the newest revision, in a list only.
	// A Status has the whole verdict.
	TestState string `json:"test_state,omitempty"`
}

// PullRequestsView is what the intake read last. It asks the Git host nothing.
type PullRequestsView struct {
	PullRequests []PullRequestView `json:"pull_requests"` // newest first
	// ReadAt is the oldest of the last reads. It is missing before the first one.
	ReadAt time.Time `json:"read_at,omitzero"`
	// Unread are repositories that could not be read, or not yet. What is listed of
	// them is from an earlier read.
	Unread []RepoName `json:"unread,omitempty"`
}

type PullRequestView struct {
	PRKey
	Title      string    `json:"title"`
	Branch     string    `json:"branch"`
	Target     string    `json:"target"`
	Head       Commit    `json:"head"`
	Draft      bool      `json:"draft,omitempty"`
	Author     Identity  `json:"author"`
	Mine       bool      `json:"mine"`
	URL        string    `json:"url,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	Components []string  `json:"components"` // of its repository, by the central catalog
	// Build is "ready" when every image of the head is known, and "failed" when the
	// pipeline said so. Empty: Bento does not know, because nothing asked yet.
	Build       string            `json:"build,omitempty"`
	Environment *PullRequestPlace `json:"environment,omitempty"` // it is in now
	Asks        string            `json:"asks,omitempty"`        // environment that the title asks for
	Dismissed   bool              `json:"dismissed,omitempty"`   // taken out, or its environment was destroyed
}

type PullRequestPlace struct {
	Name     string   `json:"name"`
	State    State    `json:"state"`
	Role     Role     `json:"role"` // of the caller
	JoinedBy JoinedBy `json:"joined_by,omitempty"`
}

type ComponentStatus struct {
	State    string           `json:"state"` // pending, waiting_image, starting, healthy, unhealthy, restarting, exited, asleep, succeeded, failed, stopped
	Kind     Kind             `json:"kind"`
	Stage    Stage            `json:"stage,omitempty"` // of a job
	Commit   Commit           `json:"commit"`
	Ref      string           `json:"ref,omitempty"`
	Source   string           `json:"source"`
	Override bool             `json:"override"`
	Pinned   bool             `json:"pinned,omitempty"`
	Behind   int              `json:"behind,omitempty"`
	Origin   DescriptorOrigin `json:"descriptor_origin,omitempty"`
	ExitCode *int             `json:"exit_code,omitempty"`
	Restarts int              `json:"restarts,omitempty"`
	Memory   int64            `json:"memory_bytes,omitempty"`
	Reserve  int64            `json:"reserve_bytes,omitempty"`
	Limit    int64            `json:"limit_bytes,omitempty"`
	Instance string           `json:"instance,omitempty"`
}

type Login struct {
	Username  string     `json:"username,omitempty"`
	Password  string     `json:"password,omitempty"`
	Token     string     `json:"token,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// Status is the full answer of describe; the top-level fields match the
// failed-environment example of the design.
type Status struct {
	Summary
	Goal          Goal                       `json:"goal"` // differs from the state until the change is done
	Step          Step                       `json:"step,omitempty"`
	Reason        Reason                     `json:"reason,omitempty"`
	Message       string                     `json:"message,omitempty"`
	Output        string                     `json:"output,omitempty"` // see Error.Output
	Hint          string                     `json:"hint,omitempty"`
	NextActions   []Action                   `json:"next_actions,omitempty"`
	Components    map[string]ComponentStatus `json:"components"`
	Dependencies  map[string]Mode            `json:"dependencies"`
	Applied       int                        `json:"applied_revision"`
	QueuePosition int                        `json:"queue_position,omitempty"`
	WaitingFor    []string                   `json:"waiting_for,omitempty"` // images not in the registry yet
	Members       []Member                   `json:"members"`
	Policy        Policy                     `json:"policy"`
	Baseline      Baseline                   `json:"baseline"`
	Logs          string                     `json:"logs,omitempty"`
	PreviousLogs  string                     `json:"previous_logs,omitempty"`
	Login         *Login                     `json:"login,omitempty"` // for those who may change it
	DataBytes     map[string]int64           `json:"data_bytes,omitempty"`
	Data          string                     `json:"data,omitempty"` // saved data that a reset loads
	// Tests is what the test jobs say about the newest revision; nil when none
	// checks this environment.
	Tests *Verdict `json:"tests,omitempty"`
}

type CatalogView struct {
	Components   map[string]Descriptor `json:"components"`
	Dependencies map[string]Dependency `json:"dependencies"`
	Limits       map[string]Limit      `json:"limits"` // effective, per component
	BaseDomain   string                `json:"base_domain"`
	// Incomplete says why components described in .bento folders are missing.
	Incomplete string `json:"incomplete,omitempty"`
}

type Limit struct {
	Reserve int64   `json:"reserve_bytes"`
	Memory  int64   `json:"memory_bytes"`
	CPUs    float64 `json:"cpus"`
}

type HostView struct {
	Host
	Capacity     int64    `json:"capacity_bytes"` // after reserves
	Reserved     int64    `json:"reserved_bytes"`
	Limits       int64    `json:"limit_bytes"`
	Environments []string `json:"environments"`
	// HotSince is when it became short of memory or CPU, whatever is reserved.
	HotSince *time.Time `json:"hot_since,omitempty"`
}

// MoveRequest names the host to go to. Without one Bento picks the host with the
// most room.
type MoveRequest struct {
	Host   HostID `json:"host,omitempty"`
	DryRun bool   `json:"dry_run,omitempty"`
}

type ComponentUse struct {
	Limit
	Containers int   `json:"containers"`
	UsedMax    int64 `json:"used_max_bytes"`
	UsedAvg    int64 `json:"used_avg_bytes"`
	// Learned is the reserve that the use of the last days asks for; 0 while too
	// little was measured.
	Learned int64 `json:"learned_bytes,omitempty"`
	// CountsLearned: placement counts Learned and not Reserve, which nobody chose for this component.
	CountsLearned bool `json:"counts_learned,omitempty"`
	// Suggested is set for a reserve from the config that is far from Learned.
	Suggested int64 `json:"suggested_reserve_bytes,omitempty"`
}

type CapacityView struct {
	Hosts        []HostView              `json:"hosts"`
	Queue        []Summary               `json:"queue"` // in order
	Components   map[string]ComponentUse `json:"components"`
	Shared       map[string]SharedHealth `json:"shared"` // servers and shared services
	MaxEnvs      int                     `json:"max_environments"`
	LastSnapshot *time.Time              `json:"last_snapshot,omitempty"`
	Moves        []Event                 `json:"moves"`    // which environments changed their host and why, the newest first
	Balances     bool                    `json:"balances"` // Bento moves environments away from hosts that are short of memory or CPU
}

type SharedHealth struct {
	OK      bool      `json:"ok"`
	Message string    `json:"message,omitempty"`
	At      time.Time `json:"at"`
}

type SecretRequest struct {
	Value  string   `json:"value,omitempty"` // empty: a secret that exists keeps its value
	Grants []string `json:"grants"`
}

type TokenRequest struct {
	Kind        IdentityKind `json:"kind"` // agent, pipeline, runner
	ID          string       `json:"id"`
	Responsible string       `json:"responsible,omitempty"`
	TTL         Duration     `json:"ttl,omitempty"`
	Platform    bool         `json:"platform,omitempty"` // kind runner: the host also runs the shared servers
}

type TokenResponse struct {
	Token string `json:"token"` // shown once
	Info  Token  `json:"info"`
}

type EgressRequest struct {
	Component string `json:"component"` // "*" for every component
	Host      string `json:"host"`
	Port      int    `json:"port,omitempty"`
	Private   bool   `json:"private,omitempty"` // also allow private addresses
	Remove    bool   `json:"remove,omitempty"`
}

type RefusedCall struct {
	Env   string    `json:"env"`
	Host  string    `json:"host"`
	Port  int       `json:"port"`
	Count int       `json:"count"`
	Last  time.Time `json:"last"`
}

type SweepReport struct {
	At         time.Time `json:"at"`
	Orphans    []string  `json:"orphans"`
	Removed    []string  `json:"removed"`
	ReportOnly bool      `json:"report_only"`
	Halted     bool      `json:"halted"` // too many at once; needs ConfirmSweep
}
