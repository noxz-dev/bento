package cli

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"bento/internal/core"
)

var nobody core.Identity // the token says who the caller is

func (c *call) ls() error {
	mine := c.flags.Bool("mine", false, "only environments you own")
	if _, err := c.parse(0, 0); err != nil {
		return err
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	envs, err := cl.List(c.ctx, nobody)
	if err != nil {
		return err
	}
	if *mine {
		envs = slices.DeleteFunc(envs, func(e core.Summary) bool { return e.Role != core.RoleOwner })
	}
	if c.json {
		c.printJSON(envs)
		return nil
	}
	if len(envs) == 0 {
		c.say("There are no environments. Run %s up in a repository to create one.", c.prog())
		return nil
	}
	var rows [][]string
	for _, e := range envs {
		state := string(e.State)
		if e.Problem != nil {
			state += " (" + string(e.Problem.Reason) + ")"
		}
		var urls []string
		for _, k := range slices.Sorted(maps.Keys(e.URLs)) {
			urls = append(urls, e.URLs[k])
		}
		rows = append(rows, []string{e.Name, state, e.Owner.ID, orDash(pairs(e.Branches, "=")), until(e.ExpiresAt), orDash(strings.Join(urls, " "))})
	}
	c.table([]string{"NAME", "STATE", "OWNER", "BRANCHES", "EXPIRES", "URL"}, rows)
	return nil
}

func (c *call) describe() error {
	args, err := c.parse(1, 1)
	if err != nil {
		return err
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	st, err := cl.Describe(c.ctx, nobody, args[0])
	if err != nil {
		return err
	}
	if c.json {
		c.printJSON(st)
		return nil
	}
	c.printStatus(st)
	var owners []string
	for _, o := range st.Owners {
		owners = append(owners, name(o))
	}
	c.say("  Owners: %s", strings.Join(owners, ", "))
	c.say("  Created %s, expires %s", since(st.CreatedAt), until(st.ExpiresAt))
	if len(st.OldCatalog) > 0 {
		c.say("  Older catalog: %s (bento refresh %s takes the present one)", strings.Join(st.OldCatalog, ", "), st.Name)
	}
	if len(st.Behind) > 0 {
		c.say("  Behind main: %s", strings.Join(st.Behind, ", "))
	}
	for _, m := range st.Members {
		c.say("  Pull request %s: %s", m.PRKey, m.Title)
	}
	c.say("")
	var rows [][]string
	for _, name := range slices.Sorted(maps.Keys(st.Components)) {
		k := st.Components[name]
		state := k.State
		if k.ExitCode != nil && *k.ExitCode != 0 {
			state += fmt.Sprintf(" (exit %d)", *k.ExitCode)
		}
		memory := "-" // nothing runs, or nobody measured it yet
		if k.Memory > 0 {
			memory = size(k.Memory) + " of " + size(k.Limit)
		}
		rows = append(rows, []string{name, state, k.Commit.Short(), orDash(k.Ref), k.Source, memory})
	}
	c.table([]string{"COMPONENT", "STATE", "COMMIT", "REF", "SOURCE", "MEMORY"}, rows)
	return nil
}

// ---- waiting ----------------------------------------------------------------

const (
	waitStep       = 10 * time.Second // short enough to show progress
	defaultTimeout = 30 * time.Minute
)

// follow waits until the environment has settled at the commits and prints each
// change on the way. done is false when the time ran out.
func (c *call) follow(name string, commits map[core.RepoName]core.Commit, timeout time.Duration) (st core.Status, done bool, err error) {
	cl, err := c.client()
	if err != nil {
		return st, false, err
	}
	deadline := time.Now().Add(timeout)
	last, failures := "", 0
	for {
		step := min(waitStep, time.Until(deadline))
		if step <= 0 {
			return st, false, nil
		}
		res, err := cl.Wait(c.ctx, nobody, name, core.WaitRequest{Commits: commits, Timeout: core.Duration(step)})
		if err != nil {
			// The control service restarts within seconds, and the environment does not care.
			if failures++; !retriable(err) || failures > 10 || c.ctx.Err() != nil {
				return st, false, err
			}
			select {
			case <-c.ctx.Done():
				return st, false, c.ctx.Err()
			case <-time.After(3 * time.Second):
			}
			continue
		}
		failures, st = 0, res.Status
		if res.Done {
			return st, true, nil
		}
		if now := progress(st); now != last && !c.json {
			fmt.Fprintln(c.Err, clean(now))
			last = now
		}
	}
}

func retriable(err error) bool {
	r := core.ReasonOf(err)
	return r == core.ReasonInternal || r == core.ReasonRateLimited || r.Info().HTTP == 503
}

func progress(st core.Status) string {
	s := string(st.State)
	if st.Step != "" {
		s += ": " + string(st.Step)
	}
	if st.QueuePosition > 0 {
		s += fmt.Sprintf(", number %d in the queue for memory", st.QueuePosition)
	}
	if len(st.WaitingFor) > 0 {
		s += ", waiting for the images of " + strings.Join(st.WaitingFor, ", ")
	}
	return s
}

// report prints the outcome of a wait and turns it into an exit code.
func (c *call) report(st core.Status, done bool) error {
	if c.json {
		c.printJSON(core.WaitResult{Done: done, Status: st})
	} else {
		c.printStatus(st)
		if !done {
			c.say("It is still working. Run %s wait %s to keep waiting.", c.prog(), st.Name)
		}
	}
	switch {
	case !done:
		return exitError(3)
	case st.State == core.StateFailed || st.Reason != "":
		return exitError(1)
	}
	return nil
}

type repoFlag map[string]string // name=value, may be repeated

func (f repoFlag) String() string { return "" }
func (f repoFlag) Set(s string) error {
	k, v, ok := strings.Cut(s, "=")
	if !ok || k == "" || v == "" {
		return errors.New("want name=value")
	}
	f[k] = v
	return nil
}

func (c *call) wait() error {
	commits := repoFlag{}
	c.flags.Var(commits, "commit", "wait for this `repository=commit`; may be repeated")
	timeout := c.flags.Duration("timeout", defaultTimeout, "how long to wait")
	args, err := c.parse(1, 1)
	if err != nil {
		return err
	}
	want := map[core.RepoName]core.Commit{}
	for repo, commit := range commits {
		want[core.RepoName(repo)] = core.Commit(commit)
	}
	st, done, err := c.follow(args[0], want, *timeout)
	if err != nil {
		return err
	}
	return c.report(st, done)
}

// ---- changes ----------------------------------------------------------------

type changeFlags struct {
	dryRun, noWait *bool
	timeout        *time.Duration
}

// dryRunFlag is for changes that do not wait for a result.
func (c *call) dryRunFlag() *bool {
	return c.flags.Bool("dry-run", false, "print the plan and change nothing")
}

// checked prints the result of a dry run. A change that touches no container has no plan.
func (c *call) checked(res core.ChangeResult) error {
	switch {
	case c.json:
		c.printJSON(res)
	case len(res.Plan.Actions) > 0:
		c.printPlan(res.Plan)
	default:
		c.say("This would be accepted. Nothing was changed.")
	}
	return nil
}

func (c *call) changeFlags() changeFlags {
	f := changeFlags{noWait: c.flags.Bool("no-wait", false, "return as soon as the change is accepted"), timeout: c.flags.Duration("timeout", defaultTimeout, "how long to wait"), dryRun: c.dryRunFlag()}
	return f
}

// settle prints a change and waits for it.
func (c *call) settle(res core.ChangeResult, err error, f changeFlags) error {
	if err != nil {
		return err
	}
	if *f.dryRun || *f.noWait {
		if c.json {
			c.printJSON(res)
			return nil
		}
		c.printPlan(res.Plan)
		return nil
	}
	st, done, err := c.follow(res.Name, nil, *f.timeout)
	if err != nil {
		return err
	}
	return c.report(st, done)
}

func (c *call) redeploy() error {
	refresh := c.flags.Bool("refresh", false, "also move the baseline to the newest verified main")
	skipJobs := c.flags.Bool("skip-job-wait", false, "do not wait for running on-demand jobs")
	f := c.changeFlags()
	args, err := c.parse(1, 2)
	if err != nil {
		return err
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	req := core.RedeployRequest{RefreshBaseline: *refresh, SkipJobWait: *skipJobs, DryRun: *f.dryRun}
	if len(args) == 2 {
		req.Component = args[1]
	}
	res, err := cl.Redeploy(c.ctx, nobody, args[0], req)
	return c.settle(res, err, f)
}

func (c *call) refresh() error {
	f := c.changeFlags()
	args, err := c.parse(1, 1)
	if err != nil {
		return err
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	res, err := cl.Refresh(c.ctx, nobody, args[0], *f.dryRun)
	return c.settle(res, err, f)
}

func (c *call) rollback() error {
	c.confirmFlag()
	f := c.changeFlags()
	args, err := c.parse(2, 2)
	if err != nil {
		return err
	}
	revision, err := strconv.Atoi(args[1])
	if err != nil || revision < 1 {
		return c.wrong("the revision must be a number")
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	res, err := cl.Rollback(c.ctx, nobody, args[0], revision, core.ConfirmRequest{Confirm: c.yes, DryRun: *f.dryRun})
	if refused := (*core.Error)(nil); errors.As(err, &refused) && refused.Reason == core.ReasonConfirmNeeded {
		if err := c.confirm(refused.Message + ". Roll back?"); err != nil {
			return err
		}
		res, err = cl.Rollback(c.ctx, nobody, args[0], revision, core.ConfirmRequest{Confirm: true})
	}
	return c.settle(res, err, f)
}

func (c *call) stop() error {
	dryRun := c.dryRunFlag()
	args, err := c.parse(1, 1)
	if err != nil {
		return err
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	res, err := cl.Stop(c.ctx, nobody, args[0], *dryRun)
	if err != nil {
		return err
	}
	if *dryRun {
		return c.checked(res)
	}
	if c.json {
		c.printJSON(res)
		return nil
	}
	c.say("%s is stopping. Its data is kept; %s start %s brings it back.", args[0], c.prog(), args[0])
	return nil
}

func (c *call) start() error {
	f := c.changeFlags()
	args, err := c.parse(1, 1)
	if err != nil {
		return err
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	res, err := cl.Start(c.ctx, nobody, args[0], *f.dryRun)
	return c.settle(res, err, f)
}

func (c *call) resetData() error {
	c.confirmFlag()
	f := c.changeFlags()
	args, err := c.parse(1, 1)
	if err != nil {
		return err
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	plan, err := cl.ResetData(c.ctx, nobody, args[0], core.ConfirmRequest{DryRun: true})
	if err != nil || *f.dryRun {
		return c.settle(plan, err, f)
	}
	if !c.json {
		c.printPlan(plan.Plan)
	}
	if err := c.confirm("All data of " + args[0] + " will be lost. Reset it?"); err != nil {
		return err
	}
	res, err := cl.ResetData(c.ctx, nobody, args[0], core.ConfirmRequest{Confirm: true})
	return c.settle(res, err, f)
}

func (c *call) rm() error {
	c.confirmFlag()
	dryRun := c.flags.Bool("dry-run", false, "print the plan and change nothing")
	args, err := c.parse(1, 1)
	if err != nil {
		return err
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	plan, err := cl.Destroy(c.ctx, nobody, args[0], core.ConfirmRequest{DryRun: true})
	if err != nil {
		return err
	}
	if *dryRun && c.json {
		c.printJSON(plan)
		return nil
	}
	if !c.json {
		c.printPlan(plan.Plan)
	}
	if *dryRun {
		return nil
	}
	if err := c.confirm("Remove " + args[0] + " and all its data?"); err != nil {
		return err
	}
	res, err := cl.Destroy(c.ctx, nobody, args[0], core.ConfirmRequest{Confirm: true})
	if err != nil {
		return err
	}
	if c.json {
		c.printJSON(res)
		return nil
	}
	c.say("%s is being removed.", args[0])
	return nil
}

func (c *call) extend() error {
	dryRun := c.dryRunFlag()
	args, err := c.parse(2, 2)
	if err != nil {
		return err
	}
	by, err := time.ParseDuration(args[1])
	if err != nil || by <= 0 {
		return c.wrong("%q is not a duration such as 24h", args[1])
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	res, err := cl.Extend(c.ctx, nobody, args[0], core.Duration(by), *dryRun)
	if err != nil {
		return err
	}
	if *dryRun {
		return c.checked(res)
	}
	if c.json {
		c.printJSON(res)
		return nil
	}
	st, err := cl.Describe(c.ctx, nobody, args[0])
	if err != nil {
		return err
	}
	c.say("%s expires %s.", args[0], until(st.ExpiresAt))
	return nil
}

// owners shows or replaces the owners. The first one's quota counts the environment.
func (c *call) owners() error {
	dryRun := c.dryRunFlag()
	args, err := c.parse(1, 50)
	if err != nil {
		return err
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	st, err := cl.Describe(c.ctx, nobody, args[0])
	if err != nil {
		return err
	}
	if len(args) > 1 {
		var owners []core.Identity
		for _, arg := range args[1:] {
			id, ok := identity(arg)
			if !ok {
				return c.wrong("%q is not an owner; write ada@example.com for a person and agent:name for an agent", arg)
			}
			// The one who is an owner already keeps the person responsible for it.
			if i := slices.IndexFunc(st.Owners, id.Same); i >= 0 {
				id = st.Owners[i]
			}
			owners = append(owners, id)
		}
		res, err := cl.SetOwners(c.ctx, nobody, args[0], owners, *dryRun)
		if err != nil {
			return err
		}
		if *dryRun {
			return c.checked(res)
		}
		if c.json {
			c.printJSON(res)
			return nil
		}
		st.Owners = owners
	}
	if c.json {
		c.printJSON(st.Owners)
		return nil
	}
	for _, o := range st.Owners {
		c.say("%s", name(o))
	}
	return nil
}

func identity(s string) (core.Identity, bool) {
	if id, ok := strings.CutPrefix(s, "agent:"); ok {
		return core.Identity{Kind: core.IdentityAgent, ID: id}, id != ""
	}
	id := strings.ToLower(strings.TrimPrefix(s, "user:"))
	return core.Identity{Kind: core.IdentityUser, ID: id}, id != "" && !strings.Contains(id, ":")
}

// name is how identity reads an owner back.
func name(id core.Identity) string {
	if id.Kind == core.IdentityUser {
		return id.ID
	}
	return id.String()
}
