package observe

import (
	"context"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
)

// Systemd tells the service manager that the process is up and alive. Without
// a socket it does nothing. The runner can use it, too.
type Systemd struct {
	socket   string
	interval time.Duration // within which systemd expects a sign of life; zero for never
}

// SystemdFromEnv reads what systemd passes to a service with Type=notify and WatchdogSec.
func SystemdFromEnv() Systemd { return systemdFrom(os.Getenv, os.Getpid()) }

func systemdFrom(getenv func(string) string, pid int) Systemd {
	s := Systemd{socket: getenv("NOTIFY_SOCKET")}
	usec, err := strconv.ParseInt(getenv("WATCHDOG_USEC"), 10, 64)
	if owner := getenv("WATCHDOG_PID"); err == nil && usec > 0 && (owner == "" || owner == strconv.Itoa(pid)) {
		s.interval = time.Duration(usec) * time.Microsecond
	}
	return s
}

// Ready says that the start is complete.
func (s Systemd) Ready() error { return s.notify("READY=1") }

// Stopping says that the process ends on purpose.
func (s Systemd) Stopping() error { return s.notify("STOPPING=1") }

// Watch sends signs of life while live returns nil, until ctx ends. Without
// them systemd restarts the process.
func (s Systemd) Watch(ctx context.Context, live func() error) error {
	if s.socket == "" || s.interval <= 0 {
		<-ctx.Done()
		return ctx.Err()
	}
	t := time.NewTicker(s.interval / 3)
	defer t.Stop()
	for {
		if err := live(); err != nil {
			slog.Error("no sign of life for systemd", "error", err)
		} else if err := s.notify("WATCHDOG=1"); err != nil {
			slog.Warn("systemd not reached", "error", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

func (s Systemd) notify(state string) error {
	if s.socket == "" {
		return nil
	}
	name := s.socket
	if strings.HasPrefix(name, "@") { // Linux's abstract namespace
		name = "\x00" + name[1:]
	}
	conn, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: name, Net: "unixgram"})
	if err != nil {
		return err
	}
	defer conn.Close()
	_, err = conn.Write([]byte(state))
	return err
}
