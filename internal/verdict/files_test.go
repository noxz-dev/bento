package verdict_test

import (
	"archive/tar"
	"bytes"
	"fmt"
	"maps"
	"runtime"
	"slices"
	"strings"
	"testing"

	"bento/internal/core"
	"bento/internal/verdict"
)

// archive packs files in the given order: name, content, name, content...
func archive(t *testing.T, files ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	for i := 0; i < len(files); i += 2 {
		if err := w.WriteHeader(&tar.Header{Name: files[i], Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(files[i+1]))}); err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(files[i+1]))
	}
	_ = w.Close()
	return buf.Bytes()
}

// attach is a failed case with marks in its output.
func attach(name string, paths ...string) string {
	out := ""
	for _, p := range paths {
		out += "\n[[ATTACHMENT|" + p + "]]\n"
	}
	return fmt.Sprintf(`<testcase classname="c" name=%q><failure message="no"/><system-out><![CDATA[%s]]></system-out></testcase>`, name, out)
}

func TestFilesOfACase(t *testing.T) {
	for name, tt := range map[string]struct {
		junit, path string
		others      []string // beside the JUnit file
		want        string
	}{
		"beside the JUnit file":                    {"junit.xml", "login.png", []string{"login.png", "old/login.png"}, "login.png"},
		"relative to the JUnit file":               {"out/junit.xml", "../shots/login.png", []string{"shots/login.png", "x/shots/login.png"}, "shots/login.png"},
		"absolute in the container":                {"junit.xml", "/bento/report/shots/login.png", []string{"shots/login.png"}, "shots/login.png"},
		"the longest end wins":                     {"junit.xml", "/work/a/shots/login.png", []string{"login.png", "a/shots/login.png", "shots/login.png"}, "a/shots/login.png"},
		"relative to a directory of the test tool": {"junit.xml", "login/failed-1.png", []string{"results/login/failed-1.png", "results/cart/failed-1.png"}, "results/login/failed-1.png"},
		"out of the report":                        {"junit.xml", "../../../../results/login.png", []string{"results/login.png"}, "results/login.png"},
		"of another case":                          {"junit.xml", "/work/results/login/failed-1.png", []string{"results/cart/failed-1.png"}, ""},
		"one of several":                           {"junit.xml", "failed-1.png", []string{"login/failed-1.png", "cart/failed-1.png"}, ""},
		"not in the report":                        {"junit.xml", "/etc/passwd", []string{"login.png"}, ""},
		"the end of a name but not of a directory": {"junit.xml", "in.png", []string{"login.png"}, ""},
		"nothing":                  {"junit.xml", "", []string{"login.png"}, ""},
		"with spaces and brackets": {"junit.xml", " my [first] shot.png ", []string{"my [first] shot.png"}, "my [first] shot.png"},
	} {
		t.Run(name, func(t *testing.T) {
			files := []string{tt.junit, string(suite(attach("a", tt.path), ok("b")))}
			for _, o := range tt.others {
				files = append(files, o, "x")
			}
			got := verdict.Judge("e2e", nil, verdict.Read(run("7", 1), "report.tar", archive(t, files...)))
			if file := strings.Join(got.Cases[0].Files, ","); file != tt.want {
				t.Errorf("the case has %q, want %q", file, tt.want)
			}
			var rest []core.TestFile
			for _, o := range tt.others {
				if o != tt.want {
					rest = append(rest, core.TestFile{Run: "7", Name: o})
				}
			}
			if !slices.Equal(got.Files, rest) {
				t.Errorf("unclaimed %v, want %v", got.Files, rest)
			}
		})
	}
}

func TestFilesOfTheRuns(t *testing.T) {
	// The marks may stand after a lot of output, in both streams and in a case that passed.
	junit := `<testsuite><testcase name="a"><failure/><system-out>` + strings.Repeat("noise\n", 50_000) + `[[ATTACHMENT|a.png]]</system-out><system-err>[[ATTACHMENT|a.txt]] [[ATTACHMENT|a.png]]</system-err></testcase>
<testcase name="b"><system-out>[[ATTACHMENT|b.png]]</system-out></testcase><system-out>[[ATTACHMENT|trace.zip]]</system-out></testsuite>`
	first := verdict.Read(run("1", 1), "report.tar", archive(t, "junit.xml", junit, "a.png", "1", "a.txt", "1", "b.png", "1", "trace.zip", "1", "coverage.xml", "<coverage/>"))
	second := verdict.Read(run("2", 1), "report.txt", []byte("out of memory"))
	got := verdict.Judge("e2e", nil, first, second)
	if c := got.Cases[0]; c.Run != "1" || !slices.Equal(c.Files, []string{"a.png", "a.txt"}) {
		t.Errorf("the case has %v of run %s", c.Files, c.Run)
	}
	if want := []core.TestFile{{Run: "1", Name: "trace.zip"}, {Run: "1", Name: "coverage.xml"}, {Run: "2", Name: "report.txt"}}; !slices.Equal(got.Files, want) {
		t.Errorf("unclaimed %v", got.Files)
	}
	if got := verdict.Judge("e2e", nil, verdict.Read(run("1", 0), "junit.xml", suite(ok("a")))); got.Files != nil {
		t.Errorf("the JUnit file itself is listed: %v", got.Files)
	}
}

