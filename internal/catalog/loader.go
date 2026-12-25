package catalog

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"bento/internal/core"
)

const (
	folder     = ".bento"
	schemaFile = ".env.schema"
)

// maxFile is the size of the largest file that is read from a repository.
const maxFile = 96 << 10

// Loader finds the descriptors that apply to a repository at a commit.
type Loader struct {
	Provider core.Provider
	Store    core.Store
	Central  func() core.Catalog
}

// Load returns every component the repository describes. For each component the
// first of these wins and is used whole: the folder at commit at, the folder at
// commit main, the central catalog. Files a descriptor refers to are read at
// commit at, and from main when the branch does not have them yet.
func (l *Loader) Load(ctx context.Context, repo core.RepoName, at, main core.Commit) (map[string]core.Descriptor, error) {
	out := map[string]core.Descriptor{}
	folders := []struct {
		commit core.Commit
		origin core.DescriptorOrigin
	}{{at, core.OriginBranch}, {main, core.OriginMain}}
	if at == main {
		folders = folders[1:]
	}
	for _, f := range folders {
		if f.commit == "" {
			continue
		}
		files, err := l.read(ctx, repo, f.commit, "bento-dir", folder)
		if err != nil {
			return nil, err
		}
		if err := parseFolder(out, repo, files, f.origin); err != nil {
			return nil, err
		}
	}
	for name, d := range l.Central().Components {
		if _, described := out[name]; !described && d.Repository == repo {
			d.Origin = core.OriginCentral
			out[name] = d
		}
	}
	err := attach(out, func(p string) ([]byte, bool, error) {
		commits := []core.Commit{at, main}
		if p == schemaFile {
			commits = commits[:1] // the contract of the code that runs, not of main
		}
		for _, c := range commits {
			if c == "" {
				continue
			}
			files, err := l.read(ctx, repo, c, "file:"+p, p)
			if err != nil {
				return nil, false, err
			}
			if raw, ok := files[p]; ok {
				return raw, true, nil
			}
		}
		return nil, false, nil
	})
	return out, err
}

// read returns the files at p, by path from the repository's root, through the cache.
func (l *Loader) read(ctx context.Context, repo core.RepoName, at core.Commit, key, p string) (map[string][]byte, error) {
	return core.Cached(ctx, l.Store, repo, at, key, func() (map[string][]byte, error) {
		got, err := l.Provider.ReadFiles(ctx, repo, at, p)
		if err != nil {
			return nil, err
		}
		files := make(map[string][]byte, len(got))
		for name, content := range got {
			if _, ok := DescriptorName(name); !ok && (p == folder || name != p) {
				continue
			}
			if len(content) > maxFile { // enough to tell that it is too large
				content = content[:maxFile+1]
			}
			files[name] = content
		}
		return files, nil
	})
}

// DescriptorName is the component that the file at p describes, if p is one of
// the YAML files directly in the .bento folder.
func DescriptorName(p string) (string, bool) {
	ext := path.Ext(p)
	return strings.TrimSuffix(path.Base(p), ext), path.Dir(p) == folder && (ext == ".yaml" || ext == ".yml")
}

func checkSize(component, file string, content []byte) error {
	if len(content) > maxFile {
		return invalid(component, "%s is larger than %d KiB", file, maxFile>>10)
	}
	return nil
}

// parseFolder adds the descriptors of a .bento folder to out; files holds
// nothing else. A component that out already has is skipped unread, so a broken
// file on main does not block the branch that repairs it.
func parseFolder(out map[string]core.Descriptor, repo core.RepoName, files map[string][]byte, origin core.DescriptorOrigin) error {
	from := map[string]bool{}
	for _, p := range sortedKeys(files) {
		name, _ := DescriptorName(p)
		if from[name] {
			return invalid(name, "%s has both a .yaml and a .yml file", folder)
		}
		if _, described := out[name]; described {
			continue
		}
		from[name] = true
		if err := checkSize(name, p, files[p]); err != nil {
			return err
		}
		d, err := parseBare(name, files[p])
		if err != nil {
			return err
		}
		if d.Repository != "" && d.Repository != repo {
			return invalid(name, "repository is %q, but the file is in %q; remove the field", d.Repository, repo)
		}
		d.Repository, d.Origin = repo, origin
		out[name] = d
	}
	return nil
}

// attach adds the content of the files the descriptors refer to and the
// defaults that depend on it.
func attach(ds map[string]core.Descriptor, read func(path string) ([]byte, bool, error)) error {
	if len(ds) == 0 {
		return nil
	}
	raw, ok, err := read(schemaFile)
	if err != nil {
		return err
	}
	var vars []core.SchemaVar
	if ok {
		if err := checkSize("", schemaFile, raw); err != nil {
			return err
		}
		if vars, err = ParseEnvSchema(raw); err != nil {
			return err
		}
	}
	for _, name := range sortedKeys(ds) {
		d := ds[name]
		d.SchemaVars = vars
		if d.Nginx != "" {
			if !repoPath(d.Nginx) {
				return invalid(name, "nginx %q must be a path from the root of the repository", d.Nginx)
			}
			conf, ok, err := read(d.Nginx)
			if err != nil {
				return err
			}
			if !ok {
				return invalid(name, "the nginx config %s does not exist in %s", d.Nginx, d.Repository)
			}
			if err := checkSize(name, "the nginx config "+d.Nginx, conf); err != nil {
				return err
			}
			d.NginxConf = string(conf)
		}
		ds[name] = WithDefaults(d)
	}
	return nil
}

// LoadDir reads the .bento folder of a checkout, for bento lint. It returns an
// empty map when there is no folder.
func LoadDir(root string, repo core.RepoName) (map[string]core.Descriptor, error) {
	files := map[string][]byte{}
	entries, err := os.ReadDir(filepath.Join(root, folder))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, e := range entries {
		if ext := path.Ext(e.Name()); e.IsDir() || (ext != ".yaml" && ext != ".yml") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(root, folder, e.Name()))
		if err != nil {
			return nil, err
		}
		files[path.Join(folder, e.Name())] = raw
	}
	out := map[string]core.Descriptor{}
	if err := parseFolder(out, repo, files, core.OriginBranch); err != nil {
		return nil, err
	}
	return out, attach(out, func(p string) ([]byte, bool, error) {
		raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(p)))
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		return raw, err == nil, err
	})
}
