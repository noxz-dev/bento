package drivertest

import (
	"context"
	"crypto/rand"
	"fmt"
	"net"
	"os/exec"
	"strings"
	"testing"
	"time"

	"bento/internal/core"
	"bento/internal/driver"
)

const (
	AdminUser = "bentoadmin"
	AdminPass = "admin-secret-1"
)

// Container is a throwaway server on random ports of 127.0.0.1.
type Container struct {
	Name  string
	ports map[int]string
}

// Start runs a local image and removes the container after the test. It skips
// the test with -short, without Docker, and when the image is not present; it never pulls.
// args are "docker run" options; words after "--" are the command.
func Start(t *testing.T, image string, ports []int, args ...string) *Container {
	t.Helper()
	if testing.Short() {
		t.Skip("needs a container; skipped with -short")
	}
	if out, err := docker(t, "version", "--format", "{{.Server.Version}}"); err != nil {
		t.Skipf("Docker is not available: %s", out)
	}
	if _, err := docker(t, "image", "inspect", "--format", "{{.Id}}", image); err != nil {
		t.Skipf("image %s is not present locally", image)
	}
	var command []string
	for i, a := range args {
		if a == "--" {
			args, command = args[:i], args[i+1:]
			break
		}
	}
	c := &Container{Name: "bento-drvtest-" + strings.ToLower(rand.Text()[:12]), ports: map[int]string{}}
	run := []string{"run", "-d", "--pull=never", "--name", c.Name}
	for _, p := range ports {
		run = append(run, "-p", fmt.Sprintf("127.0.0.1::%d", p))
	}
	run = append(append(append(run, args...), image), command...)
	t.Cleanup(func() {
		if t.Failed() {
			logs, _ := docker(t, "logs", "--tail", "30", c.Name)
			t.Logf("last lines of %s:\n%s", c.Name, logs)
		}
		if out, err := docker(t, "rm", "-f", "-v", c.Name); err != nil {
			t.Errorf("remove container %s: %s", c.Name, out)
		}
	})
	if out, err := docker(t, run...); err != nil {
		t.Fatalf("start %s: %s", image, out)
	}
	for _, p := range ports {
		out, err := docker(t, "port", c.Name, fmt.Sprint(p))
		if err != nil {
			t.Fatalf("port %d of %s: %s", p, image, out)
		}
		c.ports[p] = strings.TrimSpace(strings.SplitN(out, "\n", 2)[0])
	}
	return c
}

func docker(t *testing.T, args ...string) (string, error) {
	// The test's own context is already cancelled when cleanup runs.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 2*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	return string(out), err
}

// Logs is everything the server has printed.
func (c *Container) Logs(t *testing.T) string {
	t.Helper()
	out, err := docker(t, "logs", c.Name)
	if err != nil {
		t.Fatalf("read the log of %s: %s", c.Name, out)
	}
	return out
}

// Addr maps a container port to the published address.
func (c *Container) Addr(port int) string { return c.ports[port] }

// Dial connects to a published port. It suits as a dialer for clients that
// were given a URL with the fixed name of the server.
func (c *Container) Dial(ctx context.Context, network, addr string) (net.Conn, error) {
	var port int
	if _, p, err := net.SplitHostPort(addr); err == nil {
		fmt.Sscan(p, &port)
	}
	if mapped, ok := c.ports[port]; ok {
		addr = mapped
	}
	return (&net.Dialer{}).DialContext(ctx, network, addr)
}

// Target is how a driver reaches the container.
func (c *Container) Target() core.ServerTarget {
	return core.ServerTarget{Addr: c.Addr, Dial: (&net.Dialer{}).DialContext, AdminUser: AdminUser, AdminPass: AdminPass}
}

// Open returns a driver for an installation with that naming.
func Open(t *testing.T, n core.Naming, dep core.Dependency, target core.ServerTarget) core.Driver {
	t.Helper()
	d, err := driver.NewFactory(n).Open(t.Context(), dep, target)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// Subject puts the container under the contract.
func (c *Container) Subject(dep core.Dependency, login func(ctx context.Context, url string) (Session, error)) Subject {
	return Subject{
		Open: func(t *testing.T, n core.Naming) core.Driver { return Open(t, n, dep, c.Target()) },
		OpenBroken: func(t *testing.T, n core.Naming, after int) core.Driver {
			target := c.Target()
			target.Dial = CutAfter(target.Dial, after)
			return Open(t, n, dep, target)
		},
		Login: login,
	}
}

// Ready waits until the driver's Check passes.
func Ready(t *testing.T, d core.Driver) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	for {
		attempt, stop := context.WithTimeout(ctx, 3*time.Second)
		err := d.Check(attempt)
		stop()
		if err == nil {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("server did not become ready: %v", err)
		case <-time.After(300 * time.Millisecond):
		}
	}
}
