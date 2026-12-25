package intake

import (
	"regexp"
	"strings"
)

// Tag is what a pull request title asks for.
type Tag struct {
	Bare bool   // [env]: the name comes from the branch
	Name string // [env:<name>], as written; not validated
}

// String is the normal form. Two tags that ask for the same have the same form.
func (t Tag) String() string {
	if t.Bare {
		return "[env]"
	}
	return "[env:" + t.Name + "]"
}

var tagRE = regexp.MustCompile(`(?i)\[\s*env\s*(:[^\[\]]*)?\]`)

// ParseTag finds the first tag of a title. The word env may have any case, and
// spaces inside the brackets do not matter. The name is taken as written.
func ParseTag(title string) (Tag, bool) {
	m := tagRE.FindStringSubmatch(title)
	if m == nil {
		return Tag{}, false
	}
	if m[1] == "" {
		return Tag{Bare: true}, true
	}
	return Tag{Name: strings.TrimSpace(m[1][1:])}, true
}

type Verb string

const (
	VerbUp       Verb = "up"
	VerbJoin     Verb = "join"
	VerbLeave    Verb = "leave"
	VerbRedeploy Verb = "redeploy"
	VerbTest     Verb = "test"
	VerbStatus   Verb = "status"
)

// membership commands decide where a pull request belongs and are recomputed
// on every poll; the others run once.
func (v Verb) membership() bool { return v == VerbUp || v == VerbJoin || v == VerbLeave }

type Command struct {
	Verb Verb   `json:"verb"`
	Name string `json:"name,omitempty"` // join only; may be empty
}

var commandRE = regexp.MustCompile(`^/bento[ \t]+(?:(up|leave|redeploy|test|status)|(join)(?:[ \t]+(\S+))?)[ \t]*$`)

// ParseCommand reads the first line of a comment. Anything that is not exactly
// a command is ordinary text.
func ParseCommand(text string) (Command, bool) {
	line, _, _ := strings.Cut(text, "\n")
	m := commandRE.FindStringSubmatch(strings.TrimSuffix(line, "\r"))
	if m == nil {
		return Command{}, false
	}
	return Command{Verb: Verb(m[1] + m[2]), Name: m[3]}, true
}
