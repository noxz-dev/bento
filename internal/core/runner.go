package core

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"time"
)

// Values are config and secret values for one container start, by service and
// variable name. They travel in memory only and are never logged or stored.
type Values map[string]map[string]Value

// Redacted stands in a text for a sensitive value.
const Redacted = "[redacted]"

type Value struct {
	V         string `json:"v"`
	Sensitive bool   `json:"s,omitempty"`
	// Pieces are the secrets inside V, as plain text, when V also holds other
	// text. A program may print one of them alone.
	Pieces []string `json:"p,omitempty"`
}

func (v Value) String() string {
	if v.Sensitive {
		return Redacted
	}
	return v.V
}
func (v Value) GoString() string { return v.String() }

// Project is a rendered Compose project. Compose holds variable names, no values.
type Project struct {
	Name     string         `json:"name"` // docker compose project name
	Env      EnvID          `json:"env"`  // "" for the platform project
	Revision int            `json:"revision"`
	Compose  []byte         `json:"compose"`
	Services []ProjectEntry `json:"services"`
}

// ProjectEntry is what the runner has to know beside the Compose file.
type ProjectEntry struct {
	Service string  `json:"service"`
	Health  *Health `json:"health,omitempty"` // probed through the gate; nil means running is healthy
	// Precheck runs in a throwaway container before the service is replaced (nginx -t).
	Precheck []string `json:"precheck,omitempty"`
	// ReloadAfter: exec Reload in the running container when one of these was recreated.
	ReloadAfter []string `json:"reload_after,omitempty"`
	Reload      []string `json:"reload,omitempty"`
	// Door is the service of the project that callers reach instead of this one. It
	// holds their requests while this one sleeps.
	Door string `json:"door,omitempty"`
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
	Cancelled  bool      `json:"cancelled,omitempty"` // by CancelJob; then the rest means nothing
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at"`
	Instance   string    `json:"instance"` // log instance
	// Report is the content of /bento/report/* in the job container, at most 4 MiB.
	Report     []byte `json:"report,omitempty"`
	ReportName string `json:"report_name,omitempty"`
}

// How many lines of a log one answer has.
const (
	DefaultLogLines = 200
	MaxLogLines     = 5000
)

type LogQuery struct {
	Env       EnvID     `json:"env"`
	Component string    `json:"component"`
	Instance  string    `json:"instance,omitempty"` // empty: current
	Since     time.Time `json:"since,omitzero"`
	Until     time.Time `json:"until,omitzero"`
	Tail      int       `json:"tail,omitempty"` // default DefaultLogLines, at most MaxLogLines
}

type LogPage struct {
	Instance  LogInstance `json:"instance"`
	Lines     []LogLine   `json:"lines"`
	Truncated bool        `json:"truncated"`
}

// Asleep is the ContainerState.State of a service that its runner stopped
// because nobody used it, until it is healthy again after the next request.
const Asleep = "asleep"

// Values of ContainerState.Health.
const (
	HealthStarting = "starting"
	Healthy        = "healthy"
	Unhealthy      = "unhealthy"
)

type ContainerState struct {
	Service     string    `json:"service"`
	Instance    string    `json:"instance"`
	State       string    `json:"state"` // docker: created, running, exited, restarting, ...; or Asleep
	Health      string    `json:"health"`
	ExitCode    int       `json:"exit_code"`
	Restarts    int       `json:"restarts"`
	MemoryBytes int64     `json:"memory_bytes"`
	CPU         float64   `json:"cpu,omitempty"` // in use lately, 1 is one whole CPU
	Commit      Commit    `json:"commit,omitempty"`
	StartedAt   time.Time `json:"started_at"`
}

type ProjectState struct {
	Name       string           `json:"name"`
	Env        EnvID            `json:"env"`
	Revision   int              `json:"revision"`
	Containers []ContainerState `json:"containers"`
}

// MinDiskFree is the share of a host's disk below which operators are alerted,
// and nothing is downloaded that no environment needs yet.
const MinDiskFree = 0.15

// HostInfo is sent with every heartbeat.
type HostInfo struct {
	ID            HostID `json:"id"`
	Version       string `json:"version"`
	DockerVersion string `json:"docker_version"`
	MemoryTotal   int64  `json:"memory_total"`
	MemoryUsed    int64  `json:"memory_used"`
	// CPUs is how many the host has, and CPUUsed how much of all of them was in use
	// lately, from 0 to 1. Older runners send neither.
	CPUs      int       `json:"cpus,omitempty"`
	CPUUsed   float64   `json:"cpu_used,omitempty"`
	DiskTotal int64     `json:"disk_total"`
	DiskFree  int64     `json:"disk_free"`
	Platform  bool      `json:"platform"` // runs on the server of the shared servers and the control process
	StartedAt time.Time `json:"started_at"`
	// Build is the SHA-256 of the runner's program and Arch what it was built for,
	// such as linux/amd64.
	Build string `json:"build,omitempty"`
	Arch  string `json:"arch,omitempty"`
	// SelfUpdate: the runner can continue as the program of the control service.
	SelfUpdate bool `json:"self_update,omitempty"`
	// Sleeps: the runner stops a service that nobody uses, and wakes it.
	Sleeps bool `json:"sleeps,omitempty"`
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
}

type FetchRequest struct {
	Images []string `json:"images"` // in the order in which they are needed
	// Keep: these are all the images that the host keeps although nothing uses
	// them. The list replaces the one before.
	Keep bool `json:"keep,omitempty"`
}

// Runner is the control side of one connected host. Every call is idempotent.
type Runner interface {
	Apply(ctx context.Context, req ApplyRequest) (ApplyResult, error)
	RunJob(ctx context.Context, req JobRequest) (JobResult, error)
	// CancelJob ends a run and returns when nothing of it is left. A run that the
	// host does not know cannot start there any more.
	CancelJob(ctx context.Context, project, run string) error
	Stop(ctx context.Context, project string) error
	Remove(ctx context.Context, project string) error // containers, networks, volumes, local files
	Projects(ctx context.Context) ([]ProjectState, error)
	Logs(ctx context.Context, q LogQuery) (LogPage, error)
	OpenStream(ctx context.Context, env EnvID, service string, port int) (net.Conn, error)

	// Fetch pulls images before something needs them. It touches no project and
	// waits for none.
	Fetch(ctx context.Context, req FetchRequest) error
	// Prepare stores a project and fetches its images, so that an Apply is quick.
	// From then on the host reports the project.
	Prepare(ctx context.Context, p Project) error
	// ReadVolume writes a volume of a project that is stopped to w, as a tar
	// archive that only WriteVolume has to understand. Without an error the archive is
	// complete. ReasonNotFound: there is no such volume.
	ReadVolume(ctx context.Context, project, volume string, w io.Writer) error
	// WriteVolume replaces a volume by an archive. The containers that use it are
	// removed. When r fails, no volume is left.
	WriteVolume(ctx context.Context, project, volume string, r io.Reader) error
	// RemoveVolume removes a volume and the containers that use it.
	RemoveVolume(ctx context.Context, project, volume string) error
}

// Unsupported reports whether a runner is too old to know a method.
func Unsupported(err error) bool {
	e, ok := errors.AsType[*Error](err)
	return ok && e.Reason == ReasonInvalidRequest && strings.HasPrefix(e.Message, "unknown method")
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
