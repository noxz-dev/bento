package runner

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"bento/internal/core"
	"bento/internal/protocol"
)

const (
	flushEvery   = 100 * time.Millisecond
	maxLineBytes = 1 << 20
	drainTimeout = time.Minute
	sendRetry    = 2 * time.Second
)

// capture follows the output of every container from its first line, redacts
// it, stores it on disk and passes it on to the control process.
type capture struct {
	docker Docker
	dir    string
	host   core.HostID
	redact func(project, text string) string
	send   func(ctx context.Context, inst core.LogInstance, from int64, lines []core.LogLine) error
	wg     *sync.WaitGroup
	// fresh wakes the upload.
	fresh chan struct{}

	mu   sync.Mutex
	logs map[string]*instance // by container ID, 12 characters
}

// instance is one container's log. Its reader keeps running while the
// container does; read is also called to finish a stopped container.
type instance struct {
	*logFile

	mu        sync.Mutex
	following bool
	again     bool      // Track was called while following
	drained   time.Time // State.FinishedAt up to which everything was read
	stop      context.CancelFunc

	reading sync.Mutex // one docker logs at a time

	notBefore time.Time // of the next attempt after a failed one; for upload only
}

func (c *capture) open() error {
	c.logs = map[string]*instance{}
	c.fresh = make(chan struct{}, 1)
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return err
	}
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		f, err := openLog(filepath.Join(c.dir, e.Name()))
		if err != nil {
			slog.Warn("a stored log cannot be read and is skipped", "instance", e.Name(), "error", err)
			continue
		}
		c.logs[f.meta.ID] = &instance{logFile: f}
	}
	return nil
}

func (c *capture) wake() {
	select {
	case c.fresh <- struct{}{}:
	default:
	}
}

func (c *capture) get(ct container, revision int) (*instance, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if inst, ok := c.logs[ct.short()]; ok {
		return inst, nil
	}
	f, err := createLog(filepath.Join(c.dir, ct.short()), logMeta{
		LogInstance: core.LogInstance{
			ID: ct.short(), Env: core.EnvID(ct.label(labelEnv)), Component: ct.component(),
			Revision: revision, Host: c.host, StartedAt: ct.State.StartedAt,
		},
		Project: ct.label(labelProject), ContainerID: ct.ID,
	})
	if err != nil {
		return nil, err
	}
	inst := &instance{logFile: f}
	c.logs[ct.short()] = inst
	c.wake()
	return inst, nil
}

func (ct container) component() string {
	return cmp.Or(ct.label(labelComponent), ct.label(labelService))
}

// Track makes sure the container's output is being read. revision is the one
// it was created for, and counts only when the container is new.
func (c *capture) Track(ctx context.Context, ct container, revision int) (*instance, error) {
	inst, err := c.get(ct, revision)
	if err != nil {
		return nil, err
	}
	inst.mu.Lock()
	defer inst.mu.Unlock()
	if inst.following {
		inst.again = true
		return inst, nil
	}
	if !ct.active() && inst.drained.Equal(ct.State.FinishedAt) {
		return inst, nil
	}
	inst.following = true
	c.wg.Go(func() { c.follow(ctx, inst, ct.ID) })
	return inst, nil
}

func (c *capture) follow(ctx context.Context, inst *instance, id string) {
	for {
		readCtx, stop := context.WithCancel(ctx)
		inst.mu.Lock()
		inst.stop = stop
		inst.again = false
		inst.mu.Unlock()
		c.read(readCtx, inst, id, true)
		stop()
		list, err := inspect(ctx, c.docker, id)
		if ctx.Err() != nil {
			return
		}
		if err == nil && (len(list) == 0 || !list[0].active()) {
			if len(list) > 0 {
				err = c.read(ctx, inst, id, false)
			}
			inst.mu.Lock()
			if err == nil && !inst.again {
				if len(list) > 0 {
					inst.drained = list[0].State.FinishedAt
				}
				inst.following = false
				inst.mu.Unlock()
				c.wake()
				return
			}
			inst.mu.Unlock()
		}
		select {
		case <-time.After(500 * time.Millisecond):
		case <-ctx.Done():
			return
		}
	}
}

// Finish reads a stopped container's log to its end. Nothing may remove the
// container before it returns.
func (c *capture) Finish(ctx context.Context, ct container, revision int) error {
	ctx, cancel := context.WithTimeout(ctx, drainTimeout)
	defer cancel()
	inst, err := c.get(ct, revision)
	if err != nil {
		return err
	}
	inst.mu.Lock()
	if inst.stop != nil {
		inst.stop()
	}
	inst.mu.Unlock()
	return c.read(ctx, inst, ct.ID, false)
}

