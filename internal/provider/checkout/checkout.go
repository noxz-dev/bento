package checkout

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"bento/internal/core"
)

// Checkout is a Git working copy on this machine.
type Checkout struct {
	Dir    string // its root
	Repo   core.RepoName
	Branch string // "" when no branch is checked out
	Remote string // address of origin
}

// Open finds the working copy that dir is in.
func Open(ctx context.Context, dir string) (Checkout, error) {
	root, err := git(ctx, dir, nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return Checkout{}, core.Wrap(core.ReasonInvalidRequest, err, "%s is not in a Git repository", dir)
	}
	c := Checkout{Dir: filepath.FromSlash(root)}
	if real, err := filepath.EvalSymlinks(c.Dir); err == nil {
		c.Dir = real
	}
	if c.Remote, err = git(ctx, root, nil, "remote", "get-url", "origin"); err != nil {
		return c, core.Wrap(core.ReasonInvalidRequest, err, "the repository %s has no remote named origin, so Bento cannot tell which one it is", root)
	}
	c.Repo = RepoName(c.Remote)
	c.Branch, _ = git(ctx, root, nil, "symbolic-ref", "--short", "-q", "HEAD")
	return c, nil
}

// RepoName is the last part of a remote address: https://host/Platform/_git/api,
// ssh://git@host/Platform/_git/api and git@host:Platform/api.git are all "api".
func RepoName(remote string) core.RepoName {
	remote = strings.TrimSuffix(strings.TrimSuffix(strings.TrimSpace(remote), "/"), ".git")
	name := path.Base(strings.ReplaceAll(remote, ":", "/"))
	if plain, err := url.PathUnescape(name); err == nil {
		name = plain
	}
	return core.RepoName(name)
}

func git(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(), "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C")
	cmd.Env = append(cmd.Env, env...)
	var out, problem bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &problem
	if err := cmd.Run(); err != nil {
		if text := strings.TrimSpace(problem.String()); text != "" {
			err = errors.New(text)
		}
		return "", err
	}
	return strings.TrimSpace(out.String()), nil
}

// State is the content of a working copy at one moment.
type State struct {
	Checkout
	// Commit is HEAD when nothing has changed since, else the hash of the content.
	Commit  core.Commit
	Changed bool
	blobs   map[string]string // path -> hash
}

