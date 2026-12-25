package intake

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"bento/internal/core"
)

const readers = 4 // repositories, and pull requests per repository, read at a time

// pass is one recomputation. Its phases run in order: gather reads everything,
// assign decides where each pull request belongs, apply tells the control
// service, and answer writes back to the pull requests.
type pass struct {
	*Intake
	ctx  context.Context
	now  time.Time
	errs []error

	read     map[core.RepoName]bool // repositories whose pull requests are known
	complete bool                   // every repository was read
	envs     []*core.Environment    // live, oldest first
	byID     map[core.EnvID]*core.Environment
	pulls    []*pull // open ones and merged members, oldest first
	known    map[core.PRKey]*pull
	unknown  map[core.PRKey]bool // stored members whose state could not be read
	groups   map[string]*group   // by environment name
}

// pull is a pull request with everything remembered about it.
type pull struct {
	core.PullRequest
	rec      core.PRRecord
	edits    []func(*core.PRRecord)
	mem      memory
	memKnown bool // comments were read at least once
	memDirty bool
	comments []core.PRComment // only when read in this pass
	justRead bool
	fresh    []request // commands seen for the first time, also in mem.Open
	tag      Tag
	tagged   bool

	author  core.Identity
	matched bool // the author has a sign-in

	by      core.JoinedBy
	group   *group
	problem error // why it belongs nowhere although it asks for an environment
	moved   core.Commit
}

// request is a command that has to be answered.
type request struct {
	Command
	comment core.PRComment
	refusal string
}

// group is an environment as this pass wants it.
type group struct {
	name  string
	env   *core.Environment // nil: does not exist yet
	pulls []*pull
	kept  []core.Member // members that could not be read, exactly as stored
	err   error         // why the environment does not follow
	gone  bool          // destroyed while this pass ran
}

func (in *Intake) pass(ctx context.Context, sc scope) error {
	select {
	case in.passing <- struct{}{}:
		defer func() { <-in.passing }()
	case <-ctx.Done():
		return ctx.Err()
	}
	p := &pass{
		Intake: in, ctx: ctx, now: time.Now(),
		read: map[core.RepoName]bool{}, byID: map[core.EnvID]*core.Environment{},
		known: map[core.PRKey]*pull{}, unknown: map[core.PRKey]bool{}, groups: map[string]*group{},
	}
	if err := p.gather(sc); err != nil {
		return err // the store failed; nothing can be decided
	}
	p.assign()
	// The control service reads the records when it decides whether a destroyed
	// environment may come back, so a dismissal that ended has to be there first.
	for _, pl := range p.pulls {
		p.fail(p.saveRecord(p.ctx, pl))
	}
	for _, name := range slices.Sorted(maps.Keys(p.groups)) {
		p.apply(p.groups[name])
	}
	p.remember()
	p.followBranches()
	p.answer()
	return errors.Join(append(p.errs, ctx.Err())...)
}

func (p *pass) fail(err error) {
	if err != nil {
		p.errs = append(p.errs, err)
	}
}

func alive(e core.Environment) bool {
	return e.Goal != core.GoalDestroyed && e.State != core.StateDestroying && e.State != core.StateDestroyed
}

// ---- gather ---------------------------------------------------------------------

