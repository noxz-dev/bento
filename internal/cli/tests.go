package cli

import (
	"fmt"
	"strings"
	"time"

	"bento/internal/core"
)

// test runs the test jobs of an environment again and waits for the verdict.
func (c *call) test() error {
	noWait := c.flags.Bool("no-wait", false, "return as soon as the request is taken")
	args, cl, err := c.begin(1, 1)
	if err != nil {
		return err
	}
	v, err := cl.Retest(c.ctx, nobody, args[0])
	if err != nil {
		return err
	}
	if !*noWait && !c.json {
		fmt.Fprintf(c.Err, "The tests of revision %d run again.\n", v.Revision)
	}
	last := ""
	for failures := 0; !*noWait && !v.Final(); {
		if !c.json && v.Summary != last {
			last = v.Summary
			fmt.Fprintln(c.Err, clean(last)+".")
		}
		select {
		case <-c.ctx.Done():
			return c.ctx.Err()
		case <-time.After(followEvery):
		}
		st, err := cl.Describe(c.ctx, nobody, args[0])
		if err != nil {
			if failures++; !retriable(err) || failures > 30 {
				return err
			}
			continue
		}
		if st.Tests == nil { // a push took the jobs away meanwhile
			return core.Errorf(core.ReasonConflict, "no job tests the newest revision of %s any more", args[0])
		}
		failures, v = 0, *st.Tests
	}
	if c.json {
		c.printJSON(v)
	} else {
		c.printTests(v)
	}
	if v.State == core.TestsFailed {
		return exitError(1)
	}
	return nil
}

// printTests shows the cases that did not pass, with the first line of their message.
func (c *call) printTests(v core.Verdict) {
	c.say("  Tests %s: %s", v.State, clean(v.Summary))
	for _, j := range v.Jobs {
		for _, t := range j.Cases {
			line, _, _ := strings.Cut(t.Message, "\n")
			if line != "" {
				line = ": " + line
			}
			c.say("    %s  %s%s (%s, run %s)", strings.ReplaceAll(t.Result, "_", " "), clean(t.CaseID.String()), clean(line), j.Job, t.Run)
			for _, name := range t.Files {
				c.say("      file: %s", clean(name))
			}
		}
		if j.MoreCases > 0 {
			c.say("    and %d more in %s", j.MoreCases, j.Job)
		}
	}
}
