package runner

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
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
	segmentSize   = 8 << 20
	chunkLines    = 1000
	chunkBytes    = 1 << 20 // as sent; one longer line goes alone
	defaultTail   = 200
	maxTail       = 5000
	maxLogReply   = 7 << 20 // as sent
	segmentSuffix = ".log"
)

// These do not compile when a single line, all of it escaped, would not fit
// into a reply, or a reply not into a message.
const (
	_ = uint(maxLogReply - escaped*(maxLineBytes+1024))
	_ = uint(protocol.MaxFrame - maxLogReply - 64<<10)
)

// escaped is how many bytes one byte of text can take in JSON: \u001b.
const escaped = 6

// wireSize is what a line takes in a message.
func wireSize(l core.LogLine) int {
	raw, _ := json.Marshal(l) // strings and a time
	return len(raw) + len(",")
}

// position is how far the lines of one stream were stored: the time of the
// newest line and how many lines carry that time. Docker can only resume by time.
type position struct {
	At time.Time
	N  int
}

// logFile holds the captured lines of one container as JSON lines in numbered
// segments, with the instance's description beside them.
type logFile struct {
	dir string

	mu       sync.Mutex
	meta     logMeta
	active   *os.File
	segment  int
	size     int64
	position map[string]position // by stream
}

type logMeta struct {
	core.LogInstance
	Project     string `json:"project"`
	ContainerID string `json:"container_id"`
	// Sent is the archive's progress; everything before it is at the control process.
	SentSegment int   `json:"sent_segment"`
	SentOffset  int64 `json:"sent_offset"`
	SentLines   int64 `json:"sent_lines"`
	// Announced and Closed: control knows the instance, and that it ended.
	Announced bool `json:"announced"`
	Closed    bool `json:"closed"`
}

func segmentName(n int) string { return fmt.Sprintf("%08d%s", n, segmentSuffix) }

func createLog(dir string, meta logMeta) (*logFile, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	meta.SentSegment = 1
	f := &logFile{dir: dir, meta: meta, segment: 1, position: map[string]position{}}
	return f, f.saveMeta()
}

// openLog continues a log after a restart of the runner.
func openLog(dir string) (*logFile, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil {
		return nil, err
	}
	f := &logFile{dir: dir, segment: 1, position: map[string]position{}}
	if err := json.Unmarshal(raw, &f.meta); err != nil {
		return nil, err
	}
	segments, err := f.segments()
	if err != nil {
		return nil, err
	}
	if len(segments) > 0 {
		f.segment = segments[len(segments)-1]
		if f.size, err = dropTornLine(filepath.Join(dir, segmentName(f.segment))); err != nil {
			return nil, err
		}
	}
	for _, n := range slices.Backward(segments) {
		found := map[string]position{}
		err := f.scan(n, 0, func(l core.LogLine, _ int64) bool {
			p := found[l.Stream]
			if !l.At.Equal(p.At) {
				p = position{At: l.At}
			}
			p.N++
			found[l.Stream] = p
			return true
		})
		if err != nil {
			return nil, err
		}
		for stream, p := range found {
			if _, ok := f.position[stream]; !ok {
				f.position[stream] = p
			}
		}
		if len(f.position) == 2 {
			break
		}
	}
	return f, nil
}

// dropTornLine cuts what a crash left after the last complete line.
func dropTornLine(path string) (int64, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	size := int64(bytes.LastIndexByte(raw, '\n') + 1)
	if size == int64(len(raw)) {
		return size, nil
	}
	return size, os.Truncate(path, size)
}

func (f *logFile) segments() ([]int, error) {
	entries, err := os.ReadDir(f.dir)
	if err != nil {
		return nil, err
	}
	var out []int
	for _, e := range entries {
		var n int
		if name, ok := strings.CutSuffix(e.Name(), segmentSuffix); ok {
			if _, err := fmt.Sscanf(name, "%d", &n); err == nil {
				out = append(out, n)
			}
		}
	}
	slices.Sort(out)
	return out, nil
}

// scan reads complete lines of a segment from offset. f gets the offset after each line.
func (f *logFile) scan(segment int, offset int64, each func(l core.LogLine, end int64) bool) error {
	file, err := os.Open(filepath.Join(f.dir, segmentName(segment)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	defer file.Close()
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return err
	}
	r := bufio.NewReaderSize(file, 64<<10)
	for {
		raw, err := r.ReadBytes('\n')
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		offset += int64(len(raw))
		var l core.LogLine
		if json.Unmarshal(raw, &l) == nil && !each(l, offset) {
			return nil
		}
	}
}

func (f *logFile) saveMeta() error {
	raw, err := json.Marshal(f.meta)
	if err != nil {
		return err
	}
	return writeFile(filepath.Join(f.dir, "meta.json"), raw)
}

func (f *logFile) update(change func(m *logMeta)) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(&f.meta)
	return f.saveMeta()
}

