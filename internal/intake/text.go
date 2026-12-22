package intake

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"bento/internal/core"
)

// Every comment of bento ends with a signature line. The report has its own,
// so that the adapter finds the one comment it updates.
const (
	signature       = "_Posted by Bento_"
	reportSignature = "_Posted by Bento. This comment is kept up to date._"
)

func signed(text string) string     { return text + "\n\n" + signature }
func reportText(text string) string { return text + "\n\n" + reportSignature }

// own recognises bento's comments by their last line, not by their author:
// the owner of the token may use commands too.
func own(text string) bool {
	last := lastLine(text)
	return last == signature || last == reportSignature
}

func lastLine(text string) string {
	text = strings.TrimSpace(text)
	return strings.TrimSpace(text[strings.LastIndex(text, "\n")+1:])
}

var unsafeRE = regexp.MustCompile("[`|\r\n]+")

// code quotes a value that came from outside, such as a branch name.
func code(s string) string { return "`" + unsafeRE.ReplaceAllString(s, " ") + "`" }

func codes(names []string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = code(n)
	}
	return out
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 200 {
		return string(r[:199]) + "…"
	}
	return s
}

func message(err error) string {
	if e, ok := errors.AsType[*core.Error](err); ok {
		return e.Message
	}
	return "an internal error; see the log of the control service"
}

func sentence(s string) string {
	if s = strings.TrimSpace(s); s != "" && !strings.HasSuffix(s, ".") {
		s += "."
	}
	return s
}

const (
	outputHead = 1500 // of a program's output in a comment, in characters
	outputTail = 500
)

var backticksRE = regexp.MustCompile("`+")

// printed shows what a program wrote as a block that the text cannot end. A
// branch controls it, so it must not look like words of bento.
func printed(output string) string {
	output = strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.TrimSpace(output))
	if output == "" {
		return ""
	}
	if r := []rune(output); len(r) > outputHead+outputTail {
		output = string(r[:outputHead]) + "\n[...]\n" + string(r[len(r)-outputTail:])
	}
	fence := "```"
	for _, run := range backticksRE.FindAllString(output, -1) {
		if len(run) >= len(fence) {
			fence = run + "`"
		}
	}
	return "\n\n" + fence + "text\n" + output + "\n" + fence
}

// explain is the failure and its next step.
func explain(err error) string {
	text := sentence(message(err))
	if e, ok := errors.AsType[*core.Error](err); ok && len(e.Missing) > 0 {
		text += "\n\nMigrations: " + strings.Join(codes(e.Missing), ", ") + "."
	}
	text += printed(core.OutputOf(err))
	return text + "\n\nNext step: " + core.ReasonOf(err).Info().Hint
}

// explainFor adds the environments to give up when the author is over the limit.
func (p *pass) explainFor(pl *pull, g *group) string {
	text := explain(g.err)
	if !core.IsReason(g.err, core.ReasonQuotaExceeded) {
		return text
	}
	owner := pl.author
	if len(g.pulls) > 0 {
		owner = g.pulls[0].author // the first pull request's author becomes the owner
	}
	var owned []string
	for _, e := range p.envs {
		if e.CarriedBy().Same(owner) {
			owned = append(owned, fmt.Sprintf("- [%s](%s)", code(e.Name), p.envURL(e.Name)))
		}
	}
	if len(owned) > 0 {
		text += "\n\nGive up one of these environments:\n" + strings.Join(owned, "\n")
	}
	return text + "\n\nBento creates " + code(g.name) + " by itself once there is room."
}

