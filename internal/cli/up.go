package cli

import (
	"net/url"
	"path"
	"strings"

	"bento/internal/core"
)

type checkout struct {
	root   string
	repo   core.RepoName
	branch string
	head   core.Commit // local
}

// readCheckout asks Git where this directory comes from.
func (c *call) readCheckout() (checkout, error) {
	git := func(args ...string) (string, error) { return c.Exec(c.ctx, c.Dir, "git", args...) }
	var k checkout
	var err error
	if k.root, err = git("rev-parse", "--show-toplevel"); err != nil {
		return k, core.Wrap(core.ReasonInvalidRequest, err, "run this inside a Git repository")
	}
	remote, err := git("remote", "get-url", "origin")
	if err != nil {
		return k, core.Wrap(core.ReasonInvalidRequest, err, "the repository has no remote named origin")
	}
	k.repo = repoName(remote)
	if k.branch, err = git("symbolic-ref", "--short", "-q", "HEAD"); err != nil || k.branch == "" {
		return k, core.Errorf(core.ReasonInvalidRequest, "no branch is checked out; switch to one first")
	}
	head, err := git("rev-parse", "HEAD")
	k.head = core.Commit(head)
	return k, err
}

// repoName is the last part of a remote address: https://host/Platform/_git/api,
// ssh://git@host/Platform/_git/api and git@host:Platform/api.git are all "api".
func repoName(remote string) core.RepoName {
	remote = strings.TrimSuffix(strings.TrimSuffix(strings.TrimSpace(remote), "/"), ".git")
	name := path.Base(strings.ReplaceAll(remote, ":", "/"))
	if plain, err := url.PathUnescape(name); err == nil {
		name = plain
	}
	return core.RepoName(name)
}

func (c *call) up() error {
	with := repoFlag{}
	c.flags.Var(with, "with", "also use this `repository=branch`; may be repeated")
	modes := repoFlag{}
	c.flags.Var(modes, "mode", "run a dependency on its own server, as `dependency=dedicated`; may be repeated")
	lifetime := c.flags.Duration("lifetime", 0, "how long to keep a new environment")
	f := c.changeFlags(true)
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
	catalog, err := cl.Catalog(c.ctx, nobody)
	if err != nil {
		return err
	}
	repo, ok := knownRepository(catalog, k.repo)
	if !ok {
		return core.Errorf(core.ReasonInvalidRequest, "the repository %q builds no component of the platform; add a .bento folder or a catalog entry for it", k.repo)
	}

	req := core.CreateRequest{Overrides: map[string]core.Override{}, Repositories: map[core.RepoName]string{repo: k.branch}, Lifetime: core.Duration(*lifetime)}
	if len(args) == 1 {
		req.Name, req.Join = args[0], true
	}
	for name, branch := range with {
		other, ok := knownRepository(catalog, core.RepoName(name))
		if !ok {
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
	git := func(args ...string) (string, error) { return c.Exec(c.ctx, c.Dir, "git", args...) }
	out, err := git("ls-remote", "--exit-code", "origin", "refs/heads/"+k.branch)
	if err != nil {
		// Exit code 2 without a message means that the branch is not there.
		return "", core.Wrap(core.ReasonRefNotFound, err, "the branch %q cannot be found on origin; run git push -u origin %s", k.branch, k.branch)
	}
	hash, _, _ := strings.Cut(out, "\t")
	pushed := core.Commit(strings.TrimSpace(hash))
	if status, err := git("status", "--porcelain"); err == nil && status != "" {
		c.warn("%d files have uncommitted changes. They will not be in the environment.", strings.Count(status, "\n")+1)
	}
	if pushed != k.head {
		if ahead, err := git("rev-list", "--count", string(pushed)+"..HEAD"); err != nil {
			c.warn("your branch and origin differ. The environment runs %s from origin.", pushed.Short())
		} else if ahead != "0" {
			c.warn("%s commits are not pushed. The environment runs %s from origin.", ahead, pushed.Short())
		} else {
			c.warn("origin has newer commits than this checkout. The environment runs %s from origin.", pushed.Short())
		}
	}
	return pushed, nil
}

// knownRepository finds the catalog's spelling; Git hosts ignore case.
func knownRepository(cat core.CatalogView, name core.RepoName) (core.RepoName, bool) {
	for _, d := range cat.Components {
		if strings.EqualFold(string(d.Repository), string(name)) {
			return d.Repository, true
		}
	}
	return "", false
}
