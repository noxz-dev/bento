package runner

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"bento/internal/core"
)

func stamp(n int) string {
	return time.Date(2026, 1, 1, 0, 0, 0, n, time.UTC).Format("2006-01-02T15:04:05.000000000Z")
}

// readAll feeds raw to a reader in pieces of size step.
func readAll(raw string, resume position, step int) ([]string, position) {
	lines := make(chan core.LogLine, 100)
	r := &lineReader{stream: "stdout", lines: lines, resume: resume, at: resume}
	for len(raw) > 0 {
		n := min(step, len(raw))
		r.Write([]byte(raw[:n]))
		raw = raw[n:]
	}
	r.flush()
	close(lines)
	var out []string
	for l := range lines {
		out = append(out, l.Text)
	}
	return out, r.at
}

func TestReadDockerLog(t *testing.T) {
	part := strings.Repeat("a", dockerPart)
	long := strings.Repeat("b", maxLineBytes*2)
	raw := stamp(1) + " one\r\n" +
		stamp(2) + " \n" +
		stamp(3) + " " + part + stamp(4) + " " + part + stamp(5) + " rest\n" +
		stamp(6) + " " + long + "\n" +
		"an error of the docker command itself\n" +
		stamp(7) + " no line feed"
	for _, step := range []int{1 << 30, 4096, 7} {
		got, _ := readAll(raw, position{}, step)
		if len(got) != 5 {
			t.Fatalf("step %d: %d lines", step, len(got))
		}
		if got[0] != "one" || got[1] != "" || got[2] != part+part+"rest" || got[4] != "no line feed" {
			t.Errorf("step %d: wrong lines", step)
		}
		if len(got[3]) <= maxLineBytes || len(got[3]) > maxRawLine {
			t.Errorf("step %d: the overlong line kept %d bytes", step, len(got[3]))
		}
	}
}

func TestResumeWithinOneInstant(t *testing.T) {
	var raw string
	for i, at := range []int{1, 2, 2, 2, 3, 2} { // the clock jumps back at the end
		raw += fmt.Sprintf("%s %d\n", stamp(at), i)
	}
	for stored := range 4 {
		first := raw[:strings.Index(raw, fmt.Sprintf(" %d\n", stored))+3]
		_, at := readAll(first, position{}, 1<<30)
		// docker returns everything from the resume time on, that time included.
		got, _ := readAll(raw, at, 1<<30)
		var want []string
		for i := stored + 1; i < 6; i++ {
			want = append(want, fmt.Sprint(i))
		}
		if !slices.Equal(got, want) {
			t.Errorf("after line %d: got %v, want %v", stored, got, want)
		}
	}
}

func line(at time.Time, stream, text string) core.LogLine {
	return core.LogLine{At: at, Stream: stream, Text: text}
}

func TestLogFileSurvivesACrash(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "c1")
	f, err := createLog(dir, logMeta{LogInstance: core.LogInstance{ID: "c1"}})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Unix(100, 5).UTC()
	if err := f.append([]core.LogLine{line(at, "stderr", "e"), line(at, "stdout", "a"), line(at, "stdout", "b")}); err != nil {
		t.Fatal(err)
	}
	f.close()
	path := filepath.Join(dir, segmentName(1))
	raw, _ := os.ReadFile(path)
	os.WriteFile(path, append(raw, `{"at":"2026-`...), 0o600)

	if f, err = openLog(dir); err != nil {
		t.Fatal(err)
	}
	if p := f.position["stdout"]; !p.At.Equal(at) || p.N != 2 {
		t.Errorf("stdout resumes at %+v", p)
	}
	if p := f.position["stderr"]; !p.At.Equal(at) || p.N != 1 {
		t.Errorf("stderr resumes at %+v", p)
	}
	if err := f.append([]core.LogLine{line(at.Add(1), "stdout", "c")}); err != nil {
		t.Fatal(err)
	}
	got, truncated, err := f.tail(core.LogQuery{})
	if err != nil || truncated || len(got) != 4 || got[3].Text != "c" {
		t.Errorf("after the crash: %v %v %v", got, truncated, err)
	}
}

