package reconcilertest

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"bento/internal/core"
)

// Git is an in-memory Git host. Every branch is a line of commits.
type Git struct {
	mu       sync.Mutex
	down     bool
	branches map[core.RepoName]map[string][]core.Commit // oldest first
	files    map[core.Commit]map[string][]byte
	prs      map[core.PRKey]core.PullRequest
	comments map[core.PRKey][]core.PRComment

	// Replies are what bento wrote. NoFiles: the token may not attach any.
	Replies map[core.PRKey][]string
	NoFiles bool
}

func newGit() *Git {
	return &Git{
		branches: map[core.RepoName]map[string][]core.Commit{}, files: map[core.Commit]map[string][]byte{},
		prs: map[core.PRKey]core.PullRequest{}, comments: map[core.PRKey][]core.PRComment{},
	}
}

// Commit adds a commit to a branch, which starts at main when it is new.
// Files are added to those of the parent; an empty content deletes one.
func (g *Git) Commit(repo core.RepoName, branch string, files map[string]string) core.Commit {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.branches[repo] == nil {
		g.branches[repo] = map[string][]core.Commit{}
	}
	line, ok := g.branches[repo][branch]
	if !ok {
		line = append(line, g.branches[repo]["main"]...)
	}
	tree := map[string][]byte{}
	if len(line) > 0 {
		maps.Copy(tree, g.files[line[len(line)-1]])
	}
	for name, content := range files {
		if content == "" {
			delete(tree, name)
		} else {
			tree[name] = []byte(content)
		}
	}
	sum := sha1.Sum(fmt.Append(nil, repo, branch, len(g.files)))
	c := core.Commit(hex.EncodeToString(sum[:]))
	g.files[c] = tree
	g.branches[repo][branch] = append(line, c)
	return c
}

func (g *Git) Head(repo core.RepoName, branch string) core.Commit {
	g.mu.Lock()
	defer g.mu.Unlock()
	line := g.branches[repo][branch]
	if len(line) == 0 {
		return ""
	}
	return line[len(line)-1]
}

func (g *Git) SetDown(down bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.down = down
}

func (g *Git) OpenPR(pr core.PullRequest) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.prs[pr.PRKey] = pr
}

func (g *Git) read() (unlock func(), err error) {
	g.mu.Lock()
	if g.down {
		g.mu.Unlock()
		return nil, core.Errorf(core.ReasonGitUnavailable, "the Git host does not answer")
	}
	return g.mu.Unlock, nil
}

func (g *Git) ListPullRequests(_ context.Context, repo core.RepoName) ([]core.PullRequest, error) {
	unlock, err := g.read()
	if err != nil {
		return nil, err
	}
	defer unlock()
	var out []core.PullRequest
	for k, pr := range g.prs {
		if k.Repo == repo && pr.State == core.PROpen {
			out = append(out, pr)
		}
	}
	return out, nil
}

func (g *Git) GetPullRequest(_ context.Context, key core.PRKey) (core.PullRequest, error) {
	unlock, err := g.read()
	if err != nil {
		return core.PullRequest{}, err
	}
	defer unlock()
	pr, ok := g.prs[key]
	if !ok {
		return pr, core.Errorf(core.ReasonNotFound, "pull request %s does not exist", key)
	}
	return pr, nil
}

func (g *Git) ParseWebhook(*http.Request) (core.RepoName, error) { return "", nil }

func (g *Git) ResolveRef(_ context.Context, repo core.RepoName, branch string) (core.Commit, error) {
	unlock, err := g.read()
	if err != nil {
		return "", err
	}
	defer unlock()
	line := g.branches[repo][branch]
	if len(line) == 0 {
		return "", core.Errorf(core.ReasonRefNotFound, "branch %s does not exist in %s", branch, repo)
	}
	return line[len(line)-1], nil
}

func (g *Git) DefaultBranch(context.Context, core.RepoName) (string, error) { return "main", nil }

func (g *Git) ReadFiles(_ context.Context, _ core.RepoName, at core.Commit, path string) (map[string][]byte, error) {
	unlock, err := g.read()
	if err != nil {
		return nil, err
	}
	defer unlock()
	tree, ok := g.files[at]
	if !ok {
		return nil, core.Errorf(core.ReasonRefNotFound, "commit %s does not exist", at)
	}
	out := map[string][]byte{}
	for name, content := range tree {
		if name == path || strings.HasPrefix(name, path+"/") {
			out[name] = content
		}
	}
	return out, nil
}

func (g *Git) ListHashes(ctx context.Context, repo core.RepoName, at core.Commit, dir string) ([]core.FileHash, error) {
	files, err := g.ReadFiles(ctx, repo, at, dir)
	var out []core.FileHash
	for name, content := range files {
		sum := sha1.Sum(content)
		out = append(out, core.FileHash{Path: name, Hash: hex.EncodeToString(sum[:])})
	}
	return out, err
}

func (g *Git) Compare(_ context.Context, repo core.RepoName, base, head core.Commit) (core.Comparison, error) {
	unlock, err := g.read()
	if err != nil {
		return core.Comparison{}, err
	}
	defer unlock()
	ancestors := func(c core.Commit) map[core.Commit]bool {
		out := map[core.Commit]bool{}
		for _, line := range g.branches[repo] {
			for i, x := range line {
				if x == c {
					for _, a := range line[:i+1] {
						out[a] = true
					}
				}
			}
		}
		return out
	}
	have := ancestors(head)
	behind := 0
	for c := range ancestors(base) {
		if !have[c] {
			behind++
		}
	}
	return core.Comparison{Contains: have[base], Behind: behind}, nil
}

// Comment writes a comment on a pull request, in a thread of its own.
func (g *Git) Comment(key core.PRKey, by core.GitUser, text string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	id := fmt.Sprint(len(g.comments[key]) + 1)
	g.comments[key] = append(g.comments[key], core.PRComment{ID: id, ThreadID: id, Author: by, Text: text, CreatedAt: time.Now()})
}

func (g *Git) ListComments(_ context.Context, key core.PRKey) ([]core.PRComment, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.comments[key]), nil
}

func (g *Git) Reply(_ context.Context, key core.PRKey, thread, text string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.Replies == nil {
		g.Replies = map[core.PRKey][]string{}
	}
	g.Replies[key] = append(g.Replies[key], text)
	return nil
}
func (g *Git) Attach(_ context.Context, key core.PRKey, name string, _ []byte) (string, error) {
	if g.NoFiles {
		return "", core.Errorf(core.ReasonGitUnavailable, "the Git host answered HTTP 403: no permission")
	}
	return "https://git.example.test/" + key.String() + "/" + name, nil
}
func (g *Git) Report(context.Context, core.PRKey, core.Commit, core.PRReport) error {
	return nil
}

// Registry holds images by "image:tag".
type Registry struct {
	mu   sync.Mutex
	have map[string]bool
	down bool
}

func (r *Registry) Push(image string, c core.Commit) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.have[image+":"+string(c)] = true
}

func (r *Registry) SetDown(down bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.down = down
}

func (r *Registry) Resolve(_ context.Context, image, tag string) (core.Digest, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.down {
		return "", false, core.Errorf(core.ReasonRegistryUnavailable, "the registry does not answer")
	}
	if !r.have[image+":"+tag] {
		return "", false, nil
	}
	sum := sha1.Sum([]byte(image + tag))
	return core.Digest("sha256:" + hex.EncodeToString(sum[:]) + strings.Repeat("0", 24)), true, nil
}
