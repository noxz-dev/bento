// Package verdict reads the reports of test jobs and judges them next to those
// of main. Beside fetching a report from the blob store it does no input or output.
package verdict

import (
	"archive/tar"
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"bento/internal/core"
)

// Bounds on what a branch can make bento keep.
const (
	maxCases   = 10_000
	maxName    = 200  // characters of a class and of a name
	maxMessage = 1000 // characters
	maxDetails = 4000 // characters
	maxSeconds = 7 * 24 * 60 * 60
)

type result int

// In the order in which one wins over the other when a report names a case twice.
const (
	skipped result = iota
	passed
	failed
)

type testCase struct {
	result  result
	message string
	details string // what the report says beyond the message
	seconds *float64
	files   []string // that it names
	entries int      // that the report has under this name
}

// Report is what one run of a job says about each case.
type Report struct {
	run   string
	order []core.CaseID
	cases map[core.CaseID]testCase
	cut   bool // there were more than maxCases
	// files are those beside the JUnit reports, and claimed those that a case names.
	files   []string
	claimed map[string]bool
	stored  bool // there is a report, whatever it is
	junit   bool // a file in it is one of JUnit
}

func (r *Report) add(id core.CaseID, c testCase) {
	old, known := r.cases[id]
	if !known && len(r.order) >= maxCases && id != overflow && id != wholeJob {
		// A failure beyond the bound must not get lost.
		r.cut, id = true, overflow
		old, known = r.cases[id]
	}
	if !known {
		r.order = append(r.order, id)
	}
	entries := old.entries + 1
	if known && c.result <= old.result {
		c = old
	}
	c.entries = entries
	r.cases[id] = c
}

func (r *Report) anyFailed() bool {
	for _, c := range r.cases {
		if c.result == failed {
			return true
		}
	}
	return false
}

var errNotJUnit = errors.New("not a JUnit report")

// read adds the cases and files of a stored report: one file, or a tar of several.
func (r *Report) read(name string, raw []byte) {
	r.files, r.claimed, r.stored = Files(name, raw), map[string]bool{}, true
	files := indexOf(r.files)
	var all []entry
	defer func() { r.addAll(all) }()
	junit := func(name string, raw []byte) {
		entries, err := walk(raw)
		if err != nil {
			return
		}
		for i := range entries {
			r.claim(files, name, &entries[i].c)
		}
		all = append(all, entries...)
		r.junit = true
		r.files = slices.DeleteFunc(r.files, func(f string) bool { return f == name })
	}
	if !packed(name) {
		junit(name, raw)
		return
	}
	budget := int64(len(raw)) // many files that are all sparse
	eachFile(raw, func(h *tar.Header, in io.Reader) bool {
		if h.Size > budget || !strings.HasSuffix(strings.ToLower(h.Name), ".xml") {
			return true
		}
		budget -= h.Size
		if file, err := io.ReadAll(in); err == nil {
			junit(h.Name, file)
		}
		return true
	})
}

// entry is a testcase as a file has it.
type entry struct {
	class, name string
	host        string // hostname of its suite
	c           testCase
}

// addAll adds the cases of all files. Playwright gives a test the same class and
// name in each of its projects, which are mostly browsers, and tells them apart only
// by the hostname of the suite. Others write the name of the machine there, which
// differs in every container, so it counts only for a class that has the same case
// under two of them.
func (r *Report) addAll(all []entry) {
	hosts := map[core.CaseID]string{}
	several := map[string]bool{} // by class
	for _, e := range all {
		id := identity(e.class, e.name)
		if host, known := hosts[id]; known && host != e.host {
			several[id.Class] = true
		} else if !known {
			hosts[id] = e.host
		}
	}
	for _, e := range all {
		id := identity(e.class, e.name)
		if several[id.Class] && e.host != "" {
			id = identity("["+e.host+"] "+e.class, e.name)
		}
		r.add(id, e.c)
	}
}

// walk returns every testcase of a file, or an error when it is not a whole JUnit
// report. It keeps its own stack, so that a deeply nested file costs memory in
// proportion to its size and no more.
func walk(raw []byte) ([]entry, error) {
	d := xml.NewDecoder(bytes.NewReader(legal(raw)))
	// By now the text is UTF-8, whatever the file says about itself.
	d.CharsetReader = func(_ string, in io.Reader) (io.Reader, error) { return in, nil }
	var all []entry
	var suites, hosts []string // names and hostnames of the open suites
	root := false
	for {
		token, err := d.Token()
		if errors.Is(err, io.EOF) && root {
			return all, nil
		}
		if err != nil {
			return nil, err
		}
		switch t := token.(type) {
		case xml.StartElement:
			switch name := t.Name.Local; {
			case name == "testsuites" || name == "testsuite":
				root = true
				suites = append(suites, cmp.Or(attr(t, "name"), last(suites)))
				hosts = append(hosts, cmp.Or(clean(attr(t, "hostname"), false), last(hosts)))
			case !root:
				return nil, errNotJUnit
			case name == "testcase":
				c, err := readCase(d)
				if err != nil {
					return nil, err
				}
				c.seconds = seconds(attr(t, "time"))
				all = append(all, entry{cmp.Or(attr(t, "classname"), last(suites)), attr(t, "name"), last(hosts), c})
			default:
				if err := d.Skip(); err != nil {
					return nil, err
				}
			}
		case xml.EndElement:
			suites, hosts = suites[:len(suites)-1], hosts[:len(hosts)-1] // the only elements that are left open
		}
	}
}

