// Package fakehost is a Git host in memory. It answers the part of the Azure
// DevOps REST API that Bento uses, and has a Go API and an HTTP control surface
// to play the developers: push, open, retitle, comment, merge, abandon.
package fakehost

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"bento/internal/core"
)

// User is an account on the fake host. Name is the unique account name.
type User struct {
	Name    string `json:"name"`
	Display string `json:"display,omitempty"`
}

// PR describes a pull request to open.
type PR struct {
	Title  string `json:"title"`
	Source string `json:"source"`
	Target string `json:"target,omitempty"` // default: the default branch
	Author User   `json:"author"`
	Draft  bool   `json:"draft,omitempty"`
}

type Status struct {
	State       string `json:"state"`
	Description string `json:"description"`
	TargetURL   string `json:"target_url,omitempty"`
	Genre       string `json:"genre"`
	Name        string `json:"name"`
}

type Comment struct {
	Thread    int       `json:"thread"`
	ID        int       `json:"id"`
	Author    User      `json:"author"`
	Text      string    `json:"text"`
	Published time.Time `json:"published"`
	Edited    int       `json:"edited"` // how often the text was replaced
	Deleted   bool      `json:"deleted,omitempty"`
	System    bool      `json:"system,omitempty"`
}

// PullRequest is a snapshot of one pull request.
type PullRequest struct {
	Repo        core.RepoName `json:"repo"`
	Number      int           `json:"number"`
	Title       string        `json:"title"`
	Source      string        `json:"source"`
	Target      string        `json:"target"`
	Author      User          `json:"author"`
	Draft       bool          `json:"draft"`
	State       core.PRState  `json:"state"`
	Head        core.Commit   `json:"head"`
	MergeCommit core.Commit   `json:"merge_commit,omitempty"`
	CreatedAt   time.Time     `json:"created_at"`
	Statuses    []Status      `json:"statuses"` // oldest first
	Comments    []Comment     `json:"comments"` // by thread, then ID
}

// Status is the newest status of that name, or an empty one.
func (p PullRequest) Status(name string) Status {
	for _, s := range slices.Backward(p.Statuses) {
		if s.Name == name {
			return s
		}
	}
	return Status{}
}

type commit struct {
	parents []core.Commit
	files   map[string]string // path -> blob ID
}

type repo struct {
	name     core.RepoName
	def      string
	branches map[string]core.Commit
	commits  map[core.Commit]*commit
}

type pull struct {
	PullRequest
	threads int
	files   map[string][]byte // attachments by name
}

// Host is safe for concurrent use. The zero value is not usable; call New.
type Host struct {
	mu       sync.Mutex
	repos    map[core.RepoName]*repo
	pulls    []*pull // number is the index + 1; numbers are unique per installation, as on the real host
	blobs    map[string][]byte
	seq      int
	token    string
	botUser  User
	down     bool
	rejected bool
	readOnly bool // the token may not write code, and so not attach files
	requests []string
}

// New returns an empty host. An empty token accepts any request.
func New(token string) *Host {
	return &Host{
		repos: map[core.RepoName]*repo{}, blobs: map[string][]byte{},
		token: token, botUser: User{Name: "bento@fakehost", Display: "Token owner"},
	}
}

func errNotFound(format string, a ...any) error {
	return core.Errorf(core.ReasonNotFound, format, a...)
}
func errInvalid(format string, a ...any) error {
	return core.Errorf(core.ReasonInvalidRequest, format, a...)
}

// SetDown makes every REST call fail with 503 until it is called with false.
func (h *Host) SetDown(down bool) { h.mu.Lock(); h.down = down; h.mu.Unlock() }

// RejectToken makes every REST call answer like an expired token does: 203 with the sign-in page.
func (h *Host) RejectToken(reject bool) { h.mu.Lock(); h.rejected = reject; h.mu.Unlock() }

// RefuseFiles makes the token one that may not attach files.
func (h *Host) RefuseFiles(refuse bool) { h.mu.Lock(); h.readOnly = refuse; h.mu.Unlock() }

// Attachment is a file of a pull request, or nil.
func (h *Host) Attachment(repo core.RepoName, number int, name string) []byte {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, p, err := h.pull(repo, number)
	if err != nil {
		return nil
	}
	return p.files[name]
}

// SetToken replaces the accepted token.
func (h *Host) SetToken(token string) { h.mu.Lock(); h.token = token; h.mu.Unlock() }

// SetTokenOwner names the account that writes through the REST API.
func (h *Host) SetTokenOwner(u User) { h.mu.Lock(); h.botUser = u; h.mu.Unlock() }

// Requests returns "METHOD /path" of every REST call so far.
func (h *Host) Requests() []string { h.mu.Lock(); defer h.mu.Unlock(); return slices.Clone(h.requests) }

// CreateRepository adds a repository with one commit on its default branch
// "main". It does nothing if the repository exists.
func (h *Host) CreateRepository(name core.RepoName) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.repos[name] != nil {
		return
	}
	r := &repo{name: name, def: "main", branches: map[string]core.Commit{}, commits: map[core.Commit]*commit{}}
	h.repos[name] = r
	r.branches[r.def] = h.add(r, nil, map[string]string{"README.md": h.blob([]byte("# " + string(name) + "\n"))})
}

