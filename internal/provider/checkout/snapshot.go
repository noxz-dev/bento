// Package checkout answers as a Git host for local mode: from working copies on
// this machine, and from what a Bento server read for everybody else's
// repositories.
package checkout

import (
	"cmp"
	"context"
	"maps"
	"net/http"
	"path"
	"slices"
	"strings"

	"bento/internal/catalog"
	"bento/internal/core"
)

// Snapshot is everything Bento reads of one repository at one commit.
type Snapshot struct {
	Repo   core.RepoName `json:"repo"`
	Commit core.Commit   `json:"commit"`
	// Files are the descriptors and what they refer to, by path in the
	// repository. Where the commit has none of its own, the ones of main are in it.
	Files map[string][]byte `json:"files"`
	// Hashes are the files of each migrations folder.
	Hashes map[string][]core.FileHash `json:"hashes,omitempty"`
	// Compared says how the commit relates to others, where that is known.
	Compared map[core.Commit]core.Comparison `json:"compared,omitempty"`
}

const (
	folder     = ".bento"
	schemaFile = ".env.schema"
)

// noCache makes the loader ask the provider every time.
type noCache struct{ core.Store }

func (noCache) GitCache(context.Context, core.RepoName, core.Commit, string) ([]byte, bool, error) {
	return nil, false, nil
}
func (noCache) SaveGitCache(context.Context, core.RepoName, core.Commit, string, []byte) error {
	return nil
}

// recorder keeps what the loader reads, by commit and path.
type recorder struct {
	core.Provider
	read map[core.Commit]map[string][]byte
}

func (r recorder) ReadFiles(ctx context.Context, repo core.RepoName, at core.Commit, p string) (map[string][]byte, error) {
	got, err := r.Provider.ReadFiles(ctx, repo, at, p)
	if err != nil {
		return nil, err
	}
	files := map[string][]byte{}
	for name, content := range got {
		name = strings.TrimPrefix(name, "/")
		switch {
		case p != folder:
			name = p
		case !strings.HasPrefix(name, p+"/"):
			name = path.Join(p, name)
		}
		files[name] = content
	}
	if r.read[at] == nil {
		r.read[at] = map[string][]byte{}
	}
	maps.Copy(r.read[at], files)
	return files, nil
}

// Take reads a repository at a commit, with main for what the commit lacks. It
// also returns the descriptors, as every reader of the snapshot will see them.
func Take(ctx context.Context, p core.Provider, central core.Catalog, repo core.RepoName, at, main core.Commit) (Snapshot, map[string]core.Descriptor, error) {
	s := Snapshot{Repo: repo, Commit: at, Files: map[string][]byte{}, Hashes: map[string][]core.FileHash{}}
	rec := recorder{p, map[core.Commit]map[string][]byte{}}
	l := &catalog.Loader{Provider: rec, Store: noCache{}, Central: func() core.Catalog { return central }}
	ds, err := l.Load(ctx, repo, at, main)
	if err != nil {
		return s, nil, err
	}
	own := rec.read[at]
	component := func(p string) (string, bool) {
		ext := path.Ext(p)
		return strings.TrimSuffix(path.Base(p), ext), path.Dir(p) == folder && (ext == ".yaml" || ext == ".yml")
	}
	described := map[string]bool{}
	for p := range own {
		if name, ok := component(p); ok {
			described[name] = true
		}
	}
	for p, content := range rec.read[main] {
		if name, ok := component(p); p != schemaFile && !(ok && described[name]) {
			s.Files[p] = content
		}
	}
	maps.Copy(s.Files, own)
	for _, d := range ds {
		for _, dir := range d.Migrations {
			if _, known := s.Hashes[dir]; known {
				continue
			}
			if s.Hashes[dir], err = p.ListHashes(ctx, repo, at, dir); err != nil {
				return s, nil, err
			}
		}
	}
	return s, ds, nil
}

// Provider is a Git host that knows only snapshots.
type Provider struct {
	snaps map[core.RepoName]map[core.Commit]Snapshot
	main  map[core.RepoName]core.Commit
}

var _ core.Provider = (*Provider)(nil)

// New makes one. The first snapshot of a repository is the head of its main.
func New(snapshots ...Snapshot) *Provider {
	p := &Provider{snaps: map[core.RepoName]map[core.Commit]Snapshot{}, main: map[core.RepoName]core.Commit{}}
	for _, s := range snapshots {
		if p.snaps[s.Repo] == nil {
			p.snaps[s.Repo], p.main[s.Repo] = map[core.Commit]Snapshot{}, s.Commit
		}
		p.snaps[s.Repo][s.Commit] = s
	}
	return p
}

// nothing is the head of a repository that this machine has nothing of. It has
// no files and no images, so nothing of the repository is on main.
const nothing core.Commit = "0000000000000000000000000000000000000000"

func (p *Provider) at(repo core.RepoName, at core.Commit) (Snapshot, error) {
	if s, ok := p.snaps[repo][at]; ok || at == nothing {
		return s, nil
	}
	return Snapshot{}, core.Errorf(core.ReasonRefNotFound, "commit %s of %s is not on this machine; bento local up --refresh gets the versions again", at.Short(), repo)
}

func (p *Provider) ReadFiles(_ context.Context, repo core.RepoName, at core.Commit, dir string) (map[string][]byte, error) {
	s, err := p.at(repo, at)
	if err != nil {
		return nil, err
	}
	out := map[string][]byte{}
	for name, content := range s.Files {
		if name == dir || strings.HasPrefix(name, dir+"/") {
			out[name] = content
		}
	}
	return out, nil
}

func (p *Provider) ListHashes(_ context.Context, repo core.RepoName, at core.Commit, dir string) ([]core.FileHash, error) {
	s, err := p.at(repo, at)
	return slices.Clone(s.Hashes[dir]), err
}

// Compare answers from what is known. Two commits that nobody compared count as
// containing each other: a difference that nobody saw must not stop the work.
func (p *Provider) Compare(_ context.Context, repo core.RepoName, base, head core.Commit) (core.Comparison, error) {
	if c, ok := p.snaps[repo][head].Compared[base]; ok {
		return c, nil
	}
	return core.Comparison{Contains: true}, nil
}

func (p *Provider) DefaultBranch(context.Context, core.RepoName) (string, error) { return "main", nil }

func (p *Provider) ResolveRef(_ context.Context, repo core.RepoName, _ string) (core.Commit, error) {
	return cmp.Or(p.main[repo], nothing), nil
}

func none() error {
	return core.Errorf(core.ReasonInvalidRequest, "a local environment has no pull requests")
}

func (p *Provider) ListPullRequests(context.Context, core.RepoName) ([]core.PullRequest, error) {
	return nil, none()
}
func (p *Provider) GetPullRequest(context.Context, core.PRKey) (core.PullRequest, error) {
	return core.PullRequest{}, none()
}
func (p *Provider) ParseWebhook(*http.Request) (core.RepoName, error) { return "", none() }
func (p *Provider) ListComments(context.Context, core.PRKey) ([]core.PRComment, error) {
	return nil, none()
}
func (p *Provider) Attach(context.Context, core.PRKey, string, []byte) (string, error) {
	return "", none()
}
func (p *Provider) Reply(context.Context, core.PRKey, string, string) error { return none() }
func (p *Provider) Report(context.Context, core.PRKey, core.Commit, core.PRReport) error {
	return none()
}
