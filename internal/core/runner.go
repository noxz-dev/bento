package core

import (
	"context"
	"net"
	"time"
)

// Values are config and secret values for one container start, by service and
// variable name. They travel in memory only and are never logged or stored.
type Values map[string]map[string]Value

type Value struct {
	V         string `json:"v"`
	Sensitive bool   `json:"s,omitempty"`
	// Pieces are the secrets inside V, as plain text, when V also holds other
	// text. A program may print one of them alone.
	Pieces []string `json:"p,omitempty"`
}

func (v Value) String() string {
	if v.Sensitive {
		return "[redacted]"
	}
	return v.V
}
func (v Value) GoString() string { return v.String() }

// Project is a rendered Compose project. Compose holds variable names, no values.
type Project struct {
	Name     string         `json:"name"` // docker compose project name
	Env      EnvID          `json:"env"`  // "" for the platform project
	EnvName  string         `json:"env_name"`
	Revision int            `json:"revision"`
	Compose  []byte         `json:"compose"`
	Services []ProjectEntry `json:"services"`
}

// ProjectEntry is what the runner has to know beside the Compose file.
type ProjectEntry struct {
	Service string  `json:"service"`
	Kind    Kind    `json:"kind"`
	Commit  Commit  `json:"commit,omitempty"`
	Health  *Health `json:"health,omitempty"` // probed through the gate; nil means running is healthy
	// Precheck runs in a throwaway container before the service is replaced (nginx -t).
	Precheck []string `json:"precheck,omitempty"`
	// ReloadAfter: exec Reload in the running container when one of these was recreated.
	ReloadAfter []string `json:"reload_after,omitempty"`
	Reload      []string `json:"reload,omitempty"`
}

type ApplyRequest struct {
	Project Project `json:"project"`
	// Services limits the apply (gate and dedicated servers before migrate). Empty
	// means every service, and removes containers that are no longer in the project.
	Services []string `json:"services,omitempty"`
	Values   Values   `json:"values"`
	// Recreate forces new containers for these services even without a difference.
	Recreate []string `json:"recreate,omitempty"`
}

type ApplyResult struct {
	Recreated []string `json:"recreated"`
}

type JobRequest struct {
	RunID     string   `json:"run_id"` // repeating a RunID attaches to the run or returns its result
	Project   Project  `json:"project"`
	Component string   `json:"component"`
	Values    Values   `json:"values"`
	Timeout   Duration `json:"timeout"`
}

type JobResult struct {
	ExitCode   int       `json:"exit_code"`
	TimedOut   bool      `json:"timed_out,omitempty"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at"`
	Instance   string    `json:"instance"` // log instance
	// Report is the content of /bento/report/* in the job container, at most 4 MiB.
	Report     []byte `json:"report,omitempty"`
	ReportName string `json:"report_name,omitempty"`
}

type LogQuery struct {
	Env       EnvID     `json:"env"`
	Component string    `json:"component"`
	Instance  string    `json:"instance,omitempty"` // empty: current
	Revision  int       `json:"revision,omitempty"`
	Since     time.Time `json:"since,omitzero"`
	Until     time.Time `json:"until,omitzero"`
	Tail      int       `json:"tail,omitempty"` // default 200, at most 5000
}

type LogPage struct {
	Instance  LogInstance `json:"instance"`
	Lines     []LogLine   `json:"lines"`
	Truncated bool        `json:"truncated"`
}

type ContainerState struct {
	Service     string    `json:"service"`
	Instance    string    `json:"instance"`
	State       string    `json:"state"`  // docker: created, running, exited, restarting, ...
	Health      string    `json:"health"` // "starting", "healthy", "unhealthy"
	ExitCode    int       `json:"exit_code"`
	Restarts    int       `json:"restarts"`
	MemoryBytes int64     `json:"memory_bytes"`
	Commit      Commit    `json:"commit,omitempty"`
	StartedAt   time.Time `json:"started_at"`
}

type ProjectState struct {
	Name       string           `json:"name"`
	Env        EnvID            `json:"env"`
	Revision   int              `json:"revision"`
	Containers []ContainerState `json:"containers"`
}

// HostInfo is sent with every heartbeat.
type HostInfo struct {
	ID            HostID    `json:"id"`
	Version       string    `json:"version"`
	DockerVersion string    `json:"docker_version"`
	MemoryTotal   int64     `json:"memory_total"`
	MemoryUsed    int64     `json:"memory_used"`
	DiskTotal     int64     `json:"disk_total"`
	DiskFree      int64     `json:"disk_free"`
	Platform      bool      `json:"platform"` // runs on the server of the shared servers and the control process
	StartedAt     time.Time `json:"started_at"`
	// Build is the SHA-256 of the runner's program and Arch what it was built for,
	// such as linux/amd64. Older runners send neither.
	Build string `json:"build,omitempty"`
	Arch  string `json:"arch,omitempty"`
	// SelfUpdate: the runner can continue as the program of the control service.
	SelfUpdate bool `json:"self_update,omitempty"`
	// UpdateProblem is why the runner went back to its installed program.
	UpdateProblem string `json:"update_problem,omitempty"`
}

type StateReport struct {
	Host     HostID         `json:"host"`
	Projects []ProjectState `json:"projects"` // every project of this installation on the host
}

// Host is the control service's view of a runner, stored so it survives a restart.
type Host struct {
	HostInfo
	Draining      bool      `json:"draining"`
	Connected     bool      `json:"connected"`
	LastHeartbeat time.Time `json:"last_heartbeat"`
	JoinedAt      time.Time `json:"joined_at"`
}

// Runner is the control side of one connected host. Every call is idempotent.
type Runner interface {
	Apply(ctx context.Context, req ApplyRequest) (ApplyResult, error)
	RunJob(ctx context.Context, req JobRequest) (JobResult, error)
	Stop(ctx context.Context, project string) error
	Remove(ctx context.Context, project string) error // containers, networks, volumes, local files
	Projects(ctx context.Context) ([]ProjectState, error)
	Logs(ctx context.Context, q LogQuery) (LogPage, error)
	OpenStream(ctx context.Context, env EnvID, service string, port int) (net.Conn, error)
}

// RunnerPool hands out connected runners.
type RunnerPool interface {
	Runner(id HostID) (Runner, bool)
	// Observed is the newest report for an environment, from the host given.
	Observed(host HostID, env EnvID) (ProjectState, bool)
}

// RunnerEvents is what the pool reports to the control service.
type RunnerEvents interface {
	HostConnected(HostInfo)
	HostHeartbeat(HostInfo)
	HostDisconnected(HostID)
	StateReported(StateReport)
	// LogChunk archives captured, already redacted lines.
	LogChunk(ctx context.Context, host HostID, inst LogInstance, lines []LogLine) error
}
