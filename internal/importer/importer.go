// Package importer drafts a central catalog from the files a platform already
// has: a Compose file and an nginx config. Whatever it cannot decide becomes a
// question in the draft; it never guesses silently.
package importer

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"bento/internal/catalog"
	"bento/internal/config"
	"bento/internal/core"
)

type Input struct {
	Compose   []byte
	Nginx     []byte // optional
	NginxPath string // path of the nginx config as the user named it
	Registry  string // registry.url; images have to come from there
}

// Question is something a person has to decide. Component is empty for a
// question about the whole platform.
type Question struct {
	Component string `json:"component,omitempty"`
	Text      string `json:"text"`
}

type Draft struct {
	Catalog   core.Catalog
	Limits    map[string]config.LimitEntry // for limits.components of the config
	Questions []Question
}

// Import reads the files and drafts a catalog. A variable that looks like a
// secret is neither copied to the draft nor repeated in a question.
func Import(in Input) (Draft, error) {
	var file struct {
		Services map[string]fields    `yaml:"services"`
		Rest     map[string]yaml.Node `yaml:",inline"`
	}
	if err := yaml.Unmarshal(in.Compose, &file); err != nil {
		return Draft{}, core.Wrap(core.ReasonInvalidRequest, err, "the Compose file cannot be read")
	}
	if len(file.Services) == 0 {
		return Draft{}, core.Errorf(core.ReasonInvalidRequest, "the Compose file has no services")
	}
	im := &importer{
		in:       in,
		services: map[string]fields{},
		servers:  map[string]*server{},
		secrets:  map[string]string{},
		draft: Draft{
			Catalog: core.Catalog{Components: map[string]core.Descriptor{}, Dependencies: map[string]core.Dependency{}},
			Limits:  map[string]config.LimitEntry{},
		},
	}
	if _, ok := file.Rest["include"]; ok {
		im.ask("", "The Compose file includes others, which were not read. Merge them first, for example with docker compose config --no-interpolate.")
	}
	im.nameServices(file.Services)
	for _, name := range im.names() {
		if engine, ok := knownEngine(im.image(name)); ok {
			im.dependency(name, engine)
		}
	}
	im.findJobs()
	for _, name := range im.names() {
		if im.servers[name] == nil {
			im.setPorts(name, im.services[name])
		}
	}
	for _, name := range im.names() {
		if im.servers[name] == nil {
			im.component(name)
		}
	}
	im.gateway()
	im.expose()
	im.repositories()
	for _, e := range catalog.Validate(im.draft.Catalog.Components, im.draft.Catalog, in.Registry, "") {
		im.ask(e.Component, "The draft is not valid yet. %s.", strings.TrimPrefix(e.Message, e.Component+": "))
	}
	slices.SortFunc(im.draft.Questions, func(a, b Question) int {
		return cmp.Or(strings.Compare(a.Component, b.Component), strings.Compare(a.Text, b.Text))
	})
	return im.draft, nil
}

type fields map[string]yaml.Node

type importer struct {
	in       Input
	services map[string]fields // by component name
	renamed  map[string]string // Compose name -> component name, where they differ
	servers  map[string]*server
	jobs     map[string]bool
	gate     string // the component that is an nginx config
	ports    []published
	secrets  map[string]string // secret name -> value it stands for
	draft    Draft
}

type published struct {
	component string
	host      int // 0 when Docker chooses
	container int
}

func (im *importer) ask(component, format string, a ...any) {
	q := Question{component, fmt.Sprintf(format, a...)}
	if !slices.Contains(im.draft.Questions, q) {
		im.draft.Questions = append(im.draft.Questions, q)
	}
}

func (im *importer) names() []string { return slices.Sorted(maps.Keys(im.services)) }

func (im *importer) nameServices(all map[string]fields) {
	im.renamed, im.jobs = map[string]string{}, map[string]bool{}
	names := slices.Sorted(maps.Keys(all))
	for _, name := range names { // first, so that a renamed service takes no name from another
		if core.ValidComponentName(name) {
			im.services[name] = all[name]
		}
	}
	for _, name := range names {
		if core.ValidComponentName(name) {
			continue
		}
		clean := strings.Map(func(r rune) rune {
			if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
				return r
			}
			return '-'
		}, strings.ToLower(name))
		if !core.ValidComponentName(clean) {
			clean = "svc-" + strings.Trim(clean, "-_")
		}
		clean = im.freeName(clean)
		im.renamed[name] = clean
		im.ask(clean, "The service is called %q in the Compose file, which bento cannot use as a name. The draft calls it %q; other services have to use that name.", name, clean)
		im.services[clean] = all[name]
	}
}

