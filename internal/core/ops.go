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

	Redeploy(ctx context.Context, actor Identity, env string, req RedeployRequest) (ChangeResult, error)
	Refresh(ctx context.Context, actor Identity, env string, dryRun bool) (ChangeResult, error)
	Rollback(ctx context.Context, actor Identity, env string, revision int, req ConfirmRequest) (ChangeResult, error)
	Stop(ctx context.Context, actor Identity, env string, dryRun bool) (ChangeResult, error)
	Start(ctx context.Context, actor Identity, env string, dryRun bool) (ChangeResult, error)
	ResetData(ctx context.Context, actor Identity, env string, req ConfirmRequest) (ChangeResult, error)
	Extend(ctx context.Context, actor Identity, env string, by Duration, dryRun bool) (ChangeResult, error)
	SetOwners(ctx context.Context, actor Identity, env string, owners []Identity, dryRun bool) (ChangeResult, error)
	Destroy(ctx context.Context, actor Identity, env string, req ConfirmRequest) (ChangeResult, error)
	// JoinPullRequest confirms a suggested join or a click in the dashboard.
	JoinPullRequest(ctx context.Context, actor Identity, env string, key PRKey, dryRun bool) (ChangeResult, error)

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
	Dependencies map[string]Mode     `json:"dependencies,omitempty"`
	Policy       *PolicyPatch        `json:"policy,omitempty"`
	Lifetime     Duration            `json:"lifetime,omitempty"`
	DryRun       bool                `json:"dry_run,omitempty"`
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

// ---- plans ------------------------------------------------------------------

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
}

// ---- views ------------------------------------------------------------------

type Summary struct {
	ID       EnvID             `json:"id"`
	Name     string            `json:"name"`
	State    State             `json:"state"`
	Owner    Identity          `json:"owner"`
	Role     Role              `json:"role"` // of the caller
	Host     HostID            `json:"host,omitempty"`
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
}

type ComponentStatus struct {
	State    string           `json:"state"` // pending, waiting_image, starting, healthy, unhealthy, restarting, exited, succeeded, failed, stopped
	Kind     Kind             `json:"kind"`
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
	Owners        []Identity                 `json:"owners"`
	Policy        Policy                     `json:"policy"`
	Baseline      Baseline                   `json:"baseline"`
	Logs          string                     `json:"logs,omitempty"`
	PreviousLogs  string                     `json:"previous_logs,omitempty"`
	Login         *Login                     `json:"login,omitempty"` // owners and members only
	DataBytes     map[string]int64           `json:"data_bytes,omitempty"`
}

type CatalogView struct {
	Components   map[string]Descriptor `json:"components"`
	Dependencies map[string]Dependency `json:"dependencies"`
	Limits       map[string]Limit      `json:"limits"` // effective, per component
	BaseDomain   string                `json:"base_domain"`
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
}

type ComponentUse struct {
	Limit
	Containers int   `json:"containers"`
	UsedMax    int64 `json:"used_max_bytes"`
	UsedAvg    int64 `json:"used_avg_bytes"`
}

type CapacityView struct {
	Hosts        []HostView              `json:"hosts"`
	Queue        []Summary               `json:"queue"` // in order
	Components   map[string]ComponentUse `json:"components"`
	Shared       map[string]SharedHealth `json:"shared"` // servers and shared services
	MaxEnvs      int                     `json:"max_environments"`
	LastSnapshot *time.Time              `json:"last_snapshot,omitempty"`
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
