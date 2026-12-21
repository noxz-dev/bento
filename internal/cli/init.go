package cli

import (
	"cmp"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"

	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/importer"
)

// init has two uses. Inside a repository it writes the .bento folder. With
// --compose, or outside a repository, it drafts the files of a new server.
func (c *call) init() error {
	compose := c.flags.String("compose", "", "Compose `file` of the platform, to draft the server's catalog from")
	nginx := c.flags.String("nginx", "", "nginx config `file` of the platform's gateway")
	dir := c.flags.String("dir", c.path("/etc/bento"), "`directory` for the server's config and catalog")
	file := c.flags.String("catalog", "", "central catalog `file` to write a repository's folder from")
	settings := requiredSettings()
	for i := range settings {
		s := &settings[i]
		c.flags.StringVar(&s.value, s.flag, "", s.question)
	}
	if _, err := c.parse(0, 0); err != nil {
		return err
	}
	if *compose == "" && settings[0].value == "" {
		if k, err := c.readCheckout(); err == nil {
			return c.initRepository(k, *file)
		}
	}
	return c.initServer(*dir, *compose, *nginx, settings)
}

func (c *call) initRepository(k checkout, file string) error {
	cat, known, err := c.centralCatalog(file)
	if err != nil {
		return err
	}
	if !known {
		return core.Errorf(core.ReasonUnauthorized, "the folder is written from the central catalog, so sign in first or name the file with --catalog")
	}
	repo := k.repo
	if r, ok := knownRepository(core.CatalogView{Components: cat.Components}, repo); ok {
		repo = r
	}
	files, err := importer.WriteFolder(k.root, cat, repo)
	if err != nil {
		return err
	}
	if c.json {
		c.printJSON(map[string]any{"files": files})
		return nil
	}
	for _, f := range files {
		c.say("Wrote %s", f)
	}
	c.say("Commit the folder on a branch and run bento up there to try it.")
	return nil
}

type setting struct {
	flag, question, preset, value string
}

func requiredSettings() []setting {
	return []setting{
		{flag: "base-domain", question: "Base domain of the environments, such as envs.example.internal"},
		{flag: "cert", question: "Wildcard certificate file", preset: "/etc/bento/tls.crt"},
		{flag: "key", question: "Private key file of the certificate", preset: "/etc/bento/tls.key"},
		{flag: "git-url", question: "Azure DevOps project address, such as https://devops.example.internal/Platform"},
		{flag: "git-token-file", question: "File with the Git access token", preset: "/etc/bento/git-token"},
		{flag: "registry", question: "Registry address, such as registry.internal/platform"},
		{flag: "registry-token-file", question: "File with the registry token", preset: "/etc/bento/registry-token"},
	}
}

func (c *call) initServer(dir, compose, nginx string, settings []setting) error {
	configFile, catalogFile := filepath.Join(c.local(dir), "bento.yaml"), filepath.Join(c.local(dir), "catalog.yaml")
	for _, f := range []string{configFile, catalogFile} {
		if _, err := os.Lstat(f); err == nil {
			return core.Errorf(core.ReasonConflict, "%s exists already; bento init never overwrites a file", f)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	values := map[string]string{}
	for _, s := range settings {
		if s.value == "" && c.Interactive {
			question := s.question
			if s.preset != "" {
				question += " [" + s.preset + "]"
			}
			answer, err := c.ask(question + ":")
			if err != nil {
				return err
			}
			s.value = answer
		}
		if s.value = cmp.Or(s.value, s.preset); s.value == "" {
			return c.wrong("--%s is required", s.flag)
		}
		values[s.flag] = s.value
	}
	if compose == "" && c.Interactive {
		var err error
		if compose, err = c.ask("Compose file of the platform, empty to start with an empty catalog:"); err != nil {
			return err
		}
	}

	draft, err := c.draft(compose, nginx, values["registry"])
	if err != nil {
		return err
	}
	cfg, err := yaml.Marshal(config.Config{
		BaseDomain:  values["base-domain"],
		Certificate: config.Certificate{Cert: values["cert"], Key: values["key"]},
		Git:         config.Git{Kind: "azuredevops", URL: values["git-url"], TokenFile: values["git-token-file"]},
		Registry:    config.Registry{URL: values["registry"], TokenFile: values["registry-token-file"]},
	})
	if err != nil {
		return err
	}
	limits, err := draft.LimitsYAML()
	if err != nil {
		return err
	}
	content, err := draft.CatalogYAML()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(configFile), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(catalogFile, content, 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(configFile, append(cfg, limits...), 0o644); err != nil {
		return err
	}
	if _, err := config.Load(configFile); err != nil {
		return err
	}

	if c.json {
		c.printJSON(map[string]any{"config": configFile, "catalog": catalogFile, "questions": draft.Questions})
		return nil
	}
	c.say("Wrote %s and %s.", configFile, catalogFile)
	if len(draft.Questions) > 0 {
		c.say("\nThe import could not decide %d things. They are marked with QUESTION in the catalog:", len(draft.Questions))
		for _, q := range draft.Questions {
			c.say("  %s: %s", cmp.Or(q.Component, "platform"), q.Text)
		}
	}
	c.say("\nNext:")
	for _, f := range []string{"git-token-file", "registry-token-file", "cert", "key"} {
		if _, err := os.Stat(c.local(values[f])); err != nil {
			c.say("  Create %s", values[f])
		}
	}
	c.say("  Point *.%s and bento.%s at this server", values["base-domain"], values["base-domain"])
	c.say("  Review the catalog, then run bento doctor and bento install")
	return nil
}

func (c *call) draft(compose, nginx, registry string) (importer.Draft, error) {
	if compose == "" {
		return importer.Draft{Catalog: core.Catalog{Components: map[string]core.Descriptor{}, Dependencies: map[string]core.Dependency{}}}, nil
	}
	in := importer.Input{Registry: registry, NginxPath: nginx}
	var err error
	if in.Compose, err = os.ReadFile(c.local(compose)); err != nil {
		return importer.Draft{}, err
	}
	if nginx != "" {
		if in.Nginx, err = os.ReadFile(c.local(nginx)); err != nil {
			return importer.Draft{}, err
		}
	}
	return importer.Import(in)
}

func (a *App) local(p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(a.Dir, p)
}