// State hashes the content of the working copy as Git would commit it. It
// writes nothing to the repository: the index and the new objects are elsewhere.
func (c Checkout) State(ctx context.Context) (State, error) {
	s := State{Checkout: c}
	tmp, err := os.MkdirTemp("", "bento-checkout-")
	if err != nil {
		return s, err
	}
	defer os.RemoveAll(tmp)
	where := func(what string) (string, error) {
		p, err := git(ctx, c.Dir, nil, "rev-parse", "--git-path", what)
		if err == nil && !filepath.IsAbs(p) {
			p = filepath.Join(c.Dir, p)
		}
		return p, err
	}
	index, err := where("index")
	if err != nil {
		return s, err
	}
	objects, err := where("objects")
	if err != nil {
		return s, err
	}
	copied := filepath.Join(tmp, "index")
	// With the times that the index knows, Git reads only the files that changed.
	if raw, err := os.ReadFile(index); err == nil {
		if err := os.WriteFile(copied, raw, 0o600); err != nil {
			return s, err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return s, err
	}
	fresh := filepath.Join(tmp, "objects")
	if err := os.Mkdir(fresh, 0o700); err != nil {
		return s, err
	}
	env := []string{"GIT_INDEX_FILE=" + copied, "GIT_OBJECT_DIRECTORY=" + fresh, "GIT_ALTERNATE_OBJECT_DIRECTORIES=" + strconv.Quote(objects)}
	if _, err := git(ctx, c.Dir, env, "add", "-A"); err != nil {
		return s, core.Wrap(core.ReasonInvalidRequest, err, "read the working copy %s", c.Dir)
	}
	tree, err := git(ctx, c.Dir, env, "write-tree")
	if err != nil {
		return s, core.Wrap(core.ReasonInvalidRequest, err, "read the working copy %s", c.Dir)
	}
	list, err := git(ctx, c.Dir, env, "ls-files", "-s", "-z")
	if err != nil {
		return s, err
	}
	s.blobs = map[string]string{}
	for entry := range strings.SplitSeq(list, "\x00") {
		// 100644 <hash> 0\t<path>
		if about, name, ok := strings.Cut(entry, "\t"); ok {
			if f := strings.Fields(about); len(f) == 3 {
				s.blobs[name] = f[1]
			}
		}
	}
	s.Commit, s.Changed = core.Commit(tree), true
	if head, err := git(ctx, c.Dir, nil, "rev-parse", "-q", "--verify", "HEAD^{commit}"); err == nil {
		if same, err := git(ctx, c.Dir, nil, "rev-parse", "HEAD^{tree}"); err == nil && same == tree {
			s.Commit, s.Changed = core.Commit(head), false
		}
	}
	return s, nil
}

// compare relates HEAD to a commit of main, when this clone has it.
func (c Checkout) compare(ctx context.Context, base core.Commit) (core.Comparison, bool) {
	out, err := git(ctx, c.Dir, nil, "rev-list", "--count", "HEAD.."+string(base), "--")
	if err != nil {
		return core.Comparison{}, false
	}
	n, err := strconv.Atoi(out)
	return core.Comparison{Contains: n == 0, Behind: n}, err == nil
}

// Resolve follows every link on the way to name, a path in the repository at dir.
// The result is relative to dir and starts with ../ when a link leads out of it.
func Resolve(dir, name string) (string, error) {
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(filepath.Join(root, filepath.FromSlash(name)))
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(root, real)
	return filepath.ToSlash(rel), err
}

// onDisk reads one repository from the working copy and all others elsewhere.
type onDisk struct {
	core.Provider
	State
}

func (d onDisk) ReadFiles(ctx context.Context, repo core.RepoName, at core.Commit, p string) (map[string][]byte, error) {
	if repo != d.Repo || at != d.Commit {
		return d.Provider.ReadFiles(ctx, repo, at, p)
	}
	out := map[string][]byte{}
	for name := range d.blobs {
		if name != p && !strings.HasPrefix(name, p+"/") {
			continue
		}
		real, err := Resolve(d.Dir, name)
		if err != nil {
			return nil, core.Wrap(core.ReasonInvalidRequest, err, "read %s in %s", name, d.Dir)
		}
		// Inside is not enough: a link to .git/config or to an ignored .env would
		// give the containers what only this machine should have.
		if _, known := d.blobs[real]; !known {
			return nil, core.Errorf(core.ReasonInvalidRequest, "%s in %s is a link to something that is not part of the repository; Bento follows links only to files that Git keeps or would add", name, d.Dir)
		}
		raw, err := os.ReadFile(filepath.Join(d.Dir, filepath.FromSlash(real)))
		if err != nil {
			return nil, core.Wrap(core.ReasonInvalidRequest, err, "read %s in %s", name, d.Dir)
		}
		out[name] = raw
	}
	return out, nil
}

func (d onDisk) ListHashes(ctx context.Context, repo core.RepoName, at core.Commit, dir string) ([]core.FileHash, error) {
	if repo != d.Repo || at != d.Commit {
		return d.Provider.ListHashes(ctx, repo, at, dir)
	}
	var out []core.FileHash
	for name, hash := range d.blobs {
		if strings.HasPrefix(name, strings.TrimSuffix(dir, "/")+"/") {
			out = append(out, core.FileHash{Path: name, Hash: hash})
		}
	}
	return out, nil
}

// Take is the snapshot of a working copy. main are the commits of the
// repository that the environment would run otherwise, with rest to read them;
// the first one fills in what the working copy does not describe.
func (s State) Take(ctx context.Context, rest core.Provider, central core.Catalog, main ...core.Commit) (Snapshot, map[string]core.Descriptor, error) {
	base := s.Commit
	if len(main) > 0 {
		base = main[0]
	}
	snap, ds, err := Take(ctx, onDisk{rest, s}, central, s.Repo, s.Commit, base)
	if err != nil {
		return snap, ds, err
	}
	for _, m := range main {
		if c, known := s.compare(ctx, m); known {
			if snap.Compared == nil {
				snap.Compared = map[core.Commit]core.Comparison{}
			}
			snap.Compared[m] = c
		}
	}
	return snap, ds, nil
}
