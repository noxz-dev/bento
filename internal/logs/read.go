package logs

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"bento/internal/core"
)

// The limits of a page are those of the runner, so that both sources answer alike.
const (
	defaultTail = 200
	maxTail     = 5000
	maxPage     = 6 << 20
)

// Reader answers from the archive.
type Reader struct{ Blobs core.BlobStore }

// Page returns the newest lines of an instance that match the request, oldest
// first. ReasonNotFound: the archive has nothing of this instance.
func (r Reader) Page(ctx context.Context, env string, inst core.LogInstance, q core.LogsRequest) (core.LogPage, error) {
	page := core.LogPage{Instance: inst, Lines: []core.LogLine{}}
	chunks, err := r.Blobs.List(ctx, Prefix(env, inst.Env)+inst.ID+"/")
	if err != nil {
		return page, core.Wrap(core.ReasonInternal, err, "the log archive cannot be read")
	}
	if len(chunks) == 0 {
		return page, core.Errorf(core.ReasonNotFound, "there is no log of %s any more", inst.ID)
	}
	slices.SortFunc(chunks, func(a, b core.BlobInfo) int { return strings.Compare(a.Key, b.Key) })
	limit := q.Tail
	if limit <= 0 {
		limit = defaultTail
	}
	limit = min(limit, maxTail)
	size := 0
	for _, chunk := range slices.Backward(chunks) {
		start := startOf(chunk.Key)
		if !q.Until.IsZero() && start.After(q.Until) {
			continue
		}
		lines, err := r.chunk(ctx, chunk.Key)
		if errors.Is(err, core.ErrBlobNotFound) {
			break // pruned since the list
		}
		if err != nil {
			return page, core.Wrap(core.ReasonInternal, err, "the log archive cannot be read")
		}
		lines = slices.DeleteFunc(lines, func(l core.LogLine) bool {
			return (!q.Since.IsZero() && l.At.Before(q.Since)) || (!q.Until.IsZero() && l.At.After(q.Until))
		})
		page.Lines = append(lines, page.Lines...)
		for _, l := range lines {
			size += len(l.Text) + 100
		}
		if len(page.Lines) > limit || size > maxPage || (!q.Since.IsZero() && start.Before(q.Since)) {
			break
		}
	}
	// The two streams arrive separately, so a burst is stored slightly out of order.
	slices.SortStableFunc(page.Lines, func(a, b core.LogLine) int { return a.At.Compare(b.At) })
	cut, size := max(0, len(page.Lines)-limit), 0
	for i := len(page.Lines) - 1; i >= cut; i-- {
		if size += len(page.Lines[i].Text) + 100; size > maxPage {
			cut = i + 1
		}
	}
	page.Lines, page.Truncated = page.Lines[cut:], cut > 0
	return page, nil
}

func startOf(key string) time.Time {
	nanos, _, _ := strings.Cut(path.Base(key), "-")
	n, _ := strconv.ParseInt(nanos, 10, 64)
	return time.Unix(0, n)
}

func (r Reader) chunk(ctx context.Context, key string) ([]core.LogLine, error) {
	body, err := r.Blobs.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	z, err := gzip.NewReader(body)
	if err != nil {
		return nil, err
	}
	var out []core.LogLine
	for dec := json.NewDecoder(z); ; {
		var l core.LogLine
		if err := dec.Decode(&l); errors.Is(err, io.EOF) {
			return out, nil
		} else if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
}
