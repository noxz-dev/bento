package lab

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"bento/internal/core"
	"bento/internal/provider/fakehost"
)

// People have accounts on the Git host. The config maps each account to the
// e-mail address the auth service knows the person by.
var People = map[string]fakehost.User{
	"ada":  {Name: `SHOP\ada`, Display: "Ada Example"},
	"ben":  {Name: `SHOP\ben`, Display: "Ben Sample"},
	"cleo": {Name: `SHOP\cleo`, Display: "Cleo Placeholder"},
}

func Email(person string) string { return person + "@shop.example" }

// user accepts a name of People or any other account name.
func user(name string) fakehost.User {
	if u, ok := People[name]; ok {
		return u
	}
	return fakehost.User{Name: name}
}

// Repositories are the shop's repositories, sorted.
func (l *Lab) Repositories() []core.RepoName { return slices.Clone(l.repos) }

// exampleFiles is the content of one repository. The examples share a Go module
// and a small library; each repository gets its own copy, so it builds alone.
func (l *Lab) exampleFiles(repo core.RepoName) (map[string][]byte, error) {
	shop := filepath.Join(l.examples, "shop")
	files, err := readTree(filepath.Join(shop, string(repo)))
	if err != nil {
		return nil, err
	}
	if files["main.go"] == nil {
		return files, nil
	}
	kit, err := readTree(filepath.Join(shop, "kit"))
	if err != nil {
		return nil, err
	}
	for name, content := range kit {
		files["kit/"+name] = content
	}
	for _, name := range []string{"go.mod", "go.sum"} {
		if files[name], err = os.ReadFile(filepath.Join(shop, name)); err != nil {
			return nil, err
		}
	}
	return files, nil
}

func readTree(root string) (map[string][]byte, error) {
	files := map[string][]byte{}
	return files, filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && slices.Contains([]string{".git", "bin"}, d.Name()) {
			return filepath.SkipDir
		}
		if !d.Type().IsRegular() || d.Name() == ".DS_Store" {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(rel)], err = os.ReadFile(p)
		return err
	})
}

// ---- pushes -----------------------------------------------------------------------

// Push commits file changes to a branch, which starts at main when it is new,
// and queues a build. A nil content deletes the file. The registry and sign-in
// addresses of the examples are replaced with this lab's.
func (l *Lab) Push(repo core.RepoName, branch string, files map[string][]byte) (core.Commit, error) {
	changed := make(map[string][]byte, len(files))
	for name, content := range files {
		if content != nil && utf8.Valid(content) {
			content = []byte(l.rewrite.Replace(string(content)))
		}
		changed[name] = content
	}
	commit, err := l.Host.Commit(repo, branch, changed)
	if err != nil {
		return "", err
	}
	l.pushed(repo, branch, commit)
	return commit, nil
}

// PushText is Push for one text file.
func (l *Lab) PushText(repo core.RepoName, branch, file, content string) (core.Commit, error) {
	return l.Push(repo, branch, map[string][]byte{file: []byte(content)})
}

// Files reads a repository at a commit over the REST API, like Bento does.
func (l *Lab) Files(ctx context.Context, repo core.RepoName, at core.Commit) (map[string][]byte, error) {
	return l.git.ReadFiles(ctx, repo, at, "")
}

// Feature is a patch set over one or more repositories, a folder below
// /examples/features.
type Feature struct {
	Name   string `yaml:"-"`
	Branch string `yaml:"branch"`
	Title  string `yaml:"title"`
	Author string `yaml:"author"`

	Files map[core.RepoName]map[string][]byte `yaml:"-"`
}

func (l *Lab) Feature(name string) (Feature, error) {
	f := Feature{Name: name, Files: map[core.RepoName]map[string][]byte{}}
	root := filepath.Join(l.examples, "features", path.Base(name))
	raw, err := os.ReadFile(filepath.Join(root, "feature.yaml"))
	if err != nil {
		known, _ := l.Features()
		return f, fmt.Errorf("no feature %q; there are %s", name, strings.Join(known, ", "))
	}
	if err := yaml.Unmarshal(raw, &f); err != nil {
		return f, err
	}
	dirs, err := os.ReadDir(root)
	if err != nil {
		return f, err
	}
	for _, d := range dirs {
		if d.IsDir() {
			if f.Files[core.RepoName(d.Name())], err = readTree(filepath.Join(root, d.Name())); err != nil {
				return f, err
			}
		}
	}
	return f, nil
}

// Features lists the patch sets by name.
func (l *Lab) Features() ([]string, error) {
	found, err := filepath.Glob(filepath.Join(l.examples, "features", "*", "feature.yaml"))
	for i, p := range found {
		found[i] = filepath.Base(filepath.Dir(p))
	}
	return found, err
}

// PushFeature pushes a patch set to one branch in each of its repositories.
// An empty branch means the feature's own.
func (l *Lab) PushFeature(name, branch string) (map[core.RepoName]core.Commit, error) {
	f, err := l.Feature(name)
	if err != nil {
		return nil, err
	}
	if branch == "" {
		branch = f.Branch
	}
	out := map[core.RepoName]core.Commit{}
	for _, repo := range slices.Sorted(maps.Keys(f.Files)) {
		if out[repo], err = l.Push(repo, branch, f.Files[repo]); err != nil {
			return out, err
		}
	}
	return out, nil
}

// OpenFeature pushes a patch set and opens a pull request in each of its
// repositories. tag goes in front of the titles, for example "[env]".
func (l *Lab) OpenFeature(name, branch, tag string) (map[core.RepoName]int, error) {
	f, err := l.Feature(name)
	if err != nil {
		return nil, err
	}
	if branch == "" {
		branch = f.Branch
	}
	commits, err := l.PushFeature(name, branch)
	if err != nil {
		return nil, err
	}
	out := map[core.RepoName]int{}
	for _, repo := range slices.Sorted(maps.Keys(commits)) {
		if out[repo], err = l.OpenPR(repo, branch, strings.TrimSpace(tag+" "+f.Title), f.Author); err != nil {
			return out, err
		}
	}
	return out, nil
}

