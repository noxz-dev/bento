package cli

import (
	"fmt"
	"os"
	"time"

	"bento/internal/core"
)

const followEvery = 2 * time.Second

func (c *call) logs() error {
	tail := c.flags.Int("tail", core.DefaultLogLines, "`number` of newest lines")
	sinceFlag := c.flags.String("since", "", "only lines after this `time`, such as 10m or 2027-01-31T14:00:00Z")
	untilFlag := c.flags.String("until", "", "only lines before this `time`")
	instance := c.flags.String("instance", "", "an earlier container, by its `id`")
	revision := c.flags.Int("revision", 0, "the container of this revision")
	instances := c.flags.Bool("instances", false, "list the containers there are logs of")
	follow := c.flags.Bool("f", false, "keep printing new lines")
	args, err := c.parse(2, 2)
	if err != nil {
		return err
	}
	env, component := args[0], args[1]
	cl, err := c.client()
	if err != nil {
		return err
	}
	if *instances {
		list, err := cl.LogInstances(c.ctx, nobody, env, component)
		if err != nil {
			return err
		}
		if c.json {
			c.printJSON(list)
			return nil
		}
		var rows [][]string
		for _, i := range list {
			ended := "running"
			if i.EndedAt != nil {
				ended = since(*i.EndedAt)
			}
			rows = append(rows, []string{i.ID, fmt.Sprint(i.Revision), since(i.StartedAt), ended})
		}
		c.table([]string{"INSTANCE", "REVISION", "STARTED", "ENDED"}, rows)
		return nil
	}
	req := core.LogsRequest{Component: component, Instance: *instance, Revision: *revision, Tail: *tail}
	if req.Since, err = moment(*sinceFlag); err == nil {
		req.Until, err = moment(*untilFlag)
	}
	if err != nil {
		return c.wrong("%s", err)
	}
	page, err := cl.Logs(c.ctx, nobody, env, req)
	if err != nil {
		return err
	}
	if c.json && !*follow {
		c.printJSON(page)
		return nil
	}
	if page.Truncated && !c.json {
		c.warn("older lines are left out; use --since, --until or --tail")
	}
	for {
		for _, l := range page.Lines {
			if c.json {
				c.printJSONLine(l)
			} else {
				c.printLine(l)
			}
			req.Since = l.At.Add(time.Nanosecond)
		}
		if !*follow {
			return nil
		}
		select {
		case <-c.ctx.Done():
			return nil
		case <-time.After(followEvery):
		}
		req.Tail = core.MaxLogLines
		if page, err = cl.Logs(c.ctx, nobody, env, req); err != nil && !retriable(err) {
			return err
		}
		if page.Truncated {
			c.warn("more lines came at once than the server returns; some lines are left out here")
		}
	}
}

func (c *call) printLine(l core.LogLine) {
	text := l.Text
	if c.Terminal {
		text = clean(text)
	}
	fmt.Fprintln(c.Out, l.At.Local().Format("15:04:05.000"), text)
}

// moment reads "10m" as ten minutes ago, or an absolute time.
func moment(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	if d, err := time.ParseDuration(s); err == nil {
		return time.Now().Add(-d), nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return t, fmt.Errorf("%q is neither a duration such as 10m nor a time such as 2027-01-31T14:00:00Z", s)
	}
	return t, nil
}

func (c *call) jobRun() error {
	params := repoFlag{}
	c.flags.Var(params, "param", "pass `name=value` as BENTO_PARAM_<NAME>; may be repeated")
	commit := c.flags.String("commit", "", "use the job's image of this `commit`")
	report := c.flags.String("report", "", "write the job's report to this `file`")
	noWait := c.flags.Bool("no-wait", false, "return as soon as the job runs")
	args, err := c.parse(2, 2)
	if err != nil {
		return err
	}
	if *report != "" && *noWait {
		return c.wrong("--report needs the end of the job, so it does not go with --no-wait")
	}
	env := args[0]
	cl, err := c.client()
	if err != nil {
		return err
	}
	run, err := cl.RunJob(c.ctx, nobody, env, core.RunJobRequest{Component: args[1], Commit: core.Commit(*commit), Params: params})
	if err != nil {
		return err
	}
	if !c.json {
		fmt.Fprintf(c.Err, "Job %s started, run %s.\n", args[1], run.ID)
	}
	for failures := 0; !*noWait && run.State == core.JobRunning; {
		select {
		case <-c.ctx.Done():
			return c.ctx.Err()
		case <-time.After(followEvery):
		}
		next, err := cl.JobRun(c.ctx, nobody, env, run.ID)
		if err != nil {
			if failures++; !retriable(err) || failures > 30 {
				return err
			}
			continue
		}
		failures, run = 0, next
	}
	if *report != "" && run.ReportRef == "" {
		c.warn("the job left no report, so %s was not written", *report)
	} else if *report != "" {
		_, content, err := cl.JobReport(c.ctx, nobody, env, run.ID)
		if err != nil {
			return err
		}
		if err := writeReport(c.local(*report), content); err != nil {
			return err
		}
	}
	if c.json {
		c.printJSON(run)
	} else if run.State != core.JobRunning {
		if page, err := cl.Logs(c.ctx, nobody, env, core.LogsRequest{Component: run.Component, Instance: run.LogRef, Tail: core.DefaultLogLines}); err == nil {
			for _, l := range page.Lines {
				c.printLine(l)
			}
		} else {
			c.warn("the job's log cannot be read: %v", err)
		}
		c.say("%s %s%s", run.Component, run.State, took(run))
	}
	if run.State != core.JobRunning && run.State != core.JobSucceeded {
		return exitError(1)
	}
	return nil
}

func writeReport(path string, content []byte) error { return os.WriteFile(path, content, 0o644) }

func took(run core.JobRun) string {
	out := ""
	if run.ExitCode != nil {
		out += fmt.Sprintf(" with exit code %d", *run.ExitCode)
	}
	if run.FinishedAt != nil {
		out += " after " + run.FinishedAt.Sub(run.StartedAt).Round(time.Second).String()
	}
	return out
}

func (c *call) jobList() error {
	args, cl, err := c.begin(1, 1)
	if err != nil {
		return err
	}
	runs, err := cl.JobRuns(c.ctx, nobody, args[0])
	if err != nil {
		return err
	}
	if c.json {
		c.printJSON(runs)
		return nil
	}
	var rows [][]string
	for _, r := range runs {
		rows = append(rows, []string{r.ID, r.Component, r.State + took(r), r.Commit.Short(), since(r.StartedAt), r.Actor})
	}
	c.table([]string{"RUN", "JOB", "RESULT", "COMMIT", "STARTED", "BY"}, rows)
	return nil
}
