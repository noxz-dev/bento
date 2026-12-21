package cli

import (
	"path/filepath"

	"bento/internal/api/wire"
	"bento/internal/catalog"
	"bento/internal/core"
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
		root = args[0]
		if !filepath.IsAbs(root) {
			root = filepath.Join(c.Dir, root)
		}
	}
	name := core.RepoName(*repo)
	if name == "" {
		if remote, err := c.Exec(c.ctx, root, "git", "remote", "get-url", "origin"); err == nil {
			name = repoName(remote)
		}
	}
	components, err := catalog.LoadDir(root, name)
	if err != nil {
		return err
	}
	if len(components) == 0 {
		return core.Errorf(core.ReasonNotFound, "%s has no .bento folder with descriptors; run bento init to write one", root)
	}

	problems := catalog.Lint(components)
	cat, known, err := c.centralCatalog(*file)
	if err != nil {
		return err
	}
	if known {
		merged := map[string]core.Descriptor{}
		for n, d := range cat.Components {
			merged[n] = d
		}
		for n, d := range components {
			merged[n] = d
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
			c.say("%s: %s", orDash(p.Component), p.Message)
		}
		c.say("%d components checked, %d problems.", len(components), len(problems))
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
