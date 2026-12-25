package protocol

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"bento/internal/core"
)

// A body is a stream of bytes with an end that cannot be mistaken: chunks with
// their length, a length of zero, and a reply that says whether the sender got
// to the end of its source. A connection that breaks never looks like the end.

const maxChunk = 1 << 20

type bodyWriter struct{ w io.Writer }

func (b bodyWriter) Write(p []byte) (n int, err error) {
	for len(p) > 0 {
		chunk := p[:min(len(p), maxChunk)]
		if _, err := b.w.Write(append(binary.BigEndian.AppendUint32(make([]byte, 0, 4+len(chunk)), uint32(len(chunk))), chunk...)); err != nil {
			return n, err
		}
		n, p = n+len(chunk), p[len(chunk):]
	}
	return n, nil
}

// end finishes the body. failure is why it is not complete, or nil.
func (b bodyWriter) end(failure error) error {
	if _, err := b.w.Write(make([]byte, 4)); err != nil {
		return err
	}
	return writeReply(b.w, nil, failure)
}

type bodyReader struct {
	r    io.Reader
	left uint32
	err  error // how it ended
}

func (b *bodyReader) Read(p []byte) (int, error) {
	if b.err != nil {
		return 0, b.err
	}
	if len(p) == 0 {
		return 0, nil
	}
	if b.left == 0 {
		if b.err = b.next(); b.err != nil {
			return 0, b.err
		}
	}
	n, err := b.r.Read(p[:min(len(p), int(b.left))])
	b.left -= uint32(n)
	if err != nil {
		b.err = cut(err)
	}
	return n, b.err
}

func (b *bodyReader) next() error {
	var size [4]byte
	if _, err := io.ReadFull(b.r, size[:]); err != nil {
		return cut(err)
	}
	if b.left = binary.BigEndian.Uint32(size[:]); b.left > maxChunk {
		return fmt.Errorf("a chunk of %d bytes is over the limit of %d", b.left, maxChunk)
	}
	if b.left > 0 {
		return nil
	}
	var r reply
	if err := readFrame(b.r, &r, MaxFrame); err != nil {
		return cut(err)
	}
	if r.Error != nil {
		return r.Error
	}
	return io.EOF
}

// cut is the error of a body that ended in the middle.
func cut(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		err = io.ErrUnexpectedEOF
	}
	return core.Wrap(core.ReasonRunnerUnavailable, err, "the connection was lost during a transfer")
}

// Download answers with everything that f writes. ctx ends when the caller
// gives up or the connection drops.
func Download[In any](f func(ctx context.Context, in In, w io.Writer) error) Handler {
	return Handler{body: func(ctx context.Context, body json.RawMessage, c *Conn) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		defer context.AfterFunc(ctx, func() { c.Close() })()
		// The caller sends nothing after its request, so a finished read means it is gone.
		go func() {
			io.Copy(io.Discard, c)
			cancel()
		}()
		in, err := decode[In](body)
		w := bodyWriter{c}
		if err == nil {
			err = f(ctx, in, w)
		}
		w.end(err)
	}}
}

// Upload gives f everything that the caller sends. r fails unless the caller
// got to the end, so f has to read it to its end before it trusts the data.
func Upload[In any](f func(ctx context.Context, in In, r io.Reader) error) Handler {
	return Handler{body: func(ctx context.Context, body json.RawMessage, c *Conn) {
		defer context.AfterFunc(ctx, func() { c.Close() })()
		in, err := decode[In](body)
		if err == nil {
			err = f(ctx, in, &bodyReader{r: c})
		}
		writeReply(c, nil, err)
	}}
}

// Download calls a method made with Download. Without an error, w got everything.
func (s *Session) Download(ctx context.Context, method string, in any, w io.Writer) error {
	c, _, err := s.exchange(ctx, method, in)
	if err != nil {
		return err
	}
	defer c.Close()
	defer context.AfterFunc(ctx, func() { c.Close() })()
	_, err = io.Copy(w, &bodyReader{r: c})
	return gaveUp(ctx, method, err)
}

// Upload calls a method made with Upload. It returns once the other end has
// dealt with everything that r gave.
func (s *Session) Upload(ctx context.Context, method string, in any, r io.Reader) error {
	c, _, err := s.exchange(ctx, method, in)
	if err != nil {
		return err
	}
	defer c.Close()
	defer context.AfterFunc(ctx, func() { c.Close() })()
	answered := make(chan error, 1)
	go func() {
		var out reply
		err := readFrame(c, &out, MaxFrame)
		if err != nil {
			err = cut(err)
		} else if out.Error != nil {
			err = out.Error
		}
		if err != nil {
			c.Close() // ends a Write that nobody reads any more
		}
		answered <- err
	}()
	source := &noted{r: r}
	w := bodyWriter{c}
	if _, err = io.Copy(w, source); err == nil || source.err != nil {
		w.end(source.err)
	}
	// When the source failed, the other end only repeats that. When writing
	// failed, it says why it stopped to listen.
	answer := <-answered
	if source.err != nil {
		answer = source.err
	}
	return gaveUp(ctx, method, answer)
}

// noted keeps the error of a source apart from that of the connection.
type noted struct {
	r   io.Reader
	err error
}

func (n *noted) Read(p []byte) (int, error) {
	got, err := n.r.Read(p)
	if err != nil && err != io.EOF {
		n.err = err
	}
	return got, err
}

func gaveUp(ctx context.Context, method string, err error) error {
	if err != nil && ctx.Err() != nil {
		return core.Wrap(core.ReasonRunnerUnavailable, ctx.Err(), "call %s was given up", method)
	}
	return err
}