// describe renders an environment for people: name, state, URLs, problem and
// members. It leaves out everything that changes without meaning, and it never
// contains the login.
func (p *pass) describe(st *core.Status) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Environment [%s](%s) is **%s**.", code(st.Name), p.envURL(st.Name), st.State)
	for _, name := range slices.Sorted(maps.Keys(st.URLs)) {
		fmt.Fprintf(&b, "\n- %s: %s", name, st.URLs[name])
	}
	if len(st.WaitingFor) > 0 {
		fmt.Fprintf(&b, "\n\nWaiting for %s.", strings.Join(codes(st.WaitingFor), ", "))
	}
	if st.QueuePosition > 0 {
		fmt.Fprintf(&b, "\n\nQueued at position %d until memory is free.", st.QueuePosition)
	}
	if st.Reason != "" {
		at := ""
		if st.Step != "" {
			at = " at step " + string(st.Step)
		}
		fmt.Fprintf(&b, "\n\n**Problem%s:** %s", at, sentence(st.Message))
		if st.Problem != nil && len(st.Problem.Missing) > 0 {
			fmt.Fprintf(&b, "\n\nMigrations: %s.", strings.Join(codes(st.Problem.Missing), ", "))
		}
		b.WriteString(printed(st.Output))
		hint := st.Hint
		if hint == "" {
			hint = st.Reason.Info().Hint
		}
		fmt.Fprintf(&b, "\n\nNext step: %s", hint)
	}
	members := slices.Clone(st.Members)
	slices.SortFunc(members, func(a, b core.Member) int { return strings.Compare(a.PRKey.String(), b.PRKey.String()) })
	if len(members) > 0 {
		b.WriteString("\n\n| Pull request | Branch | Commit | Joined by |\n| --- | --- | --- | --- |")
	}
	for _, m := range members {
		pr := m.PRKey.String()
		if m.URL != "" {
			pr = "[" + pr + "](" + m.URL + ")"
		}
		if m.State == core.PRCompleted {
			pr += " (merged)"
		}
		behind := 0
		for _, c := range st.Components {
			if c.Source == "pr:"+m.PRKey.String() {
				behind = max(behind, c.Behind)
			}
		}
		commit := code(m.Head.Short())
		if behind > 0 {
			commit += fmt.Sprintf(" (%d behind main)", behind)
		}
		fmt.Fprintf(&b, "\n| %s | %s | %s | %s |", pr, code(m.Branch), commit, joinedBy[m.JoinedBy])
	}
	return b.String()
}

var joinedBy = map[core.JoinedBy]string{
	core.JoinedByTag: "tag", core.JoinedByComment: "comment", core.JoinedBySuggestion: "suggested join", core.JoinedByCLI: "CLI",
}

func (p *pass) suggestion(key core.PRKey, names []string) string {
	var b strings.Builder
	b.WriteString("You already have an environment. Add this pull request to it?\n")
	for _, n := range names {
		q := url.Values{"env": {n}, "repo": {string(key.Repo)}, "number": {fmt.Sprint(key.Number)}}
		fmt.Fprintf(&b, "\n- %s: [open the dashboard](%s/join?%s) to confirm, or comment `/bento join %s`", code(n), p.controlURL(), q.Encode(), n)
	}
	if len(names) == 1 {
		b.WriteString("\n\nIn a reply to this comment, `/bento join` is enough.")
	}
	b.WriteString("\n\nNothing happens if you ignore this.")
	return b.String()
}

var joinRE = regexp.MustCompile("(?m)^- `[^`]+`: .*`/bento join ([a-z0-9-]+)`$")

// offers returns the environments that the suggestion at the start of a thread names.
func offers(comments []core.PRComment, thread string) []string {
	var out []string
	for _, c := range comments {
		if c.ThreadID == thread && c.ParentID == "" && own(c.Text) {
			for _, m := range joinRE.FindAllStringSubmatch(c.Text, -1) {
				out = append(out, m[1])
			}
		}
	}
	return out
}

func (in *Intake) controlURL() string {
	scheme, std := "https", "443"
	if in.Config.InsecureTLS {
		scheme, std = "http", "80"
	}
	host := in.Config.ControlHost
	if _, port, err := net.SplitHostPort(in.Config.Listen); err == nil && port != std && !strings.Contains(host, ":") {
		host = net.JoinHostPort(host, port)
	}
	return scheme + "://" + host
}

func (in *Intake) envURL(name string) string {
	return in.controlURL() + "/environments/" + url.PathEscape(name)
}
