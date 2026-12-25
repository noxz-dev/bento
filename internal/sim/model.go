package sim

import (
	"maps"
	"slices"
	"strings"
	"time"

	"bento/internal/core"
	"bento/internal/intake"
)

// The model is what the simulator knows without asking the control process:
// what is on the Git host, and what people asked for. The invariants compare
// the control process with it.

type certainty int

const (
	no certainty = iota
	yes
	unsure
)

// pull is one pull request.
type pull struct {
	core.PRKey
	who    int // index in people
	branch string
	tag    string // normal form of the tag in the title, "" without one
	state  core.PRState
	heads  []core.Commit // every head it had
	merge  core.Commit
	// base is what the branch started from, own what it changed since.
	base, own map[string]string

	// dismissed: its environment was destroyed while it was open.
	dismissed    certainty
	dismissedTag string
	// command is the last membership command an allowed person wrote, as a comment.
	command intake.Command
	// joined is the environment that a join named when it was written. The join
	// counts for sure only while that environment lives.
	joined core.EnvID
	// stored: a join that lives in the store only, or a branch somebody added
	// with bento up. The model does not follow those, so it expects nothing.
	stored bool
}

func (p *pull) head() core.Commit { return p.heads[len(p.heads)-1] }

// held is a merged pull request that an environment must not lose.
type held struct {
	pr *pull
	// excused: somebody asked for older content after the merge.
	excused bool
}

type model struct {
	pulls []*pull
	// line is main of each repository, oldest first.
	line map[core.RepoName][]core.Commit
	// files are the migrations on each branch of the migrator, db are those in each commit.
	files map[string]map[string]string
	db    map[core.Commit]map[string]string
	// built lists the images in the registry.
	built map[string]bool // "component commit"
	// broken commits never work.
	broken map[core.Commit]bool

	// byAPI holds when an environment was last asked for through the API,
	// destroyed when one was last destroyed through it, both by name.
	byAPI, destroyed map[string]time.Time
	// living are the environments the model saw alive, as it saw them last.
	// One that is destroyed without a step of the scenario has expired.
	living map[core.EnvID]core.Environment
	// merged are the pull requests each environment held when they were merged.
	merged map[core.EnvID][]*held
	// pinned are components that a person pointed at a commit, by environment.
	pinned map[core.EnvID]map[string]bool
	// revisions remembers every revision that was read, to see one change.
	revisions map[core.EnvID]map[int]string
	// restoredAt is when the store last went back in time or lost everything.
	restoredAt time.Time
}

func newModel() *model {
	return &model{
		line: map[core.RepoName][]core.Commit{}, files: map[string]map[string]string{}, db: map[core.Commit]map[string]string{},
		built: map[string]bool{}, broken: map[core.Commit]bool{}, byAPI: map[string]time.Time{}, destroyed: map[string]time.Time{},
		living: map[core.EnvID]core.Environment{}, merged: map[core.EnvID][]*held{}, pinned: map[core.EnvID]map[string]bool{}, revisions: map[core.EnvID]map[int]string{},
	}
}

func (m *model) pull(n int) *pull {
	if len(m.pulls) == 0 {
		return nil
	}
	return m.pulls[n%len(m.pulls)]
}

func (m *model) find(key core.PRKey) *pull {
	for _, p := range m.pulls {
		if p.PRKey == key {
			return p
		}
	}
	return nil
}

// onMain tells whether a commit of main contains another one.
func (m *model) onMain(repo core.RepoName, c, contains core.Commit) bool {
	line := m.line[repo]
	at, since := slices.Index(line, c), slices.Index(line, contains)
	return at >= 0 && since >= 0 && at >= since
}

// imageSince finds a commit of main that contains c and has all images of its repository.
func (m *model) imageSince(cat core.Catalog, repo core.RepoName, c core.Commit) bool {
	line := m.line[repo]
	for i := slices.Index(line, c); i >= 0 && i < len(line); i++ {
		all := true
		for name, d := range cat.Components {
			if d.Repository == repo && d.Image != "" && !m.built[name+" "+string(line[i])] {
				all = false
			}
		}
		if all {
			return true
		}
	}
	return false
}

// ---- what a pull request asks for ------------------------------------------------

type wish int

const (
	wishNone    wish = iota // in no environment
	wishNamed               // in the environment of that name
	wishSome                // in one environment, whose name is derived
	wishUnknown             // the model cannot tell
)