// End closes the instance of a container that no longer exists.
func (c *capture) End(id string, at time.Time) {
	c.mu.Lock()
	inst := c.logs[shortID(id)]
	c.mu.Unlock()
	if inst == nil || inst.info().EndedAt != nil {
		return
	}
	if at.IsZero() {
		at = time.Now()
	}
	inst.update(func(m *logMeta) { m.EndedAt = &at })
	c.wake()
}

// Open lists the instances whose container existed when last seen.
func (c *capture) Open() []string {
	var ids []string
	for _, inst := range c.instances() {
		if m := inst.info(); m.EndedAt == nil {
			ids = append(ids, m.ID)
		}
	}
	return ids
}

// read copies the container's log from the last stored line on.
func (c *capture) read(ctx context.Context, inst *instance, id string, follow bool) error {
	inst.reading.Lock()
	defer inst.reading.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	out, errOut := inst.reader("stdout"), inst.reader("stderr")
	args := []string{"logs", "--timestamps"}
	if follow {
		args = append(args, "--follow")
	}
	since := out.resume.At
	if errOut.resume.At.Before(since) {
		since = errOut.resume.At
	}
	if !since.IsZero() {
		args = append(args, "--since", since.UTC().Format(time.RFC3339Nano))
	}
	lines := make(chan core.LogLine, 256)
	out.lines, errOut.lines = lines, lines
	stored := make(chan struct{})
	go func() {
		defer close(stored)
		c.store(inst, lines)
	}()
	err := c.docker.Run(ctx, Command{Args: append(args, id), Stdout: out, Stderr: errOut})
	if err == nil {
		// Only a clean end proves that a line without a line feed is complete.
		out.flush()
		errOut.flush()
	}
	close(lines)
	<-stored
	inst.logFile.mu.Lock()
	inst.position["stdout"], inst.position["stderr"] = out.at, errOut.at
	inst.logFile.mu.Unlock()
	return err
}

// store writes lines in small batches, ordered by time within a batch,
// because the two streams arrive separately.
func (c *capture) store(inst *instance, lines <-chan core.LogLine) {
	project := inst.info().Project
	for first := range lines {
		batch := []core.LogLine{first}
		size := len(first.Text)
		timer := time.NewTimer(flushEvery)
	collect:
		for len(batch) < chunkLines && size < chunkBytes {
			select {
			case l, ok := <-lines:
				if !ok {
					break collect
				}
				batch = append(batch, l)
				size += len(l.Text)
			case <-timer.C:
				break collect
			}
		}
		timer.Stop()
		slices.SortStableFunc(batch, func(a, b core.LogLine) int { return a.At.Compare(b.At) })
		for i := range batch {
			batch[i].Text = c.redact(project, batch[i].Text)
			if len(batch[i].Text) > maxLineBytes {
				batch[i].Text = strings.ToValidUTF8(batch[i].Text[:maxLineBytes], "") + " [truncated]"
			}
		}
		if err := inst.append(batch); err != nil {
			slog.Error("log lines were lost", "instance", inst.info().ID, "lines", len(batch), "error", err)
		}
		c.wake()
	}
}

// lineReader splits one stream of `docker logs --timestamps` into lines and
// drops those that are stored already.
type lineReader struct {
	stream string
	lines  chan<- core.LogLine
	resume position // where the stored part ends
	seen   int      // lines read with the time of resume
	at     position // newest line passed on
	buf    []byte
	skip   bool // in the overlong rest of a line
}

func (i *instance) reader(stream string) *lineReader {
	i.logFile.mu.Lock()
	defer i.logFile.mu.Unlock()
	p := i.position[stream]
	return &lineReader{stream: stream, resume: p, at: p}
}

// The buffer is larger than a stored line, so that a secret across the cut is
// redacted before the cut is made.
const maxRawLine = maxLineBytes + 128<<10

func (r *lineReader) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		end := bytes.IndexByte(p, '\n')
		part := p
		if end >= 0 {
			part = p[:end]
		}
		if room := maxRawLine - len(r.buf); !r.skip {
			if len(part) > room {
				part, r.skip = part[:room], true
			}
			r.buf = append(r.buf, part...)
		}
		if end < 0 {
			break
		}
		r.flush()
		p = p[end+1:]
	}
	return n, nil
}

