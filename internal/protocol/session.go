// Package protocol is the wire protocol between the control process and a
// runner: framed JSON calls and raw streams, multiplexed over one connection.
// It works over any net.Conn, so it also runs over net.Pipe in a simulation.
package protocol

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"bento/internal/core"
	"bento/internal/gate"
	"bento/internal/protocol/internal/yamux"
)

// Kinds of connection. Bulk traffic has its own, so it cannot delay a heartbeat.
const (
	KindControl = "control"
	KindData    = "data"
	// KindTunnel carries the database traffic of a host without the shared servers.
	KindTunnel = "tunnel"
)

// MaxFrame bounds one JSON message.
const MaxFrame = 8 << 20

// A runner may be in the wrong hands. Until control has accepted its hello it
// can send only small messages, and it never has many streams at once. The
// runner end trusts control, which opens a stream for each connection of a browser.
const (
	helloFrame     = 64 << 10
	controlStreams = 32
	runnerStreams  = 1 << 14
	// Raw streams are counted apart, because they last. Control opens one for a
	// runner only when the runner has said hello.
	controlPipes = 1 << 12
)

type request struct {
	Method string          `json:"method"`
	Body   json.RawMessage `json:"body,omitempty"`
}

type reply struct {
	Body  json.RawMessage `json:"body,omitempty"`
	Error *core.Error     `json:"error,omitempty"`
}

// Session is one multiplexed connection. Both ends can call the other.
type Session struct {
	mux     *yamux.Session
	request atomic.Uint32 // the largest request it accepts
	streams chan struct{} // a slot for each call it serves
	pipes   chan struct{} // a slot for each raw stream it serves
}

// Client wraps the control end of a connection, Server the runner end.
func Client(conn net.Conn) *Session {
	return newSession(conn, yamux.Client, helloFrame, controlStreams, controlPipes)
}
func Server(conn net.Conn) *Session {
	return newSession(conn, yamux.Server, MaxFrame, runnerStreams, runnerStreams)
}

func newSession(conn net.Conn, wrap func(io.ReadWriteCloser, *yamux.Config) (*yamux.Session, error), request uint32, streams, pipes int) *Session {
	cfg := yamux.DefaultConfig()
	cfg.KeepAliveInterval = 10 * time.Second
	cfg.ConnectionWriteTimeout = 20 * time.Second
	cfg.StreamOpenTimeout = 30 * time.Second
	// A stream closed here whose peer keeps sending is reset after this time.
	cfg.StreamCloseTimeout = time.Minute
	cfg.MaxStreamWindowSize = 1 << 20
	cfg.LogOutput, cfg.Logger = nil, debugLogger{}
	mux, err := wrap(conn, cfg)
	if err != nil {
		panic(err) // only an invalid configuration, which is the constant one above
	}
	s := &Session{mux: mux, streams: make(chan struct{}, streams), pipes: make(chan struct{}, pipes)}
	s.request.Store(request)
	return s
}

type debugLogger struct{}

func (debugLogger) Print(v ...any)            { slog.Debug(strings.TrimSpace(fmt.Sprint(v...))) }
func (debugLogger) Printf(f string, v ...any) { slog.Debug(strings.TrimSpace(fmt.Sprintf(f, v...))) }
func (debugLogger) Println(v ...any)          { slog.Debug(strings.TrimSpace(fmt.Sprintln(v...))) }

func (s *Session) Close()                { s.mux.Close() }
func (s *Session) Done() <-chan struct{} { return s.mux.CloseChan() }

// Call sends one request and waits for its reply. When ctx ends first, the
// stream is closed and the other end sees its context end.
func (s *Session) Call(ctx context.Context, method string, in, out any) error {
	c, body, err := s.exchange(ctx, method, in)
	if err != nil {
		return err
	}
	c.Close()
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return core.Wrap(core.ReasonInternal, err, "decode the reply to %s", method)
	}
	return nil
}

// Open sends one request and returns the stream it was sent on, which the
// other end connects to something. ctx covers the opening, not the stream.
func (s *Session) Open(ctx context.Context, method string, in any) (net.Conn, error) {
	c, _, err := s.exchange(ctx, method, in)
	if err != nil {
		return nil, err
	}
	return c, nil
}

