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
	// Control to runner, on the data connection.
	MethodLogs       = "logs"
	MethodOpenStream = "open_stream"

	// Runner to control: hello is the first call on both connections.
	MethodHello     = "hello"
	MethodHeartbeat = "heartbeat"
	MethodState     = "state"
	MethodLogChunk  = "log_chunk" // data connection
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

type ProjectName struct {
	Project string `json:"project"`
}

type OpenStream struct {
	Env     core.EnvID `json:"env"`
	Service string     `json:"service"`
	Port    int        `json:"port"`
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
	Host  core.HostID `json:"host"`
	// Platform is the role the host is set up for. It has to be the token's.
	Platform bool `json:"platform,omitempty"`
}

type JoinResponse struct {
	Host  core.HostID `json:"host"`
	Token string      `json:"token"`
}

// HTTP surface of the control process for runners.
const (
	ConnectPath   = "/runner/v1/connect"
	JoinPath      = "/runner/v1/join"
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
