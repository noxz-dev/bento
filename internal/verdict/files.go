package verdict

import (
	"archive/tar"
	"bytes"
	"io"
	"io/fs"
	"path"
	"slices"
	"strings"
	"unicode"

	"bento/internal/core"
)

// Bounds on the files that a verdict names. The report always has all of them.
const (
	maxFiles     = 1000 // looked at in one report
	maxCaseFiles = 10
	maxJobFiles  = 50 // of a job, that no case names
	maxFileName  = 250
	maxPath      = 500 // of an attachment, which has the directories of the container in front
)

// Files lists the files in a stored report by name: one, or those in a tar.
func Files(name string, raw []byte) []string {
	if !packed(name) {
		if !listable(name) {
			return nil
		}
		return []string{name}
	}
	var out []string
	seen := map[string]bool{}
	eachFile(raw, func(h *tar.Header, _ io.Reader) bool {
		if listable(h.Name) && !seen[h.Name] {
			seen[h.Name] = true
			out = append(out, h.Name)
		}
		return len(out) < maxFiles
	})
	return out
}

// File returns the content of one of these files. The name is only compared with
// those in the report, so it leads nowhere else.
func File(name string, raw []byte, want string) (content []byte, ok bool) {
	if !listable(want) {
		return nil, false
	}
	if !packed(name) {
		return raw, want == name
	}
	eachFile(raw, func(h *tar.Header, in io.Reader) bool {
		if h.Name != want {
			return true
		}
		body, err := io.ReadAll(in)
		content, ok = body, err == nil
		return false // of two with one name it is always the first
	})
	return content, ok
}

func packed(name string) bool { return strings.HasSuffix(name, ".tar") }

// eachFile calls do for every plain file of a tar until it returns false. One that
// claims to be larger than the whole archive is left out: a sparse file could
// unpack to more than any memory.
func eachFile(raw []byte, do func(h *tar.Header, in io.Reader) bool) {
	for tr := tar.NewReader(bytes.NewReader(raw)); ; {
		h, err := tr.Next()
		if err != nil {
			return // the end, or as far as it can be read
		}
		if h.Typeflag == tar.TypeReg && h.Size <= int64(len(raw)) && !do(h, tr) {
			return
		}
	}
}

// listable: people and programs can be shown the name, and it stays below the
// directory in which somebody unpacks the report.
func listable(name string) bool {
	return len(name) <= maxFileName && fs.ValidPath(name) && name != "." &&
		!strings.ContainsFunc(name, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) })
}

// attachments returns the paths in the marks that Playwright, the Jenkins plugin
// and others write into the output of a case: [[ATTACHMENT|path]].
func attachments(text []byte) []string {
	var out []string
	for len(out) < maxCaseFiles {
		_, rest, ok := bytes.Cut(text, []byte("[[ATTACHMENT|"))
		if !ok {
			break
		}
		line, _, _ := bytes.Cut(rest[:min(len(rest), maxPath)], []byte("\n"))
		if p, _, ok := bytes.Cut(line, []byte("]]")); ok {
			out = append(out, strings.TrimSpace(string(p)))
		}
		text = rest
	}
	return out
}

// index finds the file of a report that a path in the container means.
type index struct {
	names map[string]bool
	ends  map[string]string // every end of a name -> the name, or "" when several have it
}

func indexOf(names []string) index {
	x := index{map[string]bool{}, map[string]string{}}
	for _, name := range names {
		x.names[name] = true
		for end := name; end != ""; _, end, _ = strings.Cut(end, "/") {
			if _, taken := x.ends[end]; taken {
				x.ends[end] = ""
			} else {
				x.ends[end] = name
			}
		}
	}
	return x
}

// find looks from the directory of the JUnit file first. Else one of both must be
// the end of the other: the report directory is mounted somewhere in the
// container, and a test tool may write paths below its own directory. A path that
// could mean several files means none.
func (x index) find(junit, p string) string {
	if !path.IsAbs(p) {
		if name := path.Join(path.Dir(junit), p); x.names[name] {
			return name
		}
	}
	p = strings.TrimLeft(path.Clean("/"+p), "/")
	for end := p; end != ""; _, end, _ = strings.Cut(end, "/") {
		if x.names[end] {
			return end
		}
	}
	return x.ends[p]
}

// claim turns the paths that a case names into files of the report.
func (r *Report) claim(x index, junit string, c *testCase) {
	var found []string
	for _, p := range c.files {
		if name := x.find(junit, p); name != "" && !slices.Contains(found, name) {
			found = append(found, name)
			r.claimed[name] = true
		}
	}
	c.files = found
}

// unclaimed are the files that no case names.
func (r Report) unclaimed() []core.TestFile {
	var out []core.TestFile
	for _, name := range r.files {
		if !r.claimed[name] {
			out = append(out, core.TestFile{Run: r.run, Name: name})
		}
	}
	return out
}