// wants says where an open pull request belongs by the rules of the chapter Intake.
func (p *pull) wants() (wish, string) {
	tag, tagged := intake.ParseTag(p.tag)
	switch {
	case p.state != core.PROpen:
		return wishUnknown, ""
	case p.dismissed == yes:
		return wishNone, ""
	case p.dismissed == unsure:
		return wishUnknown, ""
	case tagged && tag.Bare:
		return wishSome, ""
	case tagged && core.ValidateEnvName(tag.Name) != nil:
		return wishNone, ""
	case tagged:
		return wishNamed, tag.Name
	case p.stored:
		return wishUnknown, ""
	case p.command.Verb == intake.VerbUp:
		return wishSome, ""
	case p.command.Verb == intake.VerbJoin && p.command.Name != "" && p.joined != "":
		return wishNamed, p.command.Name
	case p.command.Verb == intake.VerbJoin:
		return wishUnknown, ""
	}
	return wishNone, ""
}

// chosen notes that somebody picked the pull request, which ends a dismissal.
func (p *pull) chosen() {
	p.stored = true // the model does not follow joins that live in the store
	if p.dismissed != no {
		p.dismissed = unsure
	}
}

// retitled notes a new title. A dismissal ends when the control process sees
// another tag than the one it dismissed, which it may or may not, so the
// model stops being sure.
func (p *pull) retitled(title string) {
	tag, tagged := intake.ParseTag(title)
	p.tag = ""
	if tagged {
		p.tag = tag.String()
	}
	if p.dismissed != no {
		p.dismissed = unsure
	}
}

// commanded notes a comment command of somebody who may command. target is
// the living environment a join names, if there is one. A join that names none
// is refused when it is read, unless that environment appears before, and
// then the command before it still counts. The model does not follow that.
func (p *pull) commanded(text string, target core.EnvID) {
	c, ok := intake.ParseCommand(text)
	if !ok {
		return
	}
	if c.Verb == intake.VerbUp || c.Verb == intake.VerbJoin || c.Verb == intake.VerbLeave {
		p.command, p.joined = c, target
		if p.dismissed != no {
			p.dismissed = unsure
		}
	}
}

// quiet is called when the control process had the time to read everything.
// A dismissal ends when it sees another tag than the one it dismissed. A tag
// that went away and came back between two polls leaves it dismissed, and the
// model does not know which commands came after the dismissal, so in those
// cases it stays unsure.
func (m *model) quiet() {
	for _, p := range m.pulls {
		if p.dismissed == unsure && p.tag != p.dismissedTag && !p.stored {
			p.dismissed = no
		}
	}
}

// forget is called when the store went back in time or lost everything.
func (m *model) forget(all bool, now time.Time) {
	m.restoredAt = now
	m.revisions = map[core.EnvID]map[int]string{}
	for _, p := range m.pulls {
		switch {
		case all && !p.stored:
			p.dismissed, p.dismissedTag = no, ""
		case p.dismissed != no:
			p.dismissed = unsure
		}
	}
	if all {
		clear(m.byAPI)
		clear(m.destroyed)
		clear(m.merged)
		clear(m.pinned)
		for _, p := range m.pulls {
			p.stored = false
		}
	}
}

// ---- the Git host ---------------------------------------------------------------

func branchKey(repo core.RepoName, branch string) string { return string(repo) + " " + branch }

// pushed notes a new head of a branch, with the migrations it contains.
func (s *Sim) pushed(repo core.RepoName, branch string, c core.Commit) {
	m := s.model
	if branch == "main" {
		m.line[repo] = append(m.line[repo], c)
	}
	if repo == migratorRepo {
		s.gmu.Lock()
		m.db[c] = maps.Clone(m.files[branchKey(repo, branch)])
		s.gmu.Unlock()
	}
}

const migratorRepo = core.RepoName("migrator")

func (s *Sim) head(repo core.RepoName, branch string) core.Commit {
	return must(s.git.Head(repo, branch))
}

// migrations is the hook of the world: the migration files in an image.
func (s *Sim) migrations(component string, at core.Commit) map[string]string {
	if len(s.w.Cat.Components[component].Migrations) == 0 {
		return nil
	}
	s.gmu.Lock()
	defer s.gmu.Unlock()
	return maps.Clone(s.model.db[at])
}

func tagTitle(tag, branch string) string {
	return strings.TrimSpace(tag + " Work on " + branch)
}
