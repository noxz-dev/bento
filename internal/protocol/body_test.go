package protocol_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"math/rand/v2"
	"strings"
	"testing"
	"testing/synctest"

	"bento/internal/core"
	"bento/internal/protocol"
)

func noise(n int) []byte {
	out := make([]byte, n)
	r := rand.NewChaCha8([32]byte{1})
	r.Read(out)
	return out
}

// broken fails after some bytes.
func broken(n int, err error) io.Reader {
	return io.MultiReader(bytes.NewReader(noise(n)), iotestErr{err})
}

type iotestErr struct{ err error }

func (e iotestErr) Read([]byte) (int, error) { return 0, e.err }

func TestABodyArrivesWholeOrNotAtAll(t *testing.T) {
	data := noise(5<<20 + 17)
	full := core.Errorf(core.ReasonNoCapacity, "the disk is full")
	var got []byte
	var gotErr error
	client, _ := pair(t, map[string]protocol.Handler{
		"get":   protocol.Download(func(_ context.Context, _ echoed, w io.Writer) error { _, err := w.Write(data); return err }),
		"empty": protocol.Download(func(context.Context, echoed, io.Writer) error { return nil }),
		"half": protocol.Download(func(_ context.Context, _ echoed, w io.Writer) error {
			w.Write(data[:1000])
			return full
		}),
		"put":    protocol.Upload(func(_ context.Context, _ echoed, r io.Reader) error { got, gotErr = io.ReadAll(r); return gotErr }),
		"refuse": protocol.Upload(func(_ context.Context, _ echoed, r io.Reader) error { io.CopyN(io.Discard, r, 10); return full }),
	})

	var out bytes.Buffer
	if err := client.Download(t.Context(), "get", echoed{}, &out); err != nil || sha256.Sum256(out.Bytes()) != sha256.Sum256(data) {
		t.Errorf("a download of %d bytes: got %d, %v", len(data), out.Len(), err)
	}
	if err := client.Download(t.Context(), "empty", echoed{}, io.Discard); err != nil {
		t.Errorf("an empty download: %v", err)
	}
	if err := client.Download(t.Context(), "half", echoed{}, io.Discard); !core.IsReason(err, core.ReasonNoCapacity) {
		t.Errorf("half a download: %v", err)
	}
	if err := client.Download(t.Context(), "none", echoed{}, io.Discard); !core.Unsupported(err) {
		t.Errorf("a runner that is too old: %v", err)
	}
	if err := client.Upload(t.Context(), "none", echoed{}, bytes.NewReader(data)); !core.Unsupported(err) {
		t.Errorf("a runner that is too old: %v", err)
	}

	if err := client.Upload(t.Context(), "put", echoed{}, bytes.NewReader(data)); err != nil || !bytes.Equal(got, data) {
		t.Errorf("an upload: got %d bytes, %v", len(got), err)
	}
	if err := client.Upload(t.Context(), "put", echoed{}, strings.NewReader("")); err != nil || len(got) != 0 {
		t.Errorf("an empty upload: got %d bytes, %v", len(got), err)
	}
	cause := errors.New("the source broke")
	if err := client.Upload(t.Context(), "put", echoed{}, broken(3<<20, cause)); !errors.Is(err, cause) {
		t.Errorf("the caller hears %v", err)
	}
	if gotErr == nil || !strings.Contains(gotErr.Error(), cause.Error()) {
		t.Errorf("the receiver took half an upload for a whole one: %v", gotErr)
	}
	if err := client.Upload(t.Context(), "refuse", echoed{}, bytes.NewReader(data)); !core.IsReason(err, core.ReasonNoCapacity) {
		t.Errorf("a refused upload: %v", err)
	}
}

func TestATransferEndsWithItsConnectionOrItsCaller(t *testing.T) {
	for name, end := range map[string]func(w *wire, cancel func()){
		"connection": func(w *wire, _ func()) { w.Close() },
		"caller":     func(_ *wire, cancel func()) { cancel() },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ended := make(chan error, 2)
				client, wire := pair(t, map[string]protocol.Handler{
					"get": protocol.Download(func(ctx context.Context, _ echoed, w io.Writer) error {
						w.Write([]byte("some"))
						<-ctx.Done()
						ended <- ctx.Err()
						return ctx.Err()
					}),
					"put": protocol.Upload(func(_ context.Context, _ echoed, r io.Reader) error {
						_, err := io.Copy(io.Discard, r)
						ended <- err
						return err
					}),
				})
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				results := make(chan error, 2)
				source, feed := io.Pipe()
				go func() { results <- client.Download(ctx, "get", echoed{}, io.Discard) }()
				go func() { results <- client.Upload(ctx, "put", echoed{}, source) }()
				feed.Write([]byte("some"))
				synctest.Wait()
				end(wire, cancel)
				synctest.Wait()
				feed.CloseWithError(io.ErrClosedPipe) // as the other half of a copy does
				for range 2 {
					if err := <-results; err == nil {
						t.Error("the caller believes that everything arrived")
					}
					if err := <-ended; err == nil {
						t.Error("the runner believes that everything arrived")
					}
				}
			})
		})
	}
}
