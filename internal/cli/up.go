package cli

import (
	"strings"

	"bento/internal/core"
	gitcheckout "bento/internal/provider/checkout"
)

type checkout struct {
	root   string
	repo   core.RepoName
	branch string
	head   core.Commit // local
}

func (c *call) git(args ...string) (string, error) { return c.Exec(c.ctx, c.Dir, "git", args...) }

// repository asks Git where this directory comes from. Inside a repository, root
// is set also when there is an error.
func (c *call) repository() (checkout, error) {
	var k checkout
	var err error
	if k.root, err = c.git("rev-parse", "--show-toplevel"); err != nil {
		return k, advise("Run this inside a Git repository.", core.Wrap(core.ReasonInvalidRequest, err, "this folder belongs to no Git repository"))
	}
	remote, err := c.git("remote", "get-url", "origin")
	if err != nil {
		return k, advise("Add it with git remote add origin <address>.", core.Wrap(core.ReasonInvalidRequest, err, "the repository has no remote named origin"))
	}
	k.repo = gitcheckout.RepoName(remote)
	return k, nil
}

// readCheckout also reads the branch and its commit.
func (c *call) readCheckout() (checkout, error) {
	k, err := c.repository()
	if err != nil {
		return k, err
	}
	if k.branch, err = c.git("symbolic-ref", "--short", "-q", "HEAD"); err != nil {
		return k, advise("Switch to a branch first.", core.Errorf(core.ReasonInvalidRequest, "no branch is checked out"))
	}
	head, err := c.git("rev-parse", "HEAD")
	k.head = core.Commit(head)
	return k, err
}

func (c *call) up() error {
	with := repoFlag{}
	c.flags.Var(with, "with", "also use this `repository=branch`; may be repeated")
	modes := repoFlag{}
	c.flags.Var(modes, "mode", "run a dependency on its own server, as `dependency=dedicated`; may be repeated")
	lifetime := c.flags.Duration("lifetime", 0, "how long to keep a new environment")
	data := c.flags.String("data", "", "start a new environment with this saved `data`")
	f := c.changeFlags()
	args, err := c.parse(0, 1)
	if err != nil {
		return err
	}
	k, err := c.readCheckout()
	if err != nil {
		return err
	}
	pushed, err := c.pushedCommit(k)
	if err != nil {
		return err
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	view, err := cl.Catalog(c.ctx, nobody)
	if err != nil {
		return err
	}
	catalog := core.Catalog{Components: view.Components}
	repo, ok := catalog.Repository(k.repo)
	if !ok {
		if view.Incomplete != "" {
			return incomplete(view, k.repo)
		}
		return advise("Add a .bento folder with bento init, or a catalog entry.", core.Errorf(core.ReasonInvalidRequest, "the repository %q builds no component of the platform", k.repo))
	}

	req := core.CreateRequest{Overrides: map[string]core.Override{}, Repositories: map[core.RepoName]string{repo: k.branch}, Lifetime: core.Duration(*lifetime), Data: *data}
	if len(args) == 1 {
		req.Name, req.Join = args[0], true
	}
	for name, branch := range with {
		other, ok := catalog.Repository(core.RepoName(name))
		if !ok {
			if view.Incomplete != "" {
				return incomplete(view, core.RepoName(name))
			}
			return core.Errorf(core.ReasonInvalidRequest, "the catalog has no repository %q", name)
		}
		req.Repositories[other] = branch
	}
	for name, mode := range modes {
		if req.Dependencies == nil {
			req.Dependencies = map[string]core.Mode{}
		}
		req.Dependencies[name] = core.Mode(mode)
	}

	req.DryRun = true
	plan, err := cl.Create(c.ctx, nobody, req)
	if err != nil {
		return err
	}
	if !c.json {
		c.say("%s: %s at %s", plan.Name, k.branch, pushed.Short())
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
	st, done, err := c.follow(res.Name, map[core.RepoName]core.Commit{repo: pushed}, *f.timeout)
	if err != nil {
		return err
	}
	return c.report(st, done)
}

// pushedCommit is what Bento will find on the Git host. It warns about
// everything on this machine that will be missing from the environment.
func (c *call) pushedCommit(k checkout) (core.Commit, error) {
	out, err := c.git("ls-remote", "origin", "refs/heads/"+k.branch)
	if err != nil {
		return "", advise("Check that git fetch origin works here.", core.Errorf(core.ReasonGitUnavailable, "origin cannot be asked for the branch %q: %v", k.branch, err))
	}
	if out == "" {
		return "", core.Errorf(core.ReasonRefNotFound, "the branch %q is not on origin; run git push -u origin %s", k.branch, k.branch)
	}
	hash, _, _ := strings.Cut(out, "\t")
	pushed := core.Commit(strings.TrimSpace(hash))
	if status, err := c.git("status", "--porcelain"); err == nil && status != "" {
		c.warn("%d files have uncommitted changes. They will not be in the environment.", strings.Count(status, "\n")+1)
	}
	if pushed != k.head {
		if ahead, err := c.git("rev-list", "--count", string(pushed)+"..HEAD"); err != nil {
			c.warn("your branch and origin differ. The environment runs %s from origin.", pushed.Short())
		} else if ahead != "0" {
			c.warn("%s commits are not pushed. The environment runs %s from origin.", ahead, pushed.Short())
		} else {
			c.warn("origin has newer commits than this checkout. The environment runs %s from origin.", pushed.Short())
		}
	}
	return pushed, nil
}

// incomplete is the error for a repository that a .bento folder on main may describe.
func incomplete(cat core.CatalogView, repo core.RepoName) error {
	return advise("Repeat the command when main can be read, or add a catalog entry.", core.Errorf(core.ReasonGitUnavailable, "the catalog has no component of the repository %q, and the .bento folders on main cannot be read: %s", repo, cat.Incomplete))
}