func (s *Session) exchange(ctx context.Context, method string, in any) (*Conn, json.RawMessage, error) {
	lost := func(err error) error {
		if ctx.Err() != nil {
			return core.Wrap(core.ReasonRunnerUnavailable, ctx.Err(), "call %s was given up", method)
		}
		return core.Wrap(core.ReasonRunnerUnavailable, err, "the connection was lost during %s", method)
	}
	body, err := json.Marshal(in)
	if err != nil {
		return nil, nil, core.Wrap(core.ReasonInternal, err, "encode %s", method)
	}
	// Checked here, because the caller of a lost connection tries again.
	message, err := frame(request{method, body})
	if err != nil {
		return nil, nil, core.Wrap(core.ReasonInternal, err, "send %s", method)
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, lost(err)
	}
	c, err := s.open(ctx)
	if err != nil {
		return nil, nil, lost(err)
	}
	stop := context.AfterFunc(ctx, func() { c.Close() })
	if _, err := c.Write(message); err != nil {
		stop()
		c.Close()
		return nil, nil, lost(err)
	}
	var r reply
	err = readFrame(c, &r, MaxFrame)
	if !stop() && err == nil {
		err = ctx.Err()
	}
	if err != nil {
		c.Close()
		return nil, nil, lost(err)
	}
	if r.Error != nil {
		c.Close()
		return nil, nil, r.Error
	}
	return c, r.Body, nil
}

// open waits for a stream no longer than ctx; yamux itself blocks while too
// many streams are not yet accepted.
func (s *Session) open(ctx context.Context) (*Conn, error) {
	type opened struct {
		s   *yamux.Stream
		err error
	}
	ch := make(chan opened, 1)
	go func() {
		st, err := s.mux.OpenStream()
		ch <- opened{st, err}
	}()
	select {
	case o := <-ch:
		if o.err != nil {
			return nil, o.err
		}
		return &Conn{Stream: o.s}, nil
	case <-ctx.Done():
		go func() {
			if o := <-ch; o.err == nil {
				o.s.Close()
			}
		}()
		return nil, ctx.Err()
	}
}

// Handler answers one method. Build one with Unary, Pipe, Download or Upload.
type Handler struct {
	unary func(ctx context.Context, body json.RawMessage) (any, error)
	pipe  func(ctx context.Context, body json.RawMessage) (net.Conn, error)
	body  func(ctx context.Context, body json.RawMessage, c *Conn)
}

func decode[In any](body json.RawMessage) (In, error) {
	var in In
	if err := json.Unmarshal(body, &in); err != nil {
		return in, core.Wrap(core.ReasonInvalidRequest, err, "malformed request")
	}
	return in, nil
}

// Unary answers with a value. ctx ends when the caller gives up or the connection drops.
func Unary[In, Out any](f func(ctx context.Context, in In) (Out, error)) Handler {
	return Handler{unary: func(ctx context.Context, body json.RawMessage) (any, error) {
		in, err := decode[In](body)
		if err != nil {
			return nil, err
		}
		return f(ctx, in)
	}}
}

// Pipe answers by connecting the caller to the connection f returns. ctx
// covers f only.
func Pipe[In any](f func(ctx context.Context, in In) (net.Conn, error)) Handler {
	return Handler{pipe: func(ctx context.Context, body json.RawMessage) (net.Conn, error) {
		in, err := decode[In](body)
		if err != nil {
			return nil, err
		}
		return f(ctx, in)
	}}
}

// Serve answers calls until ctx or the connection ends, closes the session and
// waits for its handlers.
func (s *Session) Serve(ctx context.Context, handlers map[string]Handler) error {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(ctx, s.Close)
	var wg sync.WaitGroup
	defer func() {
		stop()
		cancel()
		s.Close()
		wg.Wait()
	}()
	for {
		st, err := s.mux.AcceptStream()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		select {
		case s.streams <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		case <-s.Done():
			return net.ErrClosed
		}
		wg.Go(func() {
			release := sync.OnceFunc(func() { <-s.streams })
			defer release()
			s.serveStream(ctx, &Conn{Stream: st}, handlers, release)
		})
	}
}