// Commit writes files to a branch and returns the new head. A missing branch
// starts at the head of the default branch. A nil content deletes the file.
func (h *Host) Commit(name core.RepoName, branch string, files map[string][]byte) (core.Commit, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r, err := h.repo(name)
	if err != nil {
		return "", err
	}
	if branch == "" {
		branch = r.def
	}
	parent, ok := r.branches[branch]
	if !ok {
		parent = r.branches[r.def]
	}
	tree := maps.Clone(r.commits[parent].files)
	for p, b := range files {
		p = strings.TrimPrefix(path.Clean("/"+p), "/")
		if b == nil {
			delete(tree, p)
		} else {
			tree[p] = h.blob(b)
		}
	}
	id := h.add(r, []core.Commit{parent}, tree)
	r.branches[branch] = id
	return id, nil
}

// CreateBranch points a new branch at the head of from.
func (h *Host) CreateBranch(name core.RepoName, branch, from string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	r, err := h.repo(name)
	if err != nil {
		return err
	}
	at, ok := r.branches[from]
	if !ok {
		return errNotFound("branch %s does not exist", from)
	}
	r.branches[branch] = at
	return nil
}

func (h *Host) DeleteBranch(name core.RepoName, branch string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	r, err := h.repo(name)
	if err != nil {
		return err
	}
	delete(r.branches, branch)
	return nil
}

// Head returns the newest commit of a branch.
func (h *Host) Head(name core.RepoName, branch string) (core.Commit, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r, err := h.repo(name)
	if err != nil {
		return "", err
	}
	c, ok := r.branches[branch]
	if !ok {
		return "", errNotFound("branch %s does not exist", branch)
	}
	return c, nil
}

func (h *Host) OpenPullRequest(name core.RepoName, p PR) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r, err := h.repo(name)
	if err != nil {
		return 0, err
	}
	if p.Target == "" {
		p.Target = r.def
	}
	head, ok := r.branches[p.Source]
	if !ok {
		return 0, errNotFound("branch %s does not exist", p.Source)
	}
	if _, ok := r.branches[p.Target]; !ok {
		return 0, errNotFound("branch %s does not exist", p.Target)
	}
	n := len(h.pulls) + 1
	h.pulls = append(h.pulls, &pull{PullRequest: PullRequest{
		Repo: name, Number: n, Title: p.Title, Source: p.Source, Target: p.Target, Author: p.Author,
		Draft: p.Draft, State: core.PROpen, Head: head, CreatedAt: time.Now().UTC(),
		Statuses: []Status{}, Comments: []Comment{},
	}})
	return n, nil
}

func (h *Host) Retitle(name core.RepoName, number int, title string) error {
	return h.edit(name, number, func(_ *repo, p *pull) error { p.Title = title; return nil })
}

// CommentOn starts a thread, or answers in one when thread is not 0.
func (h *Host) CommentOn(name core.RepoName, number, thread int, author User, text string) (Comment, error) {
	var c Comment
	err := h.edit(name, number, func(_ *repo, p *pull) (err error) {
		c, err = p.comment(thread, author, text)
		return err
	})
	return c, err
}

// EditComment replaces the text of a comment and keeps its ID and date.
func (h *Host) EditComment(name core.RepoName, number, thread, id int, text string) error {
	return h.edit(name, number, func(_ *repo, p *pull) error { return p.editComment(thread, id, text) })
}

func (h *Host) DeleteComment(name core.RepoName, number, thread, id int) error {
	return h.edit(name, number, func(_ *repo, p *pull) error {
		c := p.find(thread, id)
		if c == nil {
			return errNotFound("comment %d/%d does not exist", thread, id)
		}
		c.Deleted, c.Text = true, ""
		return nil
	})
}

// Merge completes a pull request and returns the merge commit. A squash merge
// leaves the branch's own commits out of the target's history.
func (h *Host) Merge(name core.RepoName, number int, squash bool) (core.Commit, error) {
	var id core.Commit
	err := h.edit(name, number, func(r *repo, p *pull) error {
		if p.State != core.PROpen {
			return errInvalid("pull request %d is %s", number, p.State)
		}
		source, target := r.branches[p.Source], r.branches[p.Target]
		if source == "" || target == "" {
			return errNotFound("a branch of pull request %d no longer exists", number)
		}
		base := r.mergeBase(source, target)
		old, tree := r.commits[base].files, maps.Clone(r.commits[target].files)
		theirs := r.commits[source].files
		for f, b := range theirs { // the source wins where it changed something
			if old[f] != b {
				tree[f] = b
			}
		}
		for f := range old {
			if _, ok := theirs[f]; !ok {
				delete(tree, f)
			}
		}
		parents := []core.Commit{target}
		if !squash {
			parents = append(parents, source)
		}
		id = h.add(r, parents, tree)
		r.branches[p.Target] = id
		p.Head, p.State, p.MergeCommit = source, core.PRCompleted, id
		if _, err := p.comment(0, User{Name: "system"}, "The pull request was completed."); err != nil {
			return err
		}
		p.Comments[len(p.Comments)-1].System = true
		return nil
	})
	return id, err
}

