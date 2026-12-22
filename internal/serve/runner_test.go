package serve

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"bento/internal/observe"
)

func TestRunnerSignsForSystemd(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "bento") // a socket path has to be short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "n")
	socket, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer socket.Close()
	t.Setenv("NOTIFY_SOCKET", path)
	t.Setenv("WATCHDOG_USEC", "30000000")
	t.Setenv("WATCHDOG_PID", "")
	read := func(want string) {
		t.Helper()
		buf := make([]byte, 64)
		socket.SetReadDeadline(time.Now().Add(5 * time.Second))
		n, err := socket.Read(buf)
		if err != nil || string(buf[:n]) != want {
			t.Fatalf("systemd got %q, %v; want %q", buf[:n], err, want)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	alive, stopping := signs(ctx, observe.SystemdFromEnv())
	alive()
	read("READY=1")
	read("WATCHDOG=1")
	alive()
	stopping()
	read("STOPPING=1")
}
