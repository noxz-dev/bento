package protocol_test

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"bento/internal/core"
	"bento/internal/protocol"
	"bento/internal/protocol/internal/yamux"
)

type echoed struct{ Text string }

// pair returns the calling end of a session whose other end serves handlers.
func pair(t *testing.T, handlers map[string]protocol.Handler) (*protocol.Session, *wire) {
	pipe, b := net.Pipe()
	a := &wire{Conn: pipe, frozen: make(chan struct{}), closed: make(chan struct{})}
	client, server := protocol.Client(a), protocol.Server(b)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); server.Serve(ctx, handlers) }()
	t.Cleanup(func() { client.Close(); cancel(); <-done })
	return client, a
}

func TestCall(t *testing.T) {
	cause := errors.New("exit status 1")
	client, _ := pair(t, map[string]protocol.Handler{
		"echo": protocol.Unary(func(_ context.Context, in echoed) (echoed, error) { return in, nil }),
		"fail": protocol.Unary(func(context.Context, echoed) (echoed, error) {
			return echoed{}, &core.Error{Reason: core.ReasonApplyFailed, Message: "docker refused", Component: "api", Missing: []string{"m1"}, Cause: cause}
		}),
		"plain": protocol.Unary(func(context.Context, echoed) (echoed, error) { return echoed{}, cause }),
		"huge": protocol.Unary(func(context.Context, echoed) (echoed, error) {
			return echoed{strings.Repeat("x", protocol.MaxFrame)}, nil
		}),
	})

	want := echoed{strings.Repeat("long text ", 200_000)}
	var got echoed
	if err := client.Call(t.Context(), "echo", want, &got); err != nil || got != want {
		t.Fatalf("a 2 MB message did not survive the trip: %v", err)
	}

	err := client.Call(t.Context(), "fail", want, &got)
	e, ok := errors.AsType[*core.Error](err)
	if !ok || e.Reason != core.ReasonApplyFailed || e.Component != "api" || len(e.Missing) != 1 {
		t.Errorf("error lost its fields: %#v", err)
	}
	if !strings.Contains(e.Message, "exit status 1") {
		t.Errorf("message %q does not name the cause", e.Message)
	}
	for method, reason := range map[string]core.Reason{
		"plain": core.ReasonInternal, "huge": core.ReasonInternal, "none": core.ReasonInvalidRequest,
	} {
		if err := client.Call(t.Context(), method, echoed{}, &got); !core.IsReason(err, reason) {
			t.Errorf("%s: %v, want reason %s", method, err, reason)
		}
	}

	// A message that is too large is not a lost connection, or the caller would
	// repeat it for ever.
	if err := client.Call(t.Context(), "echo", echoed{strings.Repeat("\x01", protocol.MaxFrame/6)}, &got); !core.IsReason(err, core.ReasonInternal) {
		t.Errorf("a request over the limit: %v", err)
	}
	if err := client.Call(t.Context(), "echo", echoed{"still here"}, &got); err != nil || got.Text != "still here" {
		t.Errorf("after it: %v %v", got, err)
	}
}

// control serves handlers at the control end and returns the runner end.
func control(ctx context.Context, wg *sync.WaitGroup, handlers map[string]protocol.Handler) net.Conn {
	a, b := net.Pipe()
	s := protocol.Client(b)
	wg.Go(func() { s.Serve(ctx, handlers) })
	return a
}

// A runner may be in the wrong hands, and a frame is announced before it is sent.
func TestAnnouncedFramesCostNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	conn := control(ctx, &wg, map[string]protocol.Handler{
		protocol.MethodHello: protocol.Unary(func(context.Context, struct{}) (struct{}, error) { return struct{}{}, nil }),
	})
	mux, err := yamux.Server(conn, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer mux.Close()
	send := func(size uint32, body string) *yamux.Stream {
		s, err := mux.OpenStream()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Write(append(binary.BigEndian.AppendUint32(nil, size), body...)); err != nil {
			t.Fatal(err)
		}
		s.SetReadDeadline(time.Now().Add(5 * time.Second))
		return s
	}
	hello := func() {
		const text = `{"method":"hello","body":{}}`
		s := send(uint32(len(text)), text)
		defer s.Close()
		if n, err := io.ReadFull(s, make([]byte, 4)); err != nil {
			t.Fatalf("hello got %d bytes: %v", n, err)
		}
	}

	if _, err := io.ReadAll(send(protocol.MaxFrame, "{")); err != nil {
		t.Errorf("a large frame before the hello was not refused: %v", err)
	}
	hello()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range 20 {
		send(protocol.MaxFrame, "{")
	}
	hello() // the streams before it were accepted
	runtime.ReadMemStats(&after)
	if used := after.TotalAlloc - before.TotalAlloc; used > protocol.MaxFrame {
		t.Errorf("20 frames that never came cost %d MiB", used>>20)
	}
}

func TestStreamsAreLimited(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var wg sync.WaitGroup
		release := make(chan struct{})
		var running, done atomic.Int32
		runner := protocol.Server(control(ctx, &wg, map[string]protocol.Handler{
			"wait": protocol.Unary(func(context.Context, struct{}) (struct{}, error) {
				running.Add(1)
				<-release
				return struct{}{}, nil
			}),
		}))
		for range 100 {
			wg.Go(func() {
				if err := runner.Call(ctx, "wait", struct{}{}, nil); err != nil {
					t.Error(err)
				}
				done.Add(1)
			})
		}
		synctest.Wait()
		if n := running.Load(); n == 0 || n > 40 {
			t.Errorf("%d calls of one runner run at once", n)
		}
		close(release)
		synctest.Wait()
		if n := done.Load(); n != 100 {
			t.Errorf("%d of 100 calls were answered", n)
		}
		runner.Close()
		cancel()
		wg.Wait()
	})
}

