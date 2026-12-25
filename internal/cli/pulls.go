package cli

import (
	"slices"
	"strings"

	"bento/internal/core"
)

func (c *call) pullList() error {
	mine := c.flags.Bool("mine", false, "only your own")
	free := c.flags.Bool("free", false, "only those that are in no environment")
	if _, err := c.parse(0, 0); err != nil {
		return err
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	all, err := cl.PullRequests(c.ctx, nobody)
	if err != nil {
		return err
	}
	all.PullRequests = slices.DeleteFunc(all.PullRequests, func(p core.PullRequestView) bool {
		return *mine && !p.Mine || *free && p.Environment != nil
	})
	if c.json {
		c.printJSON(all)
		return nil
	}
	if len(all.Unread) > 0 {
		var repos []string
		for _, r := range all.Unread {
			repos = append(repos, string(r))
		}
		c.warn("Bento could not read %s. This list may be old or incomplete.", strings.Join(repos, ", "))
	}
	if len(all.PullRequests) == 0 {
		c.say("There are no such open pull requests.")
		return nil
	}
	var rows [][]string
	for _, p := range all.PullRequests {
		env := "-"
		if p.Environment != nil {
			env = p.Environment.Name + " (" + string(p.Environment.State) + ")"
		}
		title := p.Title
		if p.Draft {
			title = "Draft: " + title
		}
		rows = append(rows, []string{p.PRKey.String(), title, p.Branch, name(p.Author), env})
	}
	c.table([]string{"PULL REQUEST", "TITLE", "BRANCH", "AUTHOR", "ENVIRONMENT"}, rows)
	return nil
}

func (c *call) pullUp() error {
	into := c.flags.String("name", "", "name of the environment; one that exists gets the pull requests added")
	data := c.flags.String("data", "", "start a new environment with this saved `data`")
	f := c.changeFlags()
	args, err := c.parse(1, 50)
	if err != nil {
		return err
	}
	req := core.CreateRequest{Name: *into, Join: *into != "", Overrides: map[string]core.Override{}, Data: *data}
	for _, arg := range args {
		key, err := core.ParsePRKey(arg)
		if err != nil {
			return err
		}
		req.PullRequests = append(req.PullRequests, key)
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	req.DryRun = true
	plan, err := cl.Create(c.ctx, nobody, req)
	if err != nil {
		return err
	}
	if !c.json {
		c.say("%s: %s", plan.Name, strings.Join(args, ", "))
		c.printPlan(plan.Plan)
	}
	if *f.dryRun {
		if c.json {
			c.printJSON(plan)
		}
		return nil
	}
	req.DryRun = false
	res, err := cl.Create(c.ctx, nobody, req)
	if err != nil {
		return err
	}
	if *f.noWait {
		if c.json {
			c.printJSON(res)
		}
		return nil
	}
	return c.settle(res, nil, f)
}

func (c *call) pullLeave() error {
	f := c.changeFlags()
	args, err := c.parse(2, 2)
	if err != nil {
		return err
	}
	key, err := core.ParsePRKey(args[1])
	if err != nil {
		return err
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	res, err := cl.LeavePullRequest(c.ctx, nobody, args[0], key, *f.dryRun)
	return c.settle(res, err, f)
}
