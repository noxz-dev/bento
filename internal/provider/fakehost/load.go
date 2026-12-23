package fakehost

import (
	"slices"

	"bento/internal/core"
)

// Snapshot is the content of a repository that lives somewhere else.
type Snapshot struct {
	Default  string
	Branches map[string]core.Commit
	Commits  []SnapshotCommit // every ancestor of the branches that Has does not know
}

type SnapshotCommit struct {
	ID      core.Commit
	Parents []core.Commit
	Files   map[string][]byte
}

// Has tells whether the host already knows a commit.
func (h *Host) Has(name core.RepoName, at core.Commit) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.repos[name]
	return r != nil && r.commits[at] != nil
}

// Load adds a repository, or brings it to a newer state. Its commits keep their
// IDs. Commits that no branch has any more stay known, as on a real host.
func (h *Host) Load(name core.RepoName, s Snapshot) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.repos[name]
	if r == nil {
		r = &repo{name: name, commits: map[core.Commit]*commit{}}
		h.repos[name] = r
	}
	for _, c := range s.Commits {
		files := make(map[string]string, len(c.Files))
		for p, b := range c.Files {
			files[p] = h.blob(b)
		}
		r.commits[c.ID] = &commit{id: c.ID, parents: slices.Clone(c.Parents), files: files}
	}
	r.def, r.branches = s.Default, s.Branches
}
