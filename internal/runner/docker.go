package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

// Command is one call of the docker command line.
type Command struct {
	Args   []string
	Env    []string // added to the environment; holds values, so it is never logged
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer // nil keeps the end of it in the error
}

// Docker runs the docker command line. Tests replace it.
type Docker interface {
	// Run waits for the command. A non-zero exit is an *ExitError. When ctx
	// ends the command is stopped.
	Run(ctx context.Context, c Command) error
}

type ExitError struct {
	Code   int
	Stderr string
}

func (e *ExitError) Error() string {
	if e.Stderr == "" {
		return fmt.Sprintf("docker exited with code %d", e.Code)
	}
	return e.Stderr
}

// CLI is the installed docker command.
type CLI struct{}

// passedOn are the variables docker needs. Everything else of the runner's own
// environment stays out of the processes it starts.
var passedOn = []string{"PATH", "HOME", "TMPDIR", "DOCKER_HOST", "DOCKER_CONFIG", "DOCKER_CONTEXT", "DOCKER_CERT_PATH", "DOCKER_TLS_VERIFY", "SSH_AUTH_SOCK", "XDG_RUNTIME_DIR"}

func (CLI) Run(ctx context.Context, c Command) error {
	cmd := exec.CommandContext(ctx, "docker", c.Args...)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	cmd.Env = make([]string, 0, len(passedOn)+len(c.Env))
	for _, name := range passedOn {
		if v, ok := os.LookupEnv(name); ok {
			cmd.Env = append(cmd.Env, name+"="+v)
		}
	}
	cmd.Env = append(cmd.Env, c.Env...) // the last value of a name wins
	cmd.Stdin, cmd.Stdout, cmd.Stderr = c.Stdin, c.Stdout, c.Stderr
	var tail *tailBuffer
	if c.Stderr == nil {
		tail = &tailBuffer{max: 16 << 10}
		cmd.Stderr = tail
	}
	err := cmd.Run()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		e := &ExitError{Code: exit.ExitCode()}
		if tail != nil {
			e.Stderr = strings.TrimSpace(tail.b.String())
		}
		return e
	}
	return err
}

type tailBuffer struct {
	b   bytes.Buffer
	max int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.b.Write(p[max(0, len(p)-t.max):])
	if over := t.b.Len() - t.max; over > 0 {
		t.b.Next(over)
	}
	return len(p), nil
}

var missingRE = regexp.MustCompile(`(?i)no such (container|image|volume|network|object)|not found`)

// missing reports whether docker said that the object does not exist. A daemon
// that is away says "no such file", about its socket.
func missing(err error) bool {
	e, ok := errors.AsType[*ExitError](err)
	return ok && missingRE.MatchString(e.Stderr)
}

// output runs a docker command and returns what it printed.
func output(ctx context.Context, d Docker, args ...string) (string, error) {
	var out bytes.Buffer
	err := d.Run(ctx, Command{Args: args, Stdout: &out})
	return strings.TrimSpace(out.String()), err
}

// container is the part of `docker inspect` the runner reads.
type container struct {
	ID           string `json:"Id"`
	Name         string
	Image        string // image ID
	RestartCount int
	State        struct {
		Status     string
		Running    bool
		Restarting bool
		ExitCode   int
		StartedAt  time.Time
		FinishedAt time.Time
		Health     *struct{ Status string }
	}
	Config struct {
		Env    []string
		Labels map[string]string
	}
	Mounts          []struct{ Type, Name, Destination string }
	NetworkSettings struct {
		Ports    map[string][]struct{ HostIp, HostPort string }
		Networks map[string]struct{ NetworkID string }
	}
}

const (
	labelPrefix    = "bento.prefix"
	labelHost      = "bento.host" // the runner that applied it; several can share one daemon
	labelEnv       = "bento.env"
	labelComponent = "bento.component"
	labelCommit    = "bento.commit"
	labelRun       = "bento.run"      // job containers: JobRequest.RunID
	labelTimeout   = "bento.timeout"  // job containers: seconds
	labelRevision  = "bento.revision" // job containers only; on a service it would recreate it with each revision
	labelHelper    = "bento.helper"   // throwaway containers, which are not reported

	labelProject = "com.docker.compose.project"
	labelService = "com.docker.compose.service"
	labelNetwork = "com.docker.compose.network"
	labelVolume  = "com.docker.compose.volume"
	labelHash    = "com.docker.compose.config-hash"
	labelOneoff  = "com.docker.compose.oneoff"
	labelImage   = "com.docker.compose.image"
)

func (c container) label(name string) string { return c.Config.Labels[name] }
func (c container) short() string            { return shortID(c.ID) }

// job and helper tell apart what the runner starts itself. An image can bring
// any label, so only containers of "compose run" count, which Compose marks,
// and the runner sets both labels on each of them. Empty means absent.
func (c container) job() bool {
	return c.label(labelOneoff) == "True" && runIDRE.MatchString(c.label(labelRun))
}
func (c container) helper() bool {
	return c.label(labelOneoff) == "True" && c.label(labelRun) == "" && c.label(labelHelper) != ""
}
func (c container) active() bool { return c.State.Running || c.State.Restarting }

// broken reports a container that Compose would start as it is, although it
// cannot work: after a failed start Docker keeps it, but takes it off its networks.
func (c container) broken(networks []string) bool {
	return c.State.Status == "created" || slices.ContainsFunc(networks, func(n string) bool {
		_, on := c.NetworkSettings.Networks[c.label(labelProject)+"_"+n]
		return !on
	})
}

func (c container) published(port int) string {
	for _, b := range c.NetworkSettings.Ports[fmt.Sprintf("%d/tcp", port)] {
		if b.HostPort != "" {
			ip := b.HostIp
			if ip == "" || ip == "0.0.0.0" || ip == "::" {
				ip = "127.0.0.1"
			}
			return ip + ":" + b.HostPort
		}
	}
	return ""
}

func shortID(id string) string { return id[:min(12, len(id))] }

// inspect returns those that still exist of the objects of a kind, such as container.
func inspect[T any](ctx context.Context, d Docker, kind string, ids ...string) ([]T, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	raw, err := output(ctx, d, append([]string{kind, "inspect"}, ids...)...)
	if err != nil && !missing(err) {
		return nil, fmt.Errorf("inspect %ss: %w", kind, err)
	}
	var list []T
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &list); err != nil {
			return nil, fmt.Errorf("read docker %s inspect: %w", kind, err)
		}
	}
	return list, nil
}

// containers lists running and stopped containers that carry all labels.
func containers(ctx context.Context, d Docker, labels ...string) ([]container, error) {
	args := []string{"ps", "--all", "--quiet", "--no-trunc"}
	for _, l := range labels {
		args = append(args, "--filter", "label="+l)
	}
	ids, err := output(ctx, d, args...)
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	return inspect[container](ctx, d, "container", strings.Fields(ids)...)
}
