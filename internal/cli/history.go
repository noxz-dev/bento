package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"bento/internal/core"
)

// events prints the newest events and then every new one, until it is interrupted.
func (c *call) events() error {
	tail := c.flags.Int("tail", 20, "`number` of earlier events to begin with")
	var last int64
	resume := false
	c.flags.Func("after", "begin after the event with this `number` instead; 0 prints everything that is still stored", func(s string) error {
		n, err := strconv.ParseUint(s, 10, 63)
		last, resume = int64(n), true
		return err
	})
	args, cl, err := c.begin(0, 1)
	if err != nil {
		return err
	}
	env := ""
	if len(args) == 1 {
		env = args[0]
	}
	if !resume {
		// At least one, because its number is where the stream has to continue.
		recent, err := cl.Timeline(c.ctx, nobody, core.AuditFilter{Env: env, Limit: max(*tail, 1)})
		if err != nil {
			return err
		}
		if len(recent) > 0 {
			last = recent[0].Seq
		}
		slices.Reverse(recent)
		for _, ev := range recent[max(0, len(recent)-max(*tail, 0)):] {
			c.printEvent(ev, env == "")
		}
	}
	stream, err := cl.Events(c.ctx, nobody, env, last)
	if err != nil {
		return err
	}
	for ev := range stream {
		c.printEvent(ev, env == "")
	}
	if c.ctx.Err() != nil {
		return nil
	}
	return core.Errorf(core.ReasonUnauthorized, "the server ended the event stream; your login may have expired")
}

func (c *call) printEvent(ev core.Event, named bool) {
	if c.json {
		c.printJSONLine(ev)
		return
	}
	line := ev.At.Local().Format("15:04:05") + "  "
	if named && ev.EnvName != "" {
		line += ev.EnvName + "  "
	}
	c.say("%s%s", line, what(ev))
}

func what(ev core.Event) string {
	s := ev.Type
	if ev.State != "" {
		s = string(ev.State)
	}
	if ev.Step != "" {
		s += ": " + string(ev.Step)
	}
	if ev.Reason != "" {
		s += " (" + string(ev.Reason) + ")"
	}
	if ev.Message != "" {
		s += "  " + ev.Message
	}
	return s
}

// printJSONLine prints one value per line, for output that has no end.
func (a *App) printJSONLine(v any) {
	_ = json.NewEncoder(a.Out).Encode(v)
}

func (c *call) audit() error {
	var f core.AuditFilter
	c.flags.StringVar(&f.Env, "env", "", "only this `environment`")
	c.flags.StringVar(&f.Actor, "actor", "", "only this `identity`, such as user:ada@example.com")
	c.flags.StringVar(&f.Type, "type", "", "only this `type`: state, revision, job, action, move, admin, sweep or baseline")
	c.flags.Int64Var(&f.Before, "before", 0, "only records before this `number`, to read further back")
	c.flags.IntVar(&f.Limit, "limit", 50, "`number` of records")
	_, cl, err := c.begin(0, 0)
	if err != nil {
		return err
	}
	records, err := cl.Timeline(c.ctx, nobody, f)
	if err != nil {
		return err
	}
	if c.json {
		c.printJSON(records)
		return nil
	}
	var rows [][]string
	for _, ev := range records {
		rows = append(rows, []string{strconv.FormatInt(ev.Seq, 10), ev.At.Local().Format(time.DateTime), ev.Actor, orDash(ev.EnvName), what(ev)})
	}
	c.table([]string{"NUMBER", "TIME", "WHO", "ENVIRONMENT", "WHAT"}, rows)
	return nil
}

func (c *call) revisions() error {
	args, cl, err := c.begin(1, 1)
	if err != nil {
		return err
	}
	revisions, err := cl.Revisions(c.ctx, nobody, args[0])
	if err != nil {
		return err
	}
	if c.json {
		c.printJSON(revisions)
		return nil
	}
	var rows [][]string
	for i, r := range revisions {
		var before map[string]core.Pin
		if i+1 < len(revisions) {
			before = revisions[i+1].Components
		}
		why := r.Cause.Intent
		if r.RollbackOf > 0 {
			why = fmt.Sprintf("%s to %d", why, r.RollbackOf)
		}
		rows = append(rows, []string{strconv.Itoa(r.Number), since(r.CreatedAt), orDash(r.Cause.Actor), why, changed(before, r.Components)})
	}
	c.table([]string{"REVISION", "CREATED", "BY", "WHY", "CHANGED"}, rows)
	return nil
}

// changed names what differs between two revisions. The first one has only its overrides to name.
func changed(before, after map[string]core.Pin) string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(after)) {
		pin := after[name]
		old, had := before[name]
		if before == nil && pin.Override || before != nil && (!had || old.Commit != pin.Commit) {
			out = append(out, name+" "+pin.Commit.Short())
		}
	}
	for _, name := range slices.Sorted(maps.Keys(before)) {
		if _, still := after[name]; !still {
			out = append(out, name+" removed")
		}
	}
	return orDash(strings.Join(out, ", "))
}

func (c *call) confirmSweep() error {
	c.confirmFlag()
	_, cl, err := c.begin(0, 0)
	if err != nil {
		return err
	}
	if err := c.confirm("Let the halted sweep remove everything it reported as left over?"); err != nil {
		return err
	}
	report, err := cl.ConfirmSweep(c.ctx, nobody)
	if err != nil {
		return err
	}
	if c.json {
		c.printJSON(report)
		return nil
	}
	for _, name := range report.Removed {
		c.say("Removed %s", name)
	}
	c.say("%d of %d leftovers are removed.", len(report.Removed), len(report.Orphans))
	if report.Halted {
		c.say("The sweep is halted for the rest. Read its newest entry in the audit log, and confirm it again in an hour.")
	}
	return nil
}

func (c *call) verifyBaseline() error {
	_, cl, err := c.begin(0, 0)
	if err != nil {
		return err
	}
	return c.done(cl.VerifyBaseline(c.ctx, nobody), "The check of the newest main has started. Follow it with bento events %s.", core.MainEnvName)
}

func (c *call) jobReport() error {
	part := c.flags.String("file", "", "only the `file` of this name in the report")
	file := c.flags.String("output", "", "write it to this `file` instead of standard output")
	args, cl, err := c.begin(2, 2)
	if err != nil {
		return err
	}
	name, content := *part, []byte(nil)
	if *part != "" {
		content, err = cl.ReportFile(c.ctx, nobody, args[0], args[1], *part)
	} else {
		name, content, err = cl.JobReport(c.ctx, nobody, args[0], args[1])
	}
	if err != nil {
		return err
	}
	if *file == "" && c.Terminal && !c.json && !isText(content) {
		return c.wrong("%s is not text; write it to a file with --output", clean(name))
	}
	if *file != "" {
		if err := writeReport(c.local(*file), content); err != nil {
			return err
		}
		return c.done(nil, "Wrote %s (%d bytes) to %s.", name, len(content), *file)
	}
	if c.json {
		c.printJSON(map[string]string{"name": name, "content": string(content)})
		return nil
	}
	text := string(content)
	if c.Terminal { // a program under test wrote it
		text = clean(text)
	}
	fmt.Fprint(c.Out, text)
	return nil
}

func isText(content []byte) bool { return utf8.Valid(content) && !bytes.ContainsRune(content, 0) }