func (f *logFile) info() logMeta {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.meta
}

func (f *logFile) append(lines []core.LogLine) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	for _, l := range lines {
		if err := enc.Encode(l); err != nil {
			return err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.active != nil && f.size > segmentSize {
		f.active.Close()
		f.active, f.size = nil, 0
		f.segment++
	}
	if f.active == nil {
		file, err := os.OpenFile(filepath.Join(f.dir, segmentName(f.segment)), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		f.active = file
	}
	n, err := f.active.Write(buf.Bytes())
	f.size += int64(n)
	return err
}

func (f *logFile) close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.active != nil {
		f.active.Close()
		f.active = nil
	}
}

// chunk returns the next lines control does not have, and the progress to
// store once it has them.
func (f *logFile) chunk() (lines []core.LogLine, segment int, offset int64, err error) {
	m := f.info()
	segments, err := f.segments()
	if err != nil {
		return nil, 0, 0, err
	}
	segment, offset = m.SentSegment, m.SentOffset
	size := 0
	for _, n := range segments {
		if n < segment {
			continue
		}
		if n > segment { // the rest of the earlier one was sent, or it was pruned
			segment, offset = n, 0
		}
		err = f.scan(n, offset, func(l core.LogLine, end int64) bool {
			if size += wireSize(l); size > chunkBytes && len(lines) > 0 {
				return false
			}
			lines = append(lines, l)
			offset = end
			return len(lines) < chunkLines
		})
		if err != nil || len(lines) > 0 {
			break
		}
	}
	return lines, segment, offset, err
}

// tail returns the newest lines that match, oldest first, and whether older
// matching ones were left out.
func (f *logFile) tail(q core.LogQuery) ([]core.LogLine, bool, error) {
	limit := q.Tail
	if limit <= 0 {
		limit = defaultTail
	}
	limit = min(limit, maxTail)
	segments, err := f.segments()
	if err != nil {
		return nil, false, err
	}
	var all []core.LogLine
	var stored, before int64 // a line is never smaller in a message than on disk
	for _, n := range slices.Backward(segments) {
		var part []core.LogLine
		older := false
		before = 0
		err := f.scan(n, 0, func(l core.LogLine, end int64) bool {
			length := end - before
			before = end
			switch {
			case !q.Since.IsZero() && l.At.Before(q.Since):
				older = true
			case !q.Until.IsZero() && l.At.After(q.Until):
			default:
				part = append(part, l)
				stored += length
			}
			return true
		})
		if err != nil {
			return nil, false, err
		}
		all = append(part, all...)
		if older || len(all) > limit || stored > maxLogReply {
			break
		}
	}
	// The two streams arrive separately, so a burst is stored slightly out of order.
	slices.SortStableFunc(all, func(a, b core.LogLine) int { return a.At.Compare(b.At) })
	cut := max(0, len(all)-limit)
	size := 0
	for i := len(all) - 1; i >= cut; i-- {
		if size += wireSize(all[i]); size > maxLogReply {
			cut = i + 1
		}
	}
	return all[cut:], cut > 0, nil
}

// pruneLogs deletes what is older than keep, then the oldest segments until
// the rest fits into limit. It returns the directories it removed.
func pruneLogs(files []*logFile, keep time.Duration, limit int64, now time.Time) (removed []*logFile) {
	type segment struct {
		file   *logFile
		path   string
		size   int64
		at     time.Time
		active bool
	}
	var all []segment
	var total int64
	for _, f := range files {
		if m := f.info(); m.EndedAt != nil && now.Sub(*m.EndedAt) > keep {
			f.close()
			os.RemoveAll(f.dir)
			removed = append(removed, f)
			continue
		}
		numbers, _ := f.segments()
		for i, n := range numbers {
			path := filepath.Join(f.dir, segmentName(n))
			if st, err := os.Stat(path); err == nil {
				all = append(all, segment{f, path, st.Size(), st.ModTime(), i == len(numbers)-1})
				total += st.Size()
			}
		}
	}
	slices.SortFunc(all, func(a, b segment) int { return cmp.Compare(a.at.UnixNano(), b.at.UnixNano()) })
	for _, s := range all {
		if s.active && s.file.info().EndedAt == nil {
			continue // its container still writes to it
		}
		if now.Sub(s.at) > keep || total > limit {
			if os.Remove(s.path) == nil {
				total -= s.size
			}
		}
	}
	return removed
}

// writeFile replaces a file so that a crash leaves the old or the new content.
func writeFile(path string, content []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*") // mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(content); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