func (h *Host) Abandon(name core.RepoName, number int) error {
	return h.edit(name, number, func(_ *repo, p *pull) error {
		if p.State != core.PROpen {
			return errInvalid("pull request %d is %s", number, p.State)
		}
		p.State = core.PRAbandoned
		return nil
	})
}

// Reactivate reopens an abandoned pull request.
func (h *Host) Reactivate(name core.RepoName, number int) error {
	return h.edit(name, number, func(_ *repo, p *pull) error {
		if p.State != core.PRAbandoned {
			return errInvalid("pull request %d is %s", number, p.State)
		}
		p.State = core.PROpen
		return nil
	})
}

// PullRequest returns a copy of everything known about one pull request.
func (h *Host) PullRequest(name core.RepoName, number int) (PullRequest, error) {
	var out PullRequest
	err := h.edit(name, number, func(_ *repo, p *pull) error {
		out = p.PullRequest
		out.Statuses, out.Comments = slices.Clone(p.Statuses), slices.Clone(p.Comments)
		return nil
	})
	return out, err
}

// ---- internals; the caller holds the lock ---------------------------------------

func (h *Host) repo(name core.RepoName) (*repo, error) {
	for n, r := range h.repos {
		if strings.EqualFold(string(n), string(name)) {
			return r, nil
		}
	}
	return nil, errNotFound("repository %s does not exist", name)
}

func (h *Host) edit(name core.RepoName, number int, fn func(*repo, *pull) error) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	r, p, err := h.pull(name, number)
	if err != nil {
		return err
	}
	return fn(r, p)
}

// pull also moves the head of an open pull request to its branch.
func (h *Host) pull(name core.RepoName, number int) (*repo, *pull, error) {
	r, err := h.repo(name)
	if err != nil {
		return nil, nil, err
	}
	if number < 1 || number > len(h.pulls) || h.pulls[number-1].Repo != r.name {
		return nil, nil, errNotFound("pull request %d does not exist in %s", number, name)
	}
	p := h.pulls[number-1]
	if c, ok := r.branches[p.Source]; ok && p.State == core.PROpen {
		p.Head = c
	}
	return r, p, nil
}

// blob stores content under its real Git blob ID.
func (h *Host) blob(b []byte) string {
	s := sha1.New()
	fmt.Fprintf(s, "blob %d\x00", len(b))
	s.Write(b)
	id := hex.EncodeToString(s.Sum(nil))
	h.blobs[id] = slices.Clone(b)
	return id
}

// add stores a commit. IDs depend only on the order of commits, so a scripted
// run gives the same hashes every time.
func (h *Host) add(r *repo, parents []core.Commit, files map[string]string) core.Commit {
	h.seq++
	sum := sha1.Sum(fmt.Appendf(nil, "commit %d %s %v", h.seq, r.name, parents))
	id := core.Commit(hex.EncodeToString(sum[:]))
	r.commits[id] = &commit{parents: parents, files: files}
	return id
}

func (r *repo) ancestors(c core.Commit) map[core.Commit]bool {
	seen := map[core.Commit]bool{}
	for todo := []core.Commit{c}; len(todo) > 0; {
		next := todo[0]
		todo = todo[1:]
		if n := r.commits[next]; n != nil && !seen[next] {
			seen[next] = true
			todo = append(todo, n.parents...)
		}
	}
	return seen
}

// mergeBase walks back breadth first from b to the first commit a also has.
func (r *repo) mergeBase(a, b core.Commit) core.Commit {
	has, seen := r.ancestors(a), map[core.Commit]bool{}
	for todo := []core.Commit{b}; len(todo) > 0; {
		c := todo[0]
		todo = todo[1:]
		if has[c] {
			return c
		}
		if !seen[c] {
			seen[c] = true
			todo = append(todo, r.commits[c].parents...)
		}
	}
	return ""
}

func (p *pull) comment(thread int, author User, text string) (Comment, error) {
	id := 1
	if thread == 0 {
		p.threads++
		thread = p.threads
	} else {
		if thread < 1 || thread > p.threads {
			return Comment{}, errNotFound("thread %d does not exist", thread)
		}
		for _, c := range p.Comments {
			if c.Thread == thread {
				id++
			}
		}
	}
	c := Comment{Thread: thread, ID: id, Author: author, Text: text, Published: time.Now().UTC()}
	p.Comments = append(p.Comments, c)
	slices.SortStableFunc(p.Comments, func(a, b Comment) int { return a.Thread - b.Thread })
	return c, nil
}

func (p *pull) find(thread, id int) *Comment {
	for i := range p.Comments {
		if c := &p.Comments[i]; c.Thread == thread && c.ID == id {
			return c
		}
	}
	return nil
}

func (p *pull) editComment(thread, id int, text string) error {
	c := p.find(thread, id)
	if c == nil {
		return errNotFound("comment %d/%d does not exist", thread, id)
	}
	c.Text = text
	c.Edited++
	return nil
}