func TestBoundsOfFiles(t *testing.T) {
	var files, paths []string
	for i := range 3000 {
		name := fmt.Sprintf("shots/%d.png", i)
		files, paths = append(files, name, "x"), append(paths, name)
	}
	got := verdict.Judge("e2e", nil, verdict.Read(run("1", 1), "report.tar", archive(t, append(files, "junit.xml", string(suite(attach("a", paths...))))...)))
	if len(got.Cases[0].Files) != 10 || len(got.Files) != 50 || got.MoreFiles != 940 {
		t.Errorf("%d of the case, %d of the run and %d more", len(got.Cases[0].Files), len(got.Files), got.MoreFiles)
	}
}

func TestFile(t *testing.T) {
	raw := archive(t, "a.txt", "first", "shots/a.png", "png", "a.txt", "second", "../up.txt", "x", "/abs.txt", "x", "turn\u202egnp.exe", "x", strings.Repeat("n", 251), "x", "line\nbreak", "x")
	if got := verdict.Files("report.tar", raw); !slices.Equal(got, []string{"a.txt", "shots/a.png"}) {
		t.Errorf("files %q", got)
	}
	for name, want := range map[string]string{"a.txt": "first", "shots/a.png": "png"} {
		if got, ok := verdict.File("report.tar", raw, name); !ok || string(got) != want {
			t.Errorf("%s: %q %v", name, got, ok)
		}
	}
	for _, name := range []string{"", ".", "shots", "shots/", "./a.txt", "a.png", "../up.txt", "/abs.txt", "shots/../a.txt", "/etc/passwd", "line\nbreak", "report.tar"} {
		if got, ok := verdict.File("report.tar", raw, name); ok {
			t.Errorf("%q leads to %q", name, got)
		}
	}
	if got, ok := verdict.File("junit.xml", []byte("<x/>"), "junit.xml"); !ok || string(got) != "<x/>" {
		t.Errorf("a report of one file: %q %v", got, ok)
	}
	if _, ok := verdict.File("junit.xml", []byte("<x/>"), "other.xml"); ok {
		t.Error("a report of one file has another one")
	}
}

// sparse is a tar whose only file is a hole of the given size.
func sparse(name string, size int64) []byte {
	var buf bytes.Buffer
	records := map[string]string{"GNU.sparse.major": "0", "GNU.sparse.minor": "1", "GNU.sparse.name": name, "GNU.sparse.size": fmt.Sprint(size), "GNU.sparse.map": fmt.Sprintf("%d,0", size), "GNU.sparse.numblocks": "1"}
	body := ""
	for _, k := range slices.Sorted(maps.Keys(records)) {
		line := " " + k + "=" + records[k] + "\n"
		n := len(line) + 2
		if len(fmt.Sprint(n)) > 2 {
			n++
		}
		body += fmt.Sprint(n) + line
	}
	w := tar.NewWriter(&buf)
	_ = w.WriteHeader(&tar.Header{Name: "placeholder", Typeflag: tar.TypeReg, Size: int64(len(body))})
	_, _ = w.Write([]byte(body))
	_ = w.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644})
	_ = w.Close()
	raw := buf.Bytes()
	raw[156] = tar.TypeXHeader // tar.Writer refuses to write these records
	return resum(raw)
}

// resum makes the checksum of the first header right again.
func resum(raw []byte) []byte {
	copy(raw[148:156], "        ")
	sum := 0
	for _, b := range raw[:512] {
		sum += int(b)
	}
	copy(raw[148:156], fmt.Sprintf("%06o\x00 ", sum))
	return raw
}

func TestHostileArchives(t *testing.T) {
	links := func() []byte {
		var buf bytes.Buffer
		w := tar.NewWriter(&buf)
		for _, h := range []*tar.Header{
			{Name: "soft", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}, {Name: "hard", Typeflag: tar.TypeLink, Linkname: "a.txt"},
			{Name: "device", Typeflag: tar.TypeChar}, {Name: "dir/", Typeflag: tar.TypeDir},
		} {
			_ = w.WriteHeader(h)
		}
		_ = w.Close()
		return buf.Bytes()
	}()
	huge := archive(t, "huge", "x")
	copy(huge[124:136], []byte{0x80, 0, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0}) // a size of a terabyte
	if h, err := tar.NewReader(bytes.NewReader(resum(huge))).Next(); err != nil || h.Size != 1<<40 {
		t.Fatalf("the test does not claim a huge size: %+v %v", h, err)
	}
	hole := sparse("hole", 1<<40)
	if h, err := tar.NewReader(bytes.NewReader(hole)).Next(); err != nil || h.Name != "hole" || h.Size != 1<<40 {
		t.Fatalf("the test does not make a sparse file: %+v %v", h, err)
	}
	for name, raw := range map[string][]byte{"links": links, "a huge size": huge, "a hole": hole, "noise": bytes.Repeat([]byte{0xff}, 5000), "nothing": nil} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		if got := verdict.Files("report.tar", raw); len(got) > 0 {
			t.Errorf("%s: lists %q", name, got)
		}
		for _, file := range []string{"soft", "hard", "device", "dir", "huge", "hole", "/etc/passwd"} {
			if got, ok := verdict.File("report.tar", raw, file); ok {
				t.Errorf("%s: %s has %d bytes", name, file, len(got))
			}
		}
		runtime.ReadMemStats(&after)
		if used := after.TotalAlloc - before.TotalAlloc; used > 10<<20 {
			t.Errorf("%s: %d bytes of memory", name, used)
		}
	}
}