func (p *pass) gather(sc scope) error {
	envs, err := p.Store.Environments(p.ctx, false)
	if err != nil {
		return err
	}
	repos := map[core.RepoName]bool{}
	for r := range p.Central().Repositories() {
		repos[r] = true
	}
	for i := range envs {
		e := &envs[i]
		if !alive(*e) || e.Name == core.MainEnvName {
			continue
		}
		p.envs = append(p.envs, e)
		p.byID[e.ID] = e
		for _, m := range e.Layers.Members {
			repos[m.Repo] = true // a repository may have left the catalog; its pull requests still end
		}
	}

	failing := map[core.RepoName]error{}
	var mu sync.Mutex
	var found []core.PullRequest
	var g errgroup.Group
	g.SetLimit(readers)
	for repo := range repos {
		if sc.repos != nil && !sc.repos[repo] {
			continue
		}
		g.Go(func() error {
			prs, err := p.Provider.ListPullRequests(p.ctx, repo)
			mu.Lock()
			if err != nil {
				failing[repo] = err
			} else {
				p.read[repo] = true
				found = append(found, prs...)
			}
			mu.Unlock()
			if err == nil {
				err = p.Resolver.TrackMain(p.ctx, repo)
				mu.Lock()
				p.fail(err)
				mu.Unlock()
			}
			return nil
		})
	}
	_ = g.Wait()
	p.complete = len(p.read) == len(repos)
	p.record(failing, sc.repos == nil && p.complete)
	p.show(found)

	seen := map[core.PRKey]bool{}
	for _, pr := range found {
		seen[pr.PRKey] = true
	}
	if err := p.noteClosed(seen, repos, sc.repos == nil); err != nil {
		return err
	}
	// A member that left the open list was completed or abandoned, or the list raced with a change.
	for _, e := range p.envs {
		for _, m := range e.Layers.Members {
			if !p.read[m.Repo] || seen[m.PRKey] {
				continue
			}
			seen[m.PRKey] = true
			pr, err := p.Provider.GetPullRequest(p.ctx, m.PRKey)
			if err != nil {
				p.unknown[m.PRKey] = true
				p.fail(err)
				continue
			}
			found = append(found, pr)
		}
	}
	slices.SortFunc(found, func(a, b core.PullRequest) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.Repo, b.Repo), cmp.Compare(a.Number, b.Number))
	})
	for _, pr := range found {
		pl, err := p.load(pr)
		if err != nil {
			return err
		}
		p.pulls = append(p.pulls, pl)
		p.known[pr.PRKey] = pl
	}
	g = errgroup.Group{}
	g.SetLimit(readers)
	for _, pl := range p.pulls {
		if pl.State != core.PROpen || (!sc.comments && pl.memKnown) {
			continue
		}
		g.Go(func() error {
			cs, err := p.Provider.ListComments(p.ctx, pl.PRKey)
			if err != nil {
				mu.Lock()
				p.fail(err)
				mu.Unlock()
				return nil
			}
			slices.SortStableFunc(cs, func(a, b core.PRComment) int { return cmp.Compare(stamp(a), stamp(b)) })
			pl.comments, pl.justRead, pl.memKnown = cs, true, true
			return nil
		})
	}
	return g.Wait()
}

// noteClosed marks the records of pull requests that are not open any more, so
// that the store can forget them in time. A list that raced with a change is put
// right by the next pass.
func (p *pass) noteClosed(open map[core.PRKey]bool, repos map[core.RepoName]bool, all bool) error {
	records, err := p.Store.PRRecords(p.ctx)
	if err != nil {
		return err
	}
	for _, r := range records {
		left := all && !repos[r.Repo] // the repository is not in the catalog any more
		if !p.read[r.Repo] && !left || open[r.PRKey] == r.ClosedAt.IsZero() {
			continue
		}
		var at time.Time
		if !open[r.PRKey] {
			at = p.now
		}
		if _, err := p.Store.UpdatePRRecord(p.ctx, r.PRKey, func(r *core.PRRecord) { r.ClosedAt = at }); err != nil {
			return err
		}
	}
	return nil
}