func (s *Session) serveStream(ctx context.Context, c *Conn, handlers map[string]Handler, release func()) {
	defer c.CloseWrite()
	c.SetReadDeadline(time.Now().Add(time.Minute))
	var req request
	if err := readFrame(c, &req, s.request.Load()); err != nil {
		return
	}
	c.SetReadDeadline(time.Time{})
	h, ok := handlers[req.Method]
	switch {
	case !ok:
		writeReply(c, nil, core.Errorf(core.ReasonInvalidRequest, "unknown method %q", req.Method))
	case h.pipe != nil:
		up, err := h.pipe(ctx, req.Body)
		if err != nil {
			writeReply(c, nil, err)
			return
		}
		stop := context.AfterFunc(ctx, func() { up.Close() })
		defer stop()
		select {
		case s.pipes <- struct{}{}:
			defer func() { <-s.pipes }()
			release()
		default:
			up.Close()
			writeReply(c, nil, core.Errorf(core.ReasonConflict, "this connection carries too many streams already"))
			return
		}
		if writeReply(c, nil, nil) != nil {
			up.Close()
			return
		}
		gate.Splice(c, c, up)
	case h.body != nil:
		select {
		case s.pipes <- struct{}{}:
			defer func() { <-s.pipes }()
			release()
		default:
			writeReply(c, nil, core.Errorf(core.ReasonConflict, "this connection carries too many streams already"))
			return
		}
		if writeReply(c, nil, nil) == nil {
			h.body(ctx, req.Body, c)
		}
	default:
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		// The caller sends nothing after its request, so a finished read means it is gone.
		gone := make(chan struct{})
		go func() {
			defer close(gone)
			io.Copy(io.Discard, c)
			cancel()
		}()
		out, err := h.unary(ctx, req.Body)
		if err == nil && req.Method == MethodHello {
			s.request.Store(MaxFrame)
		}
		writeReply(c, out, err)
		c.CloseWrite()
		<-gone // until then the stream counts
	}
}

func writeReply(w io.Writer, body any, failure error) error {
	if failure != nil {
		return writeFrame(w, reply{Error: wireError(failure)})
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return writeFrame(w, reply{Error: core.Errorf(core.ReasonInternal, "encode reply: %v", err)})
	}
	if len(raw) > MaxFrame-1024 {
		return writeFrame(w, reply{Error: core.Errorf(core.ReasonInternal, "the reply of %d bytes is too large", len(raw))})
	}
	return writeFrame(w, reply{Body: raw})
}

// wireError keeps the reason and folds the cause, which does not travel, into the message.
func wireError(err error) *core.Error {
	e, ok := errors.AsType[*core.Error](err)
	if !ok {
		return core.Errorf(core.ReasonInternal, "%v", err)
	}
	c := *e
	if e.Cause != nil {
		c.Message = fmt.Sprintf("%s: %v", e.Message, e.Cause)
		c.Cause = nil
	}
	return &c
}

// frame encodes one message with its length in front.
func frame(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	if len(raw) > MaxFrame {
		return nil, fmt.Errorf("a message of %d bytes is over the limit of %d", len(raw), MaxFrame)
	}
	return append(binary.BigEndian.AppendUint32(make([]byte, 0, 4+len(raw)), uint32(len(raw))), raw...), nil
}

func writeFrame(w io.Writer, v any) error {
	message, err := frame(v)
	if err != nil {
		return err
	}
	_, err = w.Write(message)
	return err
}

func readFrame(r io.Reader, v any, limit uint32) error {
	var size [4]byte
	if _, err := io.ReadFull(r, size[:]); err != nil {
		return err
	}
	n := binary.BigEndian.Uint32(size[:])
	if n > limit {
		return fmt.Errorf("a message of %d bytes is over the limit of %d", n, limit)
	}
	// The buffer grows with what arrives: a length alone reserves nothing.
	raw, err := io.ReadAll(io.LimitReader(r, int64(n)))
	if err != nil {
		return err
	}
	if len(raw) < int(n) {
		return io.ErrUnexpectedEOF
	}
	return json.Unmarshal(raw, v)
}

// Conn is a raw stream. CloseWrite ends one direction, Close both.
type Conn struct {
	*yamux.Stream
	closed atomic.Bool
}

func (c *Conn) CloseWrite() error { return c.Stream.Close() }

func (c *Conn) Close() error {
	if c.closed.Swap(true) {
		return nil
	}
	c.Stream.SetDeadline(time.Unix(1, 0)) // wakes a blocked Read or Write
	return c.Stream.Close()
}

func (c *Conn) Read(p []byte) (int, error) {
	n, err := c.Stream.Read(p)
	return n, c.mapped(err)
}

func (c *Conn) Write(p []byte) (int, error) {
	n, err := c.Stream.Write(p)
	return n, c.mapped(err)
}

func (c *Conn) mapped(err error) error {
	if err != nil && c.closed.Load() {
		return net.ErrClosed
	}
	return err
}