func TestCallEndsWithItsContext(t *testing.T) {
	entered, left := make(chan struct{}), make(chan struct{})
	client, _ := pair(t, map[string]protocol.Handler{
		"wait": protocol.Unary(func(ctx context.Context, _ echoed) (echoed, error) {
			close(entered)
			<-ctx.Done()
			close(left)
			return echoed{}, ctx.Err()
		}),
	})
	ctx, cancel := context.WithCancel(t.Context())
	go func() { <-entered; cancel() }()
	err := client.Call(ctx, "wait", echoed{}, nil)
	if !errors.Is(err, context.Canceled) || !core.IsReason(err, core.ReasonRunnerUnavailable) {
		t.Errorf("got %v", err)
	}
	select {
	case <-left:
	case <-time.After(5 * time.Second):
		t.Error("the other end did not see its caller leave")
	}
}

func TestStream(t *testing.T) {
	client, _ := pair(t, map[string]protocol.Handler{
		"open": protocol.Pipe(func(_ context.Context, in echoed) (net.Conn, error) {
			if in.Text == "" {
				return nil, core.Errorf(core.ReasonGateDown, "no gate")
			}
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				return nil, err
			}
			go func() {
				defer l.Close()
				c, err := l.Accept()
				if err != nil {
					return
				}
				defer c.Close()
				b, _ := io.ReadAll(c)
				c.Write(append([]byte(in.Text), b...))
			}()
			return net.Dial("tcp", l.Addr().String())
		}),
	})
	if _, err := client.Open(t.Context(), "open", echoed{}); !core.IsReason(err, core.ReasonGateDown) {
		t.Errorf("got %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	c, err := client.Open(ctx, "open", echoed{"got "})
	if err != nil {
		t.Fatal(err)
	}
	cancel() // a pooled connection outlives the request that opened it
	body := strings.Repeat("0123456789", 300_000)
	go func() {
		io.WriteString(c, body)
		c.(interface{ CloseWrite() error }).CloseWrite()
	}()
	b, err := io.ReadAll(c)
	if err != nil || string(b) != "got "+body {
		t.Errorf("%d bytes came back, %v", len(b), err)
	}
	c.Close()
	if _, err := c.Read(make([]byte, 1)); !errors.Is(err, net.ErrClosed) {
		t.Errorf("read after close: %v", err)
	}
}

func TestDroppedConnection(t *testing.T) {
	for _, drop := range []string{"cut", "frozen"} {
		t.Run(drop, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				handlerLeft := false
				client, wire := pair(t, map[string]protocol.Handler{
					"wait": protocol.Unary(func(ctx context.Context, _ echoed) (echoed, error) {
						<-ctx.Done()
						handlerLeft = true
						return echoed{}, ctx.Err()
					}),
				})
				failed := make(chan error, 1)
				go func() { failed <- client.Call(t.Context(), "wait", echoed{}, nil) }()
				synctest.Wait()
				start := time.Now()
				if drop == "cut" {
					wire.Close()
				} else {
					close(wire.frozen)
				}
				err := <-failed
				if !core.IsReason(err, core.ReasonRunnerUnavailable) {
					t.Errorf("got %v", err)
				}
				if d := time.Since(start); d > time.Minute {
					t.Errorf("a dead connection was noticed after %v", d)
				}
				<-client.Done()
				synctest.Wait()
				if !handlerLeft {
					t.Error("the handler outlived its connection")
				}
			})
		})
	}
}

// wire can stop delivering without being closed, like a host that lost its network.
type wire struct {
	net.Conn
	frozen chan struct{}
	closed chan struct{}
	once   sync.Once
}

func (w *wire) Read(p []byte) (int, error) {
	n, err := w.Conn.Read(p)
	select {
	case <-w.frozen:
		<-w.closed
		return 0, net.ErrClosed
	default:
		return n, err
	}
}

func (w *wire) Close() error {
	w.once.Do(func() { close(w.closed) })
	return w.Conn.Close()
}

func TestCheckVersion(t *testing.T) {
	for _, tc := range []struct {
		control, runner string
		ok              bool
	}{
		{"1.4.2", "1.4.0", true}, {"v1.4.2", "1.3.9", true}, {"1.4.2", "v1.4.2-rc.1", true},
		{"1.4.2", "1.2.0", false}, {"1.4.2", "1.5.0", false}, {"2.0.0", "1.9.0", false},
		{"dev", "0.1.0", true}, {"1.4.2", "dev", true}, {"1.4.2", "", false}, {"1.4.2", "junk", false},
	} {
		err := protocol.CheckVersion(tc.control, tc.runner)
		if (err == nil) != tc.ok {
			t.Errorf("control %s, runner %s: %v", tc.control, tc.runner, err)
		}
		if err != nil && !strings.Contains(err.Error(), "1.4") && !strings.Contains(err.Error(), "2.0") {
			t.Errorf("%v does not name the version needed", err)
		}
	}
}