// The part of a line that still fitted on a full disk must not spoil the next line.
func TestLogFileOnAFullDisk(t *testing.T) {
	f, err := createLog(filepath.Join(t.TempDir(), "c1"), logMeta{LogInstance: core.LogInstance{ID: "c1"}})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Unix(100, 0).UTC()
	put := func(texts ...string) error {
		var lines []core.LogLine
		for _, text := range texts {
			lines = append(lines, line(at, "stdout", text))
		}
		return f.append(lines)
	}
	if err := put("before"); err != nil {
		t.Fatal(err)
	}

	var free syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &free); err != nil {
		t.Fatal(err)
	}
	full := syscall.Rlimit{Cur: 1000, Max: free.Max}
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &full); err != nil {
		t.Fatal(err)
	}
	err = put("complete", strings.Repeat("x", 2000))
	if serr := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &free); serr != nil {
		t.Fatal(serr)
	}
	if err == nil {
		t.Fatal("the disk was not full")
	}

	if err := put("after"); err != nil {
		t.Fatal(err)
	}
	got, _, err := f.tail(core.LogQuery{})
	if want := []string{"before", "complete", "after"}; err != nil || !slices.EqualFunc(got, want, func(l core.LogLine, text string) bool { return l.Text == text }) {
		t.Errorf("stored: %v, %v", got, err)
	}
}

func TestLogSegments(t *testing.T) {
	root := t.TempDir()
	start := time.Now().Add(-time.Hour)
	write := func(id string, lines int) *logFile {
		f, err := createLog(filepath.Join(root, id), logMeta{LogInstance: core.LogInstance{ID: id}})
		if err != nil {
			t.Fatal(err)
		}
		body := strings.Repeat("x", 1<<20)
		for i := range lines {
			if err := f.append([]core.LogLine{line(start.Add(time.Duration(i)*time.Second), "stdout", fmt.Sprint(i, " ", body))}); err != nil {
				t.Fatal(err)
			}
		}
		return f
	}
	f := write("big", 30)
	if s, _ := f.segments(); len(s) < 3 {
		t.Fatalf("30 MB are in %d segments", len(s))
	}
	number := func(l core.LogLine) (n int) { fmt.Sscan(l.Text, &n); return n }

	got, truncated, err := f.tail(core.LogQuery{Since: start.Add(10 * time.Second), Until: start.Add(14 * time.Second)})
	if err != nil || truncated || len(got) != 5 || number(got[0]) != 10 {
		t.Errorf("a window over a segment border: %d lines, %v, %v", len(got), truncated, err)
	}
	if got, truncated, _ = f.tail(core.LogQuery{}); !truncated || len(got) > 6 || number(got[len(got)-1]) != 29 {
		t.Errorf("a reply that would be too large: %d lines, %v", len(got), truncated)
	}

	// Everything arrives once and in order, over the borders of the segments.
	next := 0
	send := func(stop int) {
		for next < stop {
			lines, segment, offset, err := f.chunk()
			if err != nil || len(lines) == 0 {
				t.Fatalf("line %d: %d lines, %v", next, len(lines), err)
			}
			for _, l := range lines {
				if number(l) != next {
					t.Fatalf("line %d where %d was due", number(l), next)
				}
				next++
			}
			f.update(func(m *logMeta) { m.SentSegment, m.SentOffset = segment, offset })
		}
	}
	send(20)
	if again, err := openLog(f.dir); err != nil {
		t.Fatal(err)
	} else {
		f = again
	}
	send(30)

	// The oldest segments go first, never the one a container writes to, and
	// ended logs go after their time.
	old := write("old", 1)
	ended := time.Now().Add(-8 * 24 * time.Hour)
	old.update(func(m *logMeta) { m.EndedAt = &ended })
	removed := pruneLogs([]*logFile{f, old}, 7*24*time.Hour, 10<<20, time.Now())
	if len(removed) != 1 || removed[0] != old {
		t.Errorf("removed %d logs", len(removed))
	}
	if _, err := os.Stat(old.dir); !errors.Is(err, fs.ErrNotExist) {
		t.Error("an old log is still on disk")
	}
	if got, _, _ = f.tail(core.LogQuery{Tail: 1}); len(got) != 1 || number(got[0]) != 29 {
		t.Error("the newest line was deleted")
	}
	if s, _ := f.segments(); len(s) > 2 {
		t.Errorf("%d segments are left over the size limit", len(s))
	}
}