// freeName adds a number to a name that another service has.
func (im *importer) freeName(name string) string {
	free := name
	for i := 2; ; i++ {
		if _, taken := im.services[free]; !taken {
			return free
		}
		free = fmt.Sprintf("%s-%d", name, i)
	}
}

// resolveName maps a Compose service name to its component name.
func (im *importer) resolveName(host string) string {
	if n, ok := im.renamed[host]; ok {
		return n
	}
	return host
}

func (im *importer) image(name string) string {
	image, _ := im.expand(im.services[name]["image"].Value)
	return image
}

// repositories asks once for all components, because the answer is one mapping.
func (im *importer) repositories() {
	var assumed []string
	for _, name := range slices.Sorted(maps.Keys(im.draft.Catalog.Components)) {
		d := im.draft.Catalog.Components[name]
		repo := name
		if d.Image != "" {
			repo = path.Base(d.Image)
		}
		d.Repository = core.RepoName(repo)
		im.draft.Catalog.Components[name] = d
		assumed = append(assumed, fmt.Sprintf("%s in %s", name, repo))
	}
	im.ask("", "Which repository holds each component? The draft assumes: %s.", strings.Join(assumed, ", "))
}

// CatalogYAML writes the draft as a central catalog file. Each question is a
// comment at the entry it belongs to.
func (d Draft) CatalogYAML() ([]byte, error) {
	raw, err := catalog.MarshalCentral(d.Catalog)
	if err != nil {
		return nil, err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	byComponent := map[string][]string{}
	for _, q := range d.Questions {
		byComponent[q.Component] = append(byComponent[q.Component], "# QUESTION: "+strings.ReplaceAll(q.Text, "\n", " "))
	}
	root := doc.Content[0]
	for i := 1; i < len(root.Content); i += 2 {
		section := root.Content[i]
		for j := 0; j+1 < len(section.Content); j += 2 {
			key := section.Content[j]
			key.HeadComment = strings.Join(byComponent[key.Value], "\n")
			delete(byComponent, key.Value)
		}
	}
	head := []string{
		"# Draft of the central catalog, written by bento init. Nothing is applied until",
		"# bento serve reads this file. Answer each QUESTION, then remove it.",
	}
	for _, name := range slices.Sorted(maps.Keys(byComponent)) {
		head = append(head, byComponent[name]...)
	}
	var buf bytes.Buffer
	buf.WriteString(strings.Join(head, "\n") + "\n\n")
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return nil, err
	}
	return buf.Bytes(), enc.Close()
}

// LimitsYAML writes the limits section of the config file, or nothing when the
// Compose file set no limits.
func (d Draft) LimitsYAML() ([]byte, error) {
	if len(d.Limits) == 0 {
		return nil, nil
	}
	return yaml.Marshal(map[string]any{"limits": map[string]any{"components": d.Limits}})
}

// WriteFolder writes the .bento folder of a repository from its central
// entries and returns the files it wrote. It never overwrites a file. Shared
// services stay in the central catalog.
func WriteFolder(root string, cat core.Catalog, repo core.RepoName) ([]string, error) {
	files := map[string][]byte{}
	for name, d := range cat.Components {
		if d.Repository != repo || d.Scope == core.ScopeShared {
			continue
		}
		raw, err := catalog.MarshalDescriptor(d)
		if err != nil {
			return nil, err
		}
		files[filepath.Join(root, ".bento", name+".yaml")] = raw
	}
	if len(files) == 0 {
		return nil, core.Errorf(core.ReasonNotFound, "the central catalog has no component of repository %s", repo)
	}
	names := slices.Sorted(maps.Keys(files))
	for _, name := range names {
		if _, err := os.Lstat(name); err == nil {
			return nil, core.Errorf(core.ReasonConflict, "%s exists already; remove it first", name)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	if err := os.MkdirAll(filepath.Join(root, ".bento"), 0o755); err != nil {
		return nil, err
	}
	for _, name := range names {
		if err := os.WriteFile(name, files[name], 0o644); err != nil {
			return nil, err
		}
	}
	return names, nil
}