// readCase reads to the end of a testcase element.
func readCase(d *xml.Decoder) (testCase, error) {
	c := testCase{result: passed}
	for {
		token, err := d.Token()
		if err != nil {
			return c, err
		}
		switch t := token.(type) {
		case xml.EndElement:
			return c, nil
		case xml.StartElement:
			if t.Name.Local == "system-out" || t.Name.Local == "system-err" {
				found, err := readAttachments(d)
				if err != nil {
					return c, err
				}
				c.files = append(c.files, found[:min(len(found), maxCaseFiles-len(c.files))]...)
				continue
			}
			text, err := readText(d)
			if err != nil {
				return c, err
			}
			switch t.Name.Local {
			case "failure", "error":
				if c.result != failed {
					c.result, c.message, c.details = failed, message(t, text), clip(layout(text), maxDetails)
				}
				if clean(c.details, true) == c.message {
					c.details = ""
				}
			case "skipped":
				if c.result == passed {
					c.result, c.message = skipped, message(t, text)
				}
			}
		}
	}
}

func message(t xml.StartElement, text string) string {
	return clip(clean(cmp.Or(strings.TrimSpace(attr(t, "message")), text), true), maxMessage)
}

// thousands is how some tools write a long time: 1,234.5
var thousands = regexp.MustCompile(`^[1-9][0-9]{0,2}(,[0-9]{3})+(\.[0-9]+)?$`)

// seconds reads the time of a case. It is nil for what no run can have taken.
func seconds(s string) *float64 {
	s = strings.TrimSpace(s)
	if thousands.MatchString(s) {
		s = strings.ReplaceAll(s, ",", "")
	}
	n, err := strconv.ParseFloat(s, 64)
	if err != nil || !(n >= 0 && n <= maxSeconds) { // not a number is neither
		return nil
	}
	return &n
}

// readText returns the beginning of the text in an element and reads to its end.
func readText(d *xml.Decoder) (string, error) {
	var b strings.Builder
	err := eachText(d, func(t []byte) {
		if b.Len() < 8*maxMessage {
			b.Write(t[:min(len(t), 8*maxMessage)])
		}
	})
	return strings.TrimSpace(b.String()), err
}

// readAttachments looks through the whole output of a case, because the marks are
// often at its end.
func readAttachments(d *xml.Decoder) ([]string, error) {
	var out []string
	err := eachText(d, func(t []byte) {
		if len(out) < maxCaseFiles {
			out = append(out, attachments(t)...)
		}
	})
	return out, err
}

// eachText reads to the end of an element and calls do for the text in it.
func eachText(d *xml.Decoder, do func([]byte)) error {
	for depth := 1; depth > 0; {
		token, err := d.Token()
		if err != nil {
			return err
		}
		switch t := token.(type) {
		case xml.StartElement:
			depth++
		case xml.EndElement:
			depth--
		case xml.CharData:
			do(t)
		}
	}
	return nil
}

func attr(t xml.StartElement, name string) string {
	for _, a := range t.Attr {
		if a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

func last(s []string) string {
	if len(s) == 0 {
		return ""
	}
	return s[len(s)-1]
}

func identity(class, name string) core.CaseID {
	return core.CaseID{Class: shorten(clean(class, false)), Name: cmp.Or(shorten(clean(name, false)), "a case without a name")}
}

// shorten keeps long names apart by a hash of the whole.
func shorten(s string) string {
	if utf8.RuneCountInString(s) <= maxName {
		return s
	}
	sum := sha256.Sum256([]byte(s))
	return string([]rune(s)[:maxName-10]) + "~" + hex.EncodeToString(sum[:4])
}

func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

// clean removes what no reader sees, such as terminal colours and marks that turn
// the direction of the text, and joins white space. With lines, line breaks stay.
func clean(s string, lines bool) string {
	var out []string
	for line := range strings.Lines(colours.ReplaceAllString(s, "")) {
		if line = strings.Join(strings.Fields(visible(line)), " "); line != "" {
			out = append(out, line)
		}
	}
	if lines {
		return strings.Join(out, "\n")
	}
	return strings.Join(out, " ")
}

// layout cleans a text and leaves its lines and their indentation as they are.
func layout(s string) string {
	var out []string
	for line := range strings.Lines(colours.ReplaceAllString(s, "")) {
		out = append(out, strings.TrimRight(visible(strings.ReplaceAll(line, "\t", "    ")), " "))
	}
	return strings.Join(out, "\n")
}

func visible(line string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r):
			return -1
		}
		return r
	}, line)
}

var (
	colours   = regexp.MustCompile("(\uFFFD|#x1B)\\[[0-9;]*m")
	character = regexp.MustCompile(`&#(x[0-9A-Fa-f]{1,8}|[0-9]{1,8});`)
)

// legal replaces the characters that XML forbids and test tools write all the
// same, mostly terminal colours. The decoder would refuse the whole report.
func legal(raw []byte) []byte {
	raw = bytes.Map(func(r rune) rune {
		if forbidden(int64(r)) {
			return utf8.RuneError
		}
		return r
	}, raw)
	return character.ReplaceAllFunc(raw, func(ref []byte) []byte {
		digits, base := string(ref[2:len(ref)-1]), 10
		if digits[0] == 'x' {
			digits, base = digits[1:], 16
		}
		if n, err := strconv.ParseInt(digits, base, 64); err != nil || forbidden(n) {
			return []byte(string(utf8.RuneError))
		}
		return ref
	})
}

func forbidden(r int64) bool {
	return r < ' ' && r != '\t' && r != '\n' && r != '\r' || r > unicode.MaxRune || !utf8.ValidRune(rune(r)) || r == 0xFFFE || r == 0xFFFF
}
