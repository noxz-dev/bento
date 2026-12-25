package cli

import (
	"maps"
	"slices"
	"strings"

	"bento/internal/api/wire"
	"bento/internal/catalog"
	"bento/internal/core"
	gitcheckout "bento/internal/provider/checkout"
)

// lint checks a repository's .bento folder. With a catalog, from a file or from
// the server, it also checks what the folder refers to.
func (c *call) lint() error {
	file := c.flags.String("catalog", "", "central catalog `file`; the server's catalog when left out")
	registry := c.flags.String("registry", "", "`address` that images have to come from")
	baseDomain := c.flags.String("base-domain", "envs.example.internal", "base `domain`, to check the length of hostnames")
	repo := c.flags.String("repository", "", "`name` of the repository; read from Git when left out")
	args, err := c.parse(0, 1)
	if err != nil {
		return err
	}
	root := c.Dir
	if len(args) == 1 {
		root = c.local(args[0])
	}
	name := core.RepoName(*repo)
	if name == "" {
		if remote, err := c.Exec(c.ctx, root, "git", "remote", "get-url", "origin"); err == nil {
			name = gitcheckout.RepoName(remote)
		}
	}
	components, err := catalog.LoadDir(root, name)
	if err != nil {
		return err
	}
	if len(components) == 0 {
		return advise("Run bento init to write one.", core.Errorf(core.ReasonNotFound, "%s has no .bento folder with descriptors", root))
	}

	problems := catalog.Lint(components)
	cat, known, err := c.centralCatalog(*file)
	if err != nil {
		return err
	}
	if known {
		for _, name := range slices.Sorted(maps.Keys(cat.Shared())) {
			if s := cat.Components[name].Shared; s != nil && s.SignIn != "" && s.Redeem == "" && !c.json {
				c.warn("the catalog's shared service %s has sign_in but no redeem, so nobody can sign in to Bento through it (auth.kind shared)", name)
			}
		}
		for _, name := range slices.Sorted(maps.Keys(components)) {
			if brokers := catalog.Brokers(components[name], cat); components[name].Sleep != nil && len(brokers) > 0 && !c.json {
				c.warn("%s sleeps and needs %s; messages do not wake it, so they stay in the queue until the next request", name, strings.Join(brokers, ", "))
			}
		}
		merged := map[string]core.Descriptor{}
		maps.Copy(merged, cat.Components)
		maps.Copy(merged, components)
		for _, name := range slices.Sorted(maps.Keys(components)) {
			if unknown := catalog.UnknownCovers(components[name], merged); len(unknown) > 0 && !c.json {
				c.warn("%s: verify.covers names %s, which the catalog does not have", name, strings.Join(unknown, ", "))
			}
		}
		for _, p := range catalog.Validate(merged, cat, *registry, *baseDomain) {
			if _, mine := components[p.Component]; mine || p.Component == "" {
				problems = append(problems, p)
			}
		}
	} else if !c.json {
		c.warn("no catalog to check against; dependencies and services were not checked. Sign in with bento login or use --catalog")
	}
	if c.json {
		out := []wire.Error{}
		for _, p := range problems {
			out = append(out, wire.Of(p))
		}
		c.printJSON(map[string]any{"components": len(components), "problems": out})
	} else {
		for _, p := range problems {
			c.say("%s", p.Message) // begins with the component
		}
		c.say("%s checked, %s.", counted(len(components), "component"), counted(len(problems), "problem"))
	}
	if len(problems) > 0 {
		return exitError(1)
	}
	return nil
}

// centralCatalog reads the catalog from a file, else from the server when there
// is a login. known is false when there is neither.
func (c *call) centralCatalog(file string) (cat core.Catalog, known bool, err error) {
	if file != "" {
		cat, err = catalog.LoadCentral(file)
		return cat, err == nil, err
	}
	cl, err := c.client()
	if err != nil {
		return cat, false, nil
	}
	view, err := cl.Catalog(c.ctx, nobody)
	if core.IsReason(err, core.ReasonUnauthorized) {
		return cat, false, nil
	}
	return core.Catalog{Components: view.Components, Dependencies: view.Dependencies}, err == nil, err
}