// show keeps what was read for Open.
func (p *pass) show(found []core.PullRequest) {
	open := map[core.RepoName][]core.PullRequest{}
	for _, pr := range found {
		if pr.State == core.PROpen {
			open[pr.Repo] = append(open[pr.Repo], pr)
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for repo := range p.read {
		p.open[repo] = Reading{At: p.now, PullRequests: open[repo]}
	}
}

// record updates what Health reports and logs a change once, not on every poll.
func (p *pass) record(failing map[core.RepoName]error, full bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for repo := range p.read {
		delete(p.health.Failing, repo)
	}
	if len(p.read) > 0 {
		p.health.TokenRejected = false
	}
	for _, repo := range slices.Sorted(maps.Keys(failing)) {
		err := failing[repo]
		p.fail(err)
		if errors.Is(err, core.ErrTokenRejected) {
			p.health.TokenRejected = true
		}
		if p.health.Failing[repo] == "" {
			slog.Warn("repository cannot be read; its members stay as they are", "repository", repo, "error", err)
		}
		p.health.Failing[repo] = err.Error()
	}
	if full {
		p.health.LastPoll = p.now
	}
}

func (p *pass) load(pr core.PullRequest) (*pull, error) {
	pl := &pull{PullRequest: pr}
	var err error
	if pl.rec, err = p.Store.PRRecord(p.ctx, pr.PRKey); err != nil {
		return nil, err
	}
	pl.rec.PRKey = pr.PRKey
	if pl.mem, pl.memKnown, err = p.loadMemory(p.ctx, pr.PRKey); err != nil {
		return nil, err
	}
	pl.tag, pl.tagged = ParseTag(pr.Title)
	pl.author, pl.matched = p.identity(pr.Author)
	return pl, nil
}

// identity falls back to the bare account, which creates things but matches no
// sign-in.
func (p *pass) identity(u core.GitUser) (core.Identity, bool) {
	if id, ok := p.Identity(u); ok {
		return id, true
	}
	return core.Identity{Kind: core.IdentityUser, ID: strings.ToLower(u.ID), Name: u.Name}, false
}

// ---- assign ---------------------------------------------------------------------

func (p *pass) assign() {
	for _, e := range p.envs {
		g := &group{name: e.Name, env: e}
		p.groups[e.Name] = g
		for _, key := range slices.Sorted(maps.Keys(e.Layers.Members)) {
			if m := e.Layers.Members[key]; !p.read[m.Repo] || p.unknown[m.PRKey] {
				g.kept = append(g.kept, m)
			}
		}
	}
	var derived, joins []*pull
	for _, pl := range p.pulls {
		stored, by := p.stored(pl.PRKey)
		if pl.State != core.PROpen {
			// A merged member is held by the environment it was in, whatever its title says now.
			if pl.State == core.PRCompleted && stored != nil {
				p.put(pl, stored.Name, by)
			}
			continue
		}
		p.settle(pl)
		if pl.rec.Dismissed {
			continue
		}
		if pl.tagged {
			switch err := core.ValidateEnvName(pl.tag.Name); {
			case pl.tag.Bare:
				pl.by = core.JoinedByTag
				derived = append(derived, pl)
			case err != nil:
				pl.problem = err
			default:
				p.put(pl, pl.tag.Name, core.JoinedByTag)
			}
			continue
		}
		if e := p.byID[pl.rec.StoreJoin]; e != nil {
			p.put(pl, e.Name, storeJoin(pl.rec.JoinedBy))
			continue
		}
		cmd, commanded := pl.mem.last(pl.rec.DismissedCmd)
		switch {
		case commanded && cmd.Verb == VerbUp:
			pl.by = core.JoinedByComment
			derived = append(derived, pl)
		case commanded && cmd.Verb == VerbJoin:
			joins = append(joins, pl)
		case commanded: // leave
		case stored != nil && (!pl.memKnown || by == core.JoinedByCLI || by == core.JoinedBySuggestion):
			// Joined by click or CLI, or its comments were never readable.
			p.put(pl, stored.Name, by)
		default:
			if e := p.follower(pl); e != nil {
				pl.change(func(r *core.PRRecord) { r.StoreJoin, r.JoinedBy = e.ID, core.JoinedByCLI })
				p.put(pl, e.Name, core.JoinedByCLI)
			}
		}
	}
	// Explicit names are in place now, so a derived name sees who has taken it.
	for _, pl := range derived {
		p.put(pl, p.deriveName(pl), pl.by)
	}
	for _, pl := range joins {
		cmd, _ := pl.mem.last(pl.rec.DismissedCmd)
		if p.groups[cmd.Name] == nil {
			pl.problem = core.Errorf(core.ReasonNotFound, "there is no environment named %s; /bento up creates one", cmd.Name)
			continue
		}
		p.put(pl, cmd.Name, core.JoinedByComment)
	}
}

func storeJoin(by core.JoinedBy) core.JoinedBy {
	if by == core.JoinedByCLI {
		return by
	}
	return core.JoinedBySuggestion
}

func (p *pass) put(pl *pull, name string, by core.JoinedBy) {
	g := p.groups[name]
	if g == nil {
		g = &group{name: name}
		p.groups[name] = g
	}
	g.pulls = append(g.pulls, pl)
	pl.group, pl.by = g, by
}

// stored returns the environment that has the pull request as a member now. One
// in conflict keeps its list, also of members that have gone to another one
// since, so it only counts when there is no other.
func (p *pass) stored(key core.PRKey) (at *core.Environment, by core.JoinedBy) {
	for _, e := range p.envs {
		m, ok := e.Layers.Members[key.String()]
		if ok && (at == nil || at.Conflict != "") {
			at, by = e, m.JoinedBy
		}
	}
	return at, by
}

// deriveName applies the grouping rule: the same full branch name shares an
// environment, a different branch with the same short name gets a hash suffix.
func (p *pass) deriveName(pl *pull) string {
	plain, suffixed := core.NameFromBranch(pl.SourceBranch, false), core.NameFromBranch(pl.SourceBranch, true)
	if e := p.byID[pl.mem.LastEnv]; e != nil && (e.Name == plain || e.Name == suffixed) {
		return e.Name
	}
	g := p.groups[plain]
	switch {
	case g != nil && g.hasBranch(pl.SourceBranch):
		return plain
	case p.groups[suffixed] != nil, g != nil:
		return suffixed
	}
	return plain
}

func (g *group) hasBranch(branch string) bool {
	if g.env != nil {
		for _, m := range g.env.Layers.Members {
			if m.Branch == branch {
				return true
			}
		}
		for _, o := range g.env.Layers.Overrides {
			if o.Ref == branch {
				return true
			}
		}
	}
	return slices.ContainsFunc(g.pulls, func(pl *pull) bool { return pl.SourceBranch == branch })
}

// follower finds the environment in which an override from bento up already
// follows the pull request's branch.
func (p *pass) follower(pl *pull) *core.Environment {
	var found *core.Environment
	for _, e := range p.envs {
		for name, o := range e.Layers.Overrides {
			if o.Ref != pl.SourceBranch || o.Pinned || p.repoOf(e, name) != pl.Repo {
				continue
			}
			if found == nil || e.Creator.Same(pl.author) && !found.Creator.Same(pl.author) {
				found = e
			}
		}
	}
	return found
}

func (p *pass) repoOf(e *core.Environment, component string) core.RepoName {
	if d, ok := p.Central().Components[component]; ok {
		return d.Repository
	}
	rev, err := p.Store.Revision(p.ctx, e.ID, e.Revision)
	if err != nil {
		p.fail(err)
		return ""
	}
	return rev.Descriptors[component].Repository
}

// settle brings the record up to date: dismissals, new comments, and what ends a dismissal.
func (p *pass) settle(pl *pull) {
	if pl.rec.Dismissed && pl.rec.DismissedCmd == "" {
		at := max(pl.rec.LastCommentAt, Until(p.now))
		pl.change(func(r *core.PRRecord) { r.DismissedCmd = at })
	}
	if id := pl.rec.Env; id != "" && p.byID[id] == nil && !pl.rec.Dismissed {
		e, err := p.Store.Environment(p.ctx, id)
		switch {
		case core.IsReason(err, core.ReasonNotFound), err == nil && !alive(e):
			// The tag that counted is the one the environment was built from. A tag
			// changed since then is already the new action that ends the dismissal.
			tag := tagKey(pl.Title)
			if m, ok := e.Layers.Members[pl.PRKey.String()]; ok {
				tag = tagKey(m.Title)
			}
			at := max(pl.rec.LastCommentAt, Until(p.now))
			pl.change(func(r *core.PRRecord) {
				r.Dismissed, r.DismissedTag, r.DismissedCmd, r.Env, r.StoreJoin = true, tag, at, "", ""
			})
		case err != nil:
			p.fail(err)
		}
	}
	p.readComments(pl)
	if pl.rec.Dismissed && tagKey(pl.rec.DismissedTag) != tagKey(pl.Title) {
		pl.change(undismiss)
	}
}

func undismiss(r *core.PRRecord) { r.Dismissed, r.Env = false, "" }

func tagKey(title string) string {
	if t, ok := ParseTag(title); ok {
		return t.String()
	}
	return ""
}

func (p *pass) readComments(pl *pull) {
	newest := pl.rec.LastCommentAt
	for _, c := range pl.comments {
		if slices.Contains(pl.mem.Seen, c.ID) {
			continue
		}
		pl.mem.Seen = append(pl.mem.Seen, c.ID)
		pl.memDirty = true
		newest = max(newest, stamp(c))
		cmd, ok := ParseCommand(c.Text)
		if !ok || own(c.Text) {
			continue
		}
		req := request{Command: cmd, comment: c}
		p.accept(pl, &req)
		pl.fresh = append(pl.fresh, req)
		pl.mem.Open = append(pl.mem.Open, open{Command: req.Command, Refusal: req.refusal, Thread: c.ThreadID, By: c.Author, At: c.CreatedAt})
		if req.refusal != "" || !cmd.Verb.membership() {
			continue
		}
		pl.mem.Commands = append(pl.mem.Commands, recorded{At: stamp(c), Verb: cmd.Verb, Name: req.Name})
		slices.SortFunc(pl.mem.Commands, func(a, b recorded) int { return cmp.Compare(a.At, b.At) })
		if stamp(c) <= pl.rec.DismissedCmd {
			continue
		}
		pl.change(func(r *core.PRRecord) { r.StoreJoin = "" })
		if cmd.Verb != VerbLeave && pl.rec.Dismissed {
			pl.change(undismiss)
		}
	}
	if newest != pl.rec.LastCommentAt {
		pl.change(func(r *core.PRRecord) { r.LastCommentAt = newest })
	}
	if pl.justRead && pl.mem.Seen == nil {
		pl.mem.Seen, pl.memDirty = []string{}, true // an empty list means read, no memory means not read
	}
}

// accept completes the name of a join and checks who may command: the pull
// request's author and everybody who can sign in to Bento.
func (p *pass) accept(pl *pull, req *request) {
	from := p.current(pl)
	target := from
	switch req.Verb {
	case VerbJoin:
		if req.Name == "" {
			offered := offers(pl.comments, req.comment.ThreadID)
			if len(offered) != 1 {
				req.refusal = "Name the environment: `/bento join <name>`."
				return
			}
			req.Name = offered[0]
		}
		if err := core.ValidateEnvName(req.Name); err != nil {
			req.refusal = sentence(message(err))
			return
		}
		target = p.envNamed(req.Name)
		// An old command read for the first time belongs to a restored store, where
		// the environment may appear later in this pass or in the next.
		if target == nil && p.now.Sub(req.comment.CreatedAt) <= oneTimeLimit && !p.wanted(req.Name) {
			req.refusal = "There is no environment named " + code(req.Name) + ". `/bento up` creates one for this branch."
			return
		}
	case VerbUp:
		for _, suffixed := range []bool{false, true} {
			if e := p.envNamed(core.NameFromBranch(pl.SourceBranch, suffixed)); e != nil && target == nil {
				target = e
			}
		}
	}
	by := req.comment.Author
	if strings.EqualFold(by.ID, pl.Author.ID) {
		return
	}
	if _, ok := p.Identity(by); !ok {
		req.refusal = "Nothing happened. Only the author of this pull request and people who can sign in to Bento can use commands here."
	}
}

// wanted reports whether some title asks for an environment of that name, which
// this pass is therefore about to create.
func (p *pass) wanted(name string) bool {
	return slices.ContainsFunc(p.pulls, func(pl *pull) bool {
		return pl.State == core.PROpen && pl.tagged && !pl.rec.Dismissed &&
			(pl.tag.Name == name || (pl.tag.Bare && core.NameFromBranch(pl.SourceBranch, false) == name))
	})
}

func (p *pass) envNamed(name string) *core.Environment {
	for _, e := range p.envs {
		if e.Name == name {
			return e
		}
	}
	return nil
}

func (p *pass) current(pl *pull) *core.Environment {
	if e, _ := p.stored(pl.PRKey); e != nil {
		return e
	}
	return p.byID[pl.rec.Env]
}
