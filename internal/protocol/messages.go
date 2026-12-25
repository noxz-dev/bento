package protocol

import (
	"regexp"
	"strconv"

	"bento/internal/core"
)

// Methods, by the connection and direction they use.
const (
	// Control to runner, on the control connection.
	MethodApply    = "apply"
	MethodRunJob   = "run_job"
	MethodStop     = "stop"
	MethodRemove   = "remove"
	MethodProjects = "projects"
	MethodUpdate   = "update"
	// MethodPrepare and MethodRemoveVolume are unknown to a runner of the version before.
	MethodPrepare      = "prepare"
	MethodRemoveVolume = "remove_volume"
	// Control to runner, on the data connection.
	MethodLogs       = "logs"
	MethodOpenStream = "open_stream"
	// Unknown to a runner of the version before as well.
	MethodReadVolume  = "read_volume"
	MethodWriteVolume = "write_volume"

	// Runner to control: hello is the first call on both connections.
	MethodHello     = "hello"
	MethodHeartbeat = "heartbeat"
	MethodState     = "state"
	MethodLogChunk  = "log_chunk" // data connection
	// MethodDialShared opens a raw stream to a shared server, on the tunnel connection.
	MethodDialShared = "dial_shared"
)

type Hello struct {
	Info core.HostInfo `json:"info"`
	// Session is drawn once per runner process. It pairs the two connections, so
	// a stream never goes to the data connection of a process that is gone.
	Session string `json:"session"`
}

type Welcome struct {
	Version string `json:"version"`
}

// Update asks a runner to continue as the program that the control service runs,
// which it downloads from ProgramPath.
type Update struct {
	Version string `json:"version"`
	Build   string `json:"build"` // SHA-256
}

type ProjectName struct {
	Project string `json:"project"`
}

// Volume names a volume as the Compose file of its project does.
type Volume struct {
	Project string `json:"project"`
	Volume  string `json:"volume"`
}

type OpenStream struct {
	Env     core.EnvID `json:"env"`
	Service string     `json:"service"`
	Port    int        `json:"port"`
}

// DialShared asks for a server or service that all environments share, on behalf
// of one environment of this host. Name and Port are the ones it has inside. The
// control service decides whether the environment may reach it, and where it is.
type DialShared struct {
	Env  core.EnvID `json:"env"`
	Name string     `json:"name"`
	Port int        `json:"port"`
}

// LogChunk is delivered at least once. From is how many lines of the instance
// came before it, which lets the receiver drop what it has already.
type LogChunk struct {
	From     int64            `json:"from"`
	Instance core.LogInstance `json:"instance"`
	Lines    []core.LogLine   `json:"lines"`
}

// JoinRequest exchanges a one-time token for a host token.
type JoinRequest struct {
	Token string      `json:"token"`
	Host  core.HostID `json:"host,omitempty"` // empty: the one the token names
	// Platform is what the operator expects of the token. The token decides.
	Platform bool `json:"platform,omitempty"`
	// OwnLogin says that the host has a registry login, so none is sent.
	OwnLogin bool `json:"own_registry_login,omitempty"`
	// Renews says that the runner renews its token, so the token may expire.
	Renews bool `json:"renews,omitempty"`
}

// RenewRequest goes to RenewPath with the host token. The first request returns a
// new token. When the runner has stored it, it sends Stored with the new one, and
// the token before stops working. Any other use of the new token has that effect
// too, so a lost request costs nothing.
type RenewRequest struct {
	Stored bool `json:"stored,omitempty"`
}

type RenewResponse struct {
	Token string `json:"token,omitempty"`
}

type JoinResponse struct {
	Host     core.HostID `json:"host"`
	Token    string      `json:"token"`
	Platform bool        `json:"platform,omitempty"`
	HostSettings
}

// HostSettings is what a host has to share with the control process.
type HostSettings struct {
	Prefix         string       `json:"prefix,omitempty"`
	NetworkPool    string       `json:"network_pool,omitempty"`
	SandboxRuntime string       `json:"sandbox_runtime,omitempty"`
	Registry       JoinRegistry `json:"registry,omitzero"`
}

type JoinRegistry struct {
	URL      string `json:"url,omitempty"`
	Insecure bool   `json:"insecure,omitempty"`
	User     string `json:"user,omitempty"`
	Password string `json:"password,omitempty"`
}

// HTTP surface of the control process for runners.
const (
	ConnectPath   = "/runner/v1/connect"
	JoinPath      = "/runner/v1/join"
	RenewPath     = "/runner/v1/renew"
	ProgramPath   = "/runner/v1/program"
	VersionHeader = "X-Bento-Version"
)

const DevVersion = "dev"

var versionRE = regexp.MustCompile(`^v?(\d+)\.(\d+)(?:[.+-].*)?$`)

// CheckVersion accepts a runner of control's own minor version and of the one
// before, so control can be upgraded first.
func CheckVersion(control, runner string) error {
	if control == DevVersion || runner == DevVersion {
		return nil
	}
	c, r := versionRE.FindStringSubmatch(control), versionRE.FindStringSubmatch(runner)
	if c == nil {
		return core.Errorf(core.ReasonInternal, "control has an unreadable version %q", control)
	}
	if r != nil && c[1] == r[1] {
		cm, _ := strconv.Atoi(c[2])
		rm, _ := strconv.Atoi(r[2])
		if rm == cm || rm == cm-1 {
			return nil
		}
	}
	return core.Errorf(core.ReasonConflict, "runner version %q does not fit control version %s; install bento %s.%s on this host", runner, control, c[1], c[2])
}
