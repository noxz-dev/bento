package cli

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"

	"bento/internal/core"
)

// clean removes control characters. Branch names and log lines come from other
// people's code and must not control the terminal.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' {
			return r
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}

// printed shows what a program of a branch wrote. The mark on each line keeps it
// from posing as Bento.
func printed(w io.Writer, output string) {
	if output = strings.TrimRight(clean(output), "\n"); output != "" {
		fmt.Fprintf(w, "  the program printed:\n  | %s\n", strings.ReplaceAll(output, "\n", "\n  | "))
	}
}

func (a *App) table(head []string, rows [][]string) {
	w := tabwriter.NewWriter(a.Out, 0, 4, 2, ' ', 0)
	if head != nil {
		fmt.Fprintln(w, strings.Join(head, "\t"))
	}
	for _, r := range rows {
		for i := range r {
			r[i] = strings.Map(func(c rune) rune {
				if c == '\t' || c == '\n' {
					return ' '
				}
				return c
			}, clean(r[i]))
		}
		fmt.Fprintln(w, strings.Join(r, "\t"))
	}
	_ = w.Flush()
}

func (a *App) say(format string, args ...any) {
	fmt.Fprintln(a.Out, clean(fmt.Sprintf(format, args...)))
}
func (a *App) warn(format string, args ...any) {
	fmt.Fprintln(a.Err, "Warning: "+clean(fmt.Sprintf(format, args...)))
}

func size(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n > 0:
		return fmt.Sprintf("%d MB", n>>20)
	}
	return "0"
}

// until and since say a time the way people do.
func until(t *time.Time) string {
	if t == nil {
		return "-"
	}
	d := time.Until(*t)
	if d <= 0 {
		return "now"
	}
	return "in " + span(d)
}

func since(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return span(time.Since(t)) + " ago"
}

func span(d time.Duration) string {
	switch {
	case d >= 48*time.Hour:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	case d >= time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	case d >= time.Minute:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	return fmt.Sprintf("%ds", max(0, int(d.Seconds())))
}

func pairs(m map[string]string, sep string) string {
	var out []string
	for _, k := range slices.Sorted(maps.Keys(m)) {
		out = append(out, k+sep+m[k])
	}
	return strings.Join(out, ", ")
}

func counted(n int, what string) string {
	if n != 1 {
		what += "s"
	}
	return fmt.Sprint(n, " ", what)
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func (a *App) printPlan(p core.Plan) {
	if len(p.Actions) == 0 {
		a.say("Nothing has to change.")
	}
	for _, act := range p.Actions {
		mark := " "
		if act.Destructive {
			mark = "!"
		}
		a.say("%s %-10s %s", mark, act.Step, act.Description)
	}
	if p.DataEffect != "" {
		a.say("! Data: %s", p.DataEffect)
	}
	if p.MemoryBytes > 0 {
		a.say("  Memory reserved afterwards: %s", size(p.MemoryBytes))
	}
	for _, n := range p.Notes {
		a.say("  Note: %s", n)
	}
	for _, pr := range p.Problems {
		a.say("! %s: %s %s", pr.Reason, pr.Message, pr.Reason.Info().Hint)
	}
}

// printOthers says who else is hit, before a question that asks for a confirmation.
func (c *call) printOthers(res core.ChangeResult) {
	if c.json || len(res.Others) == 0 {
		return
	}
	var names []string
	for _, id := range res.Others {
		names = append(names, name(id))
	}
	c.say("! It also has work of %s", strings.Join(names, ", "))
}

func (a *App) printStatus(st core.Status) {
	line := fmt.Sprintf("%s is %s (revision %d)", st.Name, st.State, st.Revision)
	if st.QueuePosition > 0 {
		line += fmt.Sprintf(", number %d in the queue", st.QueuePosition)
	}
	a.say("%s", line)
	if st.Reason != "" {
		a.say("  %s at step %s: %s", st.Reason, st.Step, st.Message)
		printed(a.Out, st.Output)
		if st.Hint != "" {
			a.say("  %s", st.Hint)
		}
	}
	if len(st.WaitingFor) > 0 {
		a.say("  Waiting for the images of %s", strings.Join(st.WaitingFor, ", "))
	}
	for _, name := range slices.Sorted(maps.Keys(st.URLs)) {
		a.say("  %s: %s", name, st.URLs[name])
	}
	if l := st.Login; l != nil {
		if l.Username != "" {
			a.say("  Login: %s / %s", l.Username, l.Password)
		}
		if l.Token != "" {
			a.say("  Test token: %s", l.Token)
		}
	}
}