// ---- pull requests ------------------------------------------------------------------
//
// Numbers are unique across repositories, as on the real host.

// OpenPR opens a pull request to main. author is a name of People.
func (l *Lab) OpenPR(repo core.RepoName, branch, title, author string) (int, error) {
	return l.Host.OpenPullRequest(repo, fakehost.PR{Title: title, Source: branch, Author: user(author)})
}

// PR returns a pull request with its comments and statuses.
func (l *Lab) PR(number int) (fakehost.PullRequest, error) {
	for _, repo := range l.repos {
		if p, err := l.Host.PullRequest(repo, number); err == nil {
			return p, nil
		}
	}
	return fakehost.PullRequest{}, core.Errorf(core.ReasonNotFound, "there is no pull request %d", number)
}

func (l *Lab) onPR(number int, fn func(repo core.RepoName) error) error {
	p, err := l.PR(number)
	if err != nil {
		return err
	}
	return fn(p.Repo)
}

func (l *Lab) Retitle(number int, title string) error {
	return l.onPR(number, func(repo core.RepoName) error { return l.Host.Retitle(repo, number, title) })
}

func (l *Lab) Abandon(number int) error {
	return l.onPR(number, func(repo core.RepoName) error { return l.Host.Abandon(repo, number) })
}

func (l *Lab) Reactivate(number int) error {
	return l.onPR(number, func(repo core.RepoName) error { return l.Host.Reactivate(repo, number) })
}

// Merge completes a pull request, which is a push to its target branch.
func (l *Lab) Merge(number int, squash bool) (core.Commit, error) {
	var commit core.Commit
	err := l.onPR(number, func(repo core.RepoName) (err error) {
		if commit, err = l.Host.Merge(repo, number, squash); err != nil {
			return err
		}
		p, err := l.Host.PullRequest(repo, number)
		if err == nil {
			l.pushed(repo, p.Target, commit)
		}
		return err
	})
	return commit, err
}

// Comment writes on a pull request. thread 0 starts a thread.
func (l *Lab) Comment(number, thread int, author, text string) (fakehost.Comment, error) {
	var c fakehost.Comment
	err := l.onPR(number, func(repo core.RepoName) (err error) {
		c, err = l.Host.CommentOn(repo, number, thread, user(author), text)
		return err
	})
	return c, err
}

// ---- working copies -------------------------------------------------------------------

// CloneURL is the address Azure DevOps would give for a repository. It answers
// git ls-remote, which bento up needs, but neither fetch nor push.
func (l *Lab) CloneURL(repo core.RepoName) string { return l.GitURL + "/_git/" + string(repo) }

// WriteCheckout writes a branch of a repository to dir as a Git working copy
// with one commit. Its commit hash is not the one of the Git host.
func (l *Lab) WriteCheckout(ctx context.Context, repo core.RepoName, branch, dir string) error {
	if entries, err := os.ReadDir(dir); err == nil && len(entries) > 0 {
		return fmt.Errorf("%s is not empty", dir)
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	head, err := l.Host.Head(repo, branch)
	if err != nil {
		return err
	}
	files, err := l.Files(ctx, repo, head)
	if err != nil {
		return err
	}
	for name, content := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, content, 0o644); err != nil {
			return err
		}
	}
	for _, args := range [][]string{
		{"init", "-q", "-b", branch},
		{"config", "user.name", People["ada"].Display},
		{"config", "user.email", Email("ada")},
		{"config", "commit.gpgsign", "false"},
		{"remote", "add", "origin", l.CloneURL(repo)},
		{"add", "-A"},
		{"commit", "-q", "--no-verify", "-m", "State of " + branch + " in the lab"},
	} {
		if _, err := command(ctx, dir, nil, "git", args...); err != nil {
			return err
		}
	}
	return nil
}

// PushCheckout brings the files of a working copy, committed or not, to the
// same branch on the Git host. It stands in for git push.
func (l *Lab) PushCheckout(ctx context.Context, dir string) (core.RepoName, string, core.Commit, error) {
	remote, err := command(ctx, dir, nil, "git", "remote", "get-url", "origin")
	if err != nil {
		return "", "", "", err
	}
	repo := core.RepoName(path.Base(remote))
	branch, err := command(ctx, dir, nil, "git", "symbolic-ref", "--short", "HEAD")
	if err != nil {
		return repo, "", "", err
	}
	root, err := command(ctx, dir, nil, "git", "rev-parse", "--show-toplevel")
	if err != nil {
		return repo, branch, "", err
	}
	list, err := command(ctx, root, nil, "git", "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return repo, branch, "", err
	}
	head, err := l.Host.Head(repo, branch)
	if err != nil {
		if head, err = l.Host.Head(repo, "main"); err != nil {
			return repo, branch, "", err
		}
	}
	changed, err := l.Files(ctx, repo, head)
	if err != nil {
		return repo, branch, "", err
	}
	old := maps.Clone(changed)
	for name := range changed {
		changed[name] = nil // gone, unless the working copy has it
	}
	for name := range strings.SplitSeq(strings.Trim(list, "\x00"), "\x00") {
		raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name)))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return repo, branch, "", err
		}
		changed[name] = raw
	}
	maps.DeleteFunc(changed, func(name string, content []byte) bool {
		before, had := old[name]
		return content != nil && had && string(before) == string(content)
	})
	commit, err := l.Push(repo, branch, changed)
	return repo, branch, commit, err
}