func (r *lineReader) flush() {
	raw := r.buf
	r.buf, r.skip = r.buf[:0], false
	at, text, ok := parseLine(raw)
	if !ok {
		return
	}
	if r.resume.N > 0 {
		if at.Before(r.resume.At) {
			return
		}
		if at.Equal(r.resume.At) {
			if r.seen++; r.seen <= r.resume.N {
				return
			}
		}
		if at.After(r.resume.At) {
			r.resume = position{} // past the stored part; the clock may jump back from here on
		}
	}
	if !at.Equal(r.at.At) {
		r.at = position{At: at}
	}
	r.at.N++
	r.lines <- core.LogLine{At: at, Stream: r.stream, Text: text}
}

const (
	stampLen = len("2006-01-02T15:04:05.000000000Z")
	// Docker stores a longer line in parts of this size, and --timestamps puts
	// a time in front of each part.
	dockerPart = 16 << 10
)

func parseStamp(b []byte) (time.Time, bool) {
	if len(b) <= stampLen || b[stampLen] != ' ' {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, string(b[:stampLen]))
	return t, err == nil
}

func parseLine(raw []byte) (time.Time, string, bool) {
	at, ok := parseStamp(raw)
	if !ok {
		return at, "", false
	}
	raw = raw[stampLen+1:]
	var text strings.Builder
	for len(raw) > dockerPart {
		if _, ok := parseStamp(raw[dockerPart:]); !ok {
			break
		}
		text.Write(raw[:dockerPart])
		raw = raw[dockerPart+stampLen+1:]
	}
	text.Write(raw)
	return at, strings.TrimSuffix(strings.ToValidUTF8(text.String(), "\uFFFD"), "\r"), true
}

// upload passes stored lines on until ctx ends. While control is away it
// keeps its place and catches up later.
func (c *capture) upload(ctx context.Context) {
	for {
		for c.uploadRound(ctx) {
		}
		select {
		case <-ctx.Done():
			return
		case <-c.fresh:
		case <-time.After(5 * time.Second): // retries what failed
		}
	}
}

// uploadRound sends at most one chunk per instance, so a noisy container does
// not hold up the others. It reports whether there may be more.
func (c *capture) uploadRound(ctx context.Context) (more bool) {
	for _, inst := range c.instances() {
		m := inst.info()
		if m.Closed || time.Now().Before(inst.notBefore) {
			continue
		}
		inst.mu.Lock()
		idle := !inst.following
		inst.mu.Unlock()
		lines, segment, offset, err := inst.chunk()
		if err != nil {
			slog.Error("read stored log", "instance", m.ID, "error", err)
			continue
		}
		ended := m.EndedAt != nil && idle && len(lines) == 0
		if len(lines) == 0 && m.Announced && !ended {
			continue
		}
		sendCtx, cancel := context.WithTimeout(ctx, drainTimeout)
		err = c.send(sendCtx, m.LogInstance, m.SentLines, lines)
		cancel()
		if err != nil {
			if errors.Is(err, protocol.ErrNoData) || ctx.Err() != nil {
				return false
			}
			// What control does not take from one container must not hold up the others.
			slog.Warn("log lines not delivered yet", "instance", m.ID, "error", err)
			inst.notBefore = time.Now().Add(sendRetry)
			continue
		}
		inst.update(func(m *logMeta) {
			m.SentSegment, m.SentOffset = segment, offset
			m.SentLines += int64(len(lines))
			m.Announced, m.Closed = true, ended
		})
		more = true
	}
	return more && ctx.Err() == nil
}

func (c *capture) instances() []*instance {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]*instance, 0, len(c.logs))
	for _, inst := range c.logs {
		out = append(out, inst)
	}
	slices.SortFunc(out, func(a, b *instance) int { return a.info().StartedAt.Compare(b.info().StartedAt) })
	return out
}

func (c *capture) prune(keep time.Duration, limit int64) {
	files := make([]*logFile, 0)
	for _, inst := range c.instances() {
		files = append(files, inst.logFile)
	}
	removed := pruneLogs(files, keep, limit, time.Now())
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, f := range removed {
		delete(c.logs, f.meta.ID)
	}
}

func (c *capture) page(q core.LogQuery) (core.LogPage, error) {
	var found *instance
	for _, inst := range c.instances() { // oldest first: the last match is the current one
		m := inst.info()
		if m.Env != q.Env || (q.Component != "" && m.Component != q.Component) ||
			(q.Instance != "" && m.ID != shortID(q.Instance)) || (q.Revision != 0 && m.Revision != q.Revision) {
			continue
		}
		found = inst
	}
	if found == nil {
		return core.LogPage{}, core.Errorf(core.ReasonNotFound, "this host has no log of %s for this selection", cmp.Or(q.Component, q.Instance))
	}
	lines, truncated, err := found.tail(q)
	return core.LogPage{Instance: found.info().LogInstance, Lines: lines, Truncated: truncated}, err
}
