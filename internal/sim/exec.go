package sim

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing/synctest"
	"time"

	"bento/internal/control"
	"bento/internal/core"
	"bento/internal/driver/fake"
	"bento/internal/hygiene"
	"bento/internal/intake"
	"bento/internal/provider/fakehost"
	"bento/internal/reconciler/reconcilertest"
)

var outside = reconcilertest.Outside

// apply carries out one step.
func (s *Sim) apply(st Step) {
	switch st.Kind {
	case Open, Retitle, Push, Rebase, Merge, Abandon, Reactivate, Comment, MainMoves:
		if s.gitDown == 0 { // nobody reaches a Git host that is down
			s.onGit(st)
		}
	case Settle:
		s.settle()
	case Crash, Restart, Restore, Wipe, CutRunner, LoseReply, Duplicate, Delay, StaleState, GitDown, RejectToken, GitStale,
		RegistryDown, ServerDown, ServerFail, SlowStart, CrashLoop, Kill, FailJob, SlowJob, LoseHost, BlobsDown:
		s.fault(st)
	default:
		s.onAPI(st)
	}
}

// ---- the Git host ----------------------------------------------------------------

func (s *Sim) onGit(st Step) {
	m := s.model
	if st.Kind == Open {
		s.open(st)
		return
	}
	if st.Kind == MainMoves {
		files := map[string][]byte{"README.md": fmt.Appendf(nil, "main of %s, change %d", st.Repo, len(m.line[st.Repo]))}
		if st.Repo == migratorRepo && st.Alt%2 == 0 {
			path := fmt.Sprintf("db/0%02d_main.sql", len(m.line[st.Repo])+1)
			s.migration(files, "main", path, "-- "+path)
		}
		c := must(s.git.Commit(st.Repo, "main", files))
		s.pushed(st.Repo, "main", c)
		s.build(st.Repo, c, st.Build, st.Alt)
		return
	}
	p := m.pull(st.N)
	if p == nil {
		return
	}
	switch st.Kind {
	case Retitle:
		if p.state == core.PROpen {
			must(0, s.git.Retitle(p.Repo, p.Number, tagTitle(st.Name, p.branch)))
			p.retitled(st.Name)
		}
	case Push:
		if p.state != core.PROpen {
			return
		}
		files := map[string][]byte{"change.txt": fmt.Appendf(nil, "%s, push %d", p.branch, len(p.heads))}
		if p.Repo == migratorRepo && st.Alt%3 != 2 {
			path := fmt.Sprintf("db/1%02d_%d.sql", p.Number, len(p.heads))
			text := "-- " + path
			if own := sortedKeys(p.own); st.Alt%3 == 1 && len(own) > 0 { // a migration that may be applied already is edited
				path, text = own[0], fmt.Sprintf("-- %s, edit %d", own[0], len(p.heads))
			}
			p.own[path] = s.migration(files, p.branch, path, text)
		}
		c := must(s.git.Commit(p.Repo, p.branch, files))
		p.heads = append(p.heads, c)
		if st.Flag {
			s.breakCommit(p.Repo, c)
		}
		s.pushed(p.Repo, p.branch, c)
		s.build(p.Repo, c, st.Build, st.Alt)
	case Rebase:
		if p.state != core.PROpen {
			return
		}
		// A forced push: the branch starts again at main and gets its own changes back.
		must(0, s.git.CreateBranch(p.Repo, p.branch, "main"))
		files := map[string][]byte{"change.txt": fmt.Appendf(nil, "%s, rebased %d", p.branch, len(p.heads))}
		if p.Repo == migratorRepo {
			s.gmu.Lock()
			p.base = maps.Clone(m.files[branchKey(p.Repo, "main")])
			m.files[branchKey(p.Repo, p.branch)] = maps.Clone(p.base)
			s.gmu.Unlock()
			for path, text := range p.own {
				s.migration(files, p.branch, path, text)
			}
		}
		c := must(s.git.Commit(p.Repo, p.branch, files))
		p.heads = append(p.heads, s.head(p.Repo, "main"), c)
		s.pushed(p.Repo, p.branch, c)
		s.build(p.Repo, c, st.Build, st.Alt)
	case Merge:
		if p.state != core.PROpen {
			return
		}
		holders := s.holders(p)
		c, err := s.git.Merge(p.Repo, p.Number, st.Flag)
		if err != nil {
			return
		}
		p.state, p.merge = core.PRCompleted, c
		if p.Repo == migratorRepo {
			s.gmu.Lock()
			main := m.files[branchKey(p.Repo, "main")]
			for path, text := range m.files[branchKey(p.Repo, p.branch)] {
				if p.base[path] != text {
					main[path] = text
				}
			}
			s.gmu.Unlock()
		}
		s.pushed(p.Repo, "main", c)
		for _, id := range holders {
			m.merged[id] = append(m.merged[id], &held{pr: p})
		}
		s.build(p.Repo, c, st.Build, st.Alt)
	case Abandon:
		if p.state == core.PROpen && s.git.Abandon(p.Repo, p.Number) == nil {
			p.state = core.PRAbandoned
		}
	case Reactivate:
		if p.state == core.PRAbandoned && s.git.Reactivate(p.Repo, p.Number) == nil {
			p.state = core.PROpen
		}
	case Comment:
		if p.state != core.PROpen {
			return
		}
		who := people[p.who]
		if st.Alt != 0 {
			who = people[st.Who%len(people)]
		}
		must(s.git.CommentOn(p.Repo, p.Number, 0, who.git, st.Name))
		c, isCommand := intake.ParseCommand(st.Name)
		switch {
		case who.id.Same(people[p.who].id):
			var target core.EnvID
			if e, ok := s.envNamed(c.Name); ok && isCommand && c.Verb == intake.VerbJoin {
				target = e.ID
			}
			p.commanded(st.Name, target)
		case isCommand && (c.Verb == intake.VerbUp || c.Verb == intake.VerbJoin || c.Verb == intake.VerbLeave):
			// Whether somebody else may command depends on the environment at
			// the moment the comment is read. The model does not follow that.
			p.stored = true
		}
	}
}

// migration puts one migration file into a commit and into the model of its branch.
func (s *Sim) migration(files map[string][]byte, branch, path, text string) string {
	files[path] = []byte(text)
	s.gmu.Lock()
	defer s.gmu.Unlock()
	key := branchKey(migratorRepo, branch)
	if s.model.files[key] == nil {
		s.model.files[key] = map[string]string{}
	}
	s.model.files[key][path] = text
	return text
}

func (s *Sim) open(st Step) {
	m := s.model
	branch := st.Branch
	for _, p := range m.pulls {
		if p.Repo == st.Repo && p.branch == branch {
			branch = fmt.Sprintf("%s-%d", st.Branch, len(m.pulls))
		}
	}
	must(0, s.git.CreateBranch(st.Repo, branch, "main"))
	p := &pull{who: st.Who % len(people), branch: branch, state: core.PROpen, own: map[string]string{}}
	files := map[string][]byte{"change.txt": []byte(branch)}
	if st.Repo == migratorRepo {
		s.gmu.Lock()
		p.base = maps.Clone(m.files[branchKey(st.Repo, "main")])
		m.files[branchKey(st.Repo, branch)] = maps.Clone(p.base)
		s.gmu.Unlock()
		if st.Alt%2 == 0 {
			path := fmt.Sprintf("db/1%02d_0.sql", len(m.pulls)+1)
			p.own[path] = s.migration(files, branch, path, "-- "+path)
		}
	}
	c := must(s.git.Commit(st.Repo, branch, files))
	n := must(s.git.OpenPullRequest(st.Repo, fakehost.PR{Title: tagTitle(st.Name, branch), Source: branch, Author: people[p.who].git, Draft: st.Flag}))
	p.PRKey, p.heads = core.PRKey{Repo: st.Repo, Number: n}, []core.Commit{c}
	p.retitled(st.Name)
	m.pulls = append(m.pulls, p)
	s.pushed(st.Repo, branch, c)
	s.build(st.Repo, c, st.Build, st.Alt)
}

// holders lists the environments that have an open pull request as a member,
// when the model agrees that it belongs there.
func (s *Sim) holders(p *pull) []core.EnvID {
	wish, name := p.wants()
	var out []core.EnvID
	for _, e := range s.alive() {
		if m, ok := e.Layers.Members[p.PRKey.String()]; ok && m.State == core.PROpen && (wish == wishSome || wish == wishNamed && name == e.Name) {
			out = append(out, e.ID)
		}
	}
	return out
}

// breakCommit makes a commit one that never works: its services do not get
// healthy and its jobs fail.
func (s *Sim) breakCommit(repo core.RepoName, c core.Commit) {
	s.model.broken[c] = true
	for name, d := range s.w.Cat.Components {
		if d.Repository == repo {
			s.w.Break(name, c, true)
		}
	}
}

// build runs the pipeline of a commit.
func (s *Sim) build(repo core.RepoName, c core.Commit, how Build, alt int) {
	wait := 20 * time.Second
	if how == BuildLate {
		wait = time.Duration(4+alt) * time.Minute
	}
	if how == BuildNever {
		return
	}
	s.later(wait, func() {
		if how == BuildFailed {
			s.hint(repo, c, false)
			return
		}
		var names []string
		for name, d := range s.w.Cat.Components {
			if d.Repository == repo && d.Image != "" {
				names = append(names, name)
			}
		}
		slices.Sort(names)
		if how == BuildPartial {
			names = names[1:]
		}
		s.gmu.Lock()
		for _, name := range names {
			s.w.Registry.Push(s.w.Cat.Components[name].Image, c)
			s.model.built[name+" "+string(c)] = true
		}
		s.gmu.Unlock()
		if how != BuildQuiet {
			s.hint(repo, c, true)
		}
	})
}

// hint is what the image hint of the API does, as in package serve.
func (s *Sim) hint(repo core.RepoName, c core.Commit, ok bool) {
	p := s.current()
	if p == nil {
		return // the pipeline does not try again
	}
	if err := s.w.Store.SaveBuildResult(p.ctx, repo, c, ok); err != nil {
		return
	}
	p.intake.Poke(repo)
	envs, _ := s.w.Store.Environments(p.ctx, false)
	for _, e := range envs {
		p.manager.Notify(e.ID)
	}
}

// later runs f after some time, unless the run ends first.
func (s *Sim) later(d time.Duration, f func()) {
	s.bg.Go(func() {
		select {
		case <-time.After(d):
			f()
		case <-s.ctx.Done():
		}
	})
}

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }

// ---- the API ---------------------------------------------------------------------

// api calls the control service as a client and looks at the answer.
func api[T any](s *Sim, do func(ctx context.Context, ops *control.Service) (T, error)) (T, error) {
	out, err := call(s, do)
	if err == nil {
		s.hidden("an API response", out)
	}
	return out, err
}

// hidden checks that something people can read holds no sensitive value.
func (s *Sim) hidden(where string, v any) {
	if st, ok := v.(core.Status); ok {
		st.Login = nil // who may change it gets the login on purpose
		v = st
	}
	text, _ := json.Marshal(v)
	if id, ok := s.seen.anyLeak(string(text)); ok {
		s.violate("Secrets stay hidden", "%s holds a sensitive value of %s", where, s.nameOf(id))
	}
}

func (s *Sim) alive() []core.Environment {
	envs, err := s.w.Store.Environments(outside(), false)
	if err != nil {
		s.t.Fatal(err)
	}
	var out []core.Environment
	for _, e := range envs {
		if e.Goal != core.GoalDestroyed && e.State != core.StateDestroyed {
			out = append(out, e)
		}
	}
	return out
}

func (s *Sim) envNamed(name string) (core.Environment, bool) {
	for _, e := range s.alive() {
		if e.Name == name {
			return e, true
		}
	}
	return core.Environment{}, false
}

// nameOf makes an ID readable in a message. The ID stays out of it, because
// it differs from run to run.
func (s *Sim) nameOf(id core.EnvID) string {
	e, err := s.w.Store.Environment(outside(), id)
	if err != nil {
		return "an environment the store does not know"
	}
	return e.Name
}

// change runs an operation that changes one environment and checks who may do it.
func (s *Sim) change(st Step, what string, do func(ctx context.Context, ops *control.Service, who core.Identity) (core.ChangeResult, error)) (core.ChangeResult, bool) {
	who := actor(st.Who)
	before, known := s.envNamed(st.Name)
	if s.out != nil {
		s.out.touched[st.Name] = true
	}
	res, err := api(s, func(ctx context.Context, ops *control.Service) (core.ChangeResult, error) { return do(ctx, ops, who) })
	if err != nil {
		return res, false
	}
	after, err := s.w.Store.Environment(outside(), before.ID)
	if !known || err != nil {
		return res, true
	}
	s.right(st, after, what)
	return res, true
}

// right checks one who could do something. The creator of an environment never changes.
func (s *Sim) right(st Step, e core.Environment, what string) {
	who, mine := actor(st.Who), e.Creator.Same(actor(st.Who))
	if who.Kind == core.IdentityAgent && !mine || e.Name == core.MainEnvName && !who.Admin {
		s.violate("Rights", "%s did not create %s and could %s", actorName(st.Who), st.Name, what)
	}
}

func (s *Sim) onAPI(st Step) {
	m, who := s.model, actor(st.Who)
	switch st.Kind {
	case Create:
		s.create(st)
	case Override:
		e, ok := s.envNamed(st.Name)
		if !ok {
			return
		}
		var component string
		for _, name := range sortedKeys(s.w.Cat.Components) {
			if s.w.Cat.Components[name].Repository == st.Repo {
				component = name
				break
			}
		}
		req := core.UpdateRequest{Remove: []string{component}}
		if !st.Flag {
			line := m.line[st.Repo]
			req = core.UpdateRequest{Set: map[string]core.Override{component: {Commit: line[st.N%len(line)]}}}
		}
		if _, ok := s.change(st, "override a component", func(ctx context.Context, ops *control.Service, who core.Identity) (core.ChangeResult, error) {
			return ops.Update(ctx, who, st.Name, req)
		}); ok {
			if m.pinned[e.ID] == nil {
				m.pinned[e.ID] = map[string]bool{}
			}
			for name, d := range s.w.Cat.Components {
				if d.Repository == st.Repo {
					m.pinned[e.ID][name] = true
				}
			}
		}
	case Rollback:
		e, ok := s.envNamed(st.Name)
		if !ok {
			return
		}
		number := 1 + st.N%max(e.Revision, 1)
		if _, ok := s.change(st, "roll it back", func(ctx context.Context, ops *control.Service, who core.Identity) (core.ChangeResult, error) {
			return ops.Rollback(ctx, who, st.Name, number, core.ConfirmRequest{Confirm: true})
		}); ok {
			// Somebody asked for old content, so what was merged before may be missing now.
			for _, h := range m.merged[e.ID] {
				h.excused = true
			}
		}
	case Stop:
		s.change(st, "stop it", func(ctx context.Context, ops *control.Service, who core.Identity) (core.ChangeResult, error) {
			return ops.Stop(ctx, who, st.Name, false)
		})
	case Start:
		s.change(st, "start it", func(ctx context.Context, ops *control.Service, who core.Identity) (core.ChangeResult, error) {
			return ops.Start(ctx, who, st.Name, false)
		})
	case Reset:
		if _, ok := s.change(st, "reset its data", func(ctx context.Context, ops *control.Service, who core.Identity) (core.ChangeResult, error) {
			return ops.ResetData(ctx, who, st.Name, core.ResetRequest{Confirm: !st.Flag})
		}); ok && st.Flag {
			s.violate("Guardrails", "the data of %s was reset without a confirmation", st.Name)
		}
	case Save:
		s.change(st, "save its data", func(ctx context.Context, ops *control.Service, who core.Identity) (core.ChangeResult, error) {
			return ops.SaveData(ctx, who, st.Name, core.SaveDataRequest{Name: savedName(st.N)})
		})
	case Load:
		if st.Flag {
			api(s, func(ctx context.Context, ops *control.Service) (core.ChangeResult, error) {
				return ops.Create(ctx, who, core.CreateRequest{Name: "from-" + savedName(st.N), Data: savedName(st.N)})
			})
			return
		}
		s.change(st, "load saved data into it", func(ctx context.Context, ops *control.Service, who core.Identity) (core.ChangeResult, error) {
			return ops.ResetData(ctx, who, st.Name, core.ResetRequest{Data: savedName(st.N), Confirm: true})
		})
	case Discard:
		api(s, func(ctx context.Context, ops *control.Service) (struct{}, error) {
			return struct{}{}, ops.DeleteSavedData(ctx, who, savedName(st.N))
		})
	case Extend:
		s.change(st, "extend it", func(ctx context.Context, ops *control.Service, who core.Identity) (core.ChangeResult, error) {
			return ops.Extend(ctx, who, st.Name, core.Duration(st.D), false)
		})
	case Destroy:
		s.destroy(st)
	case Redeploy:
		s.change(st, "redeploy it", func(ctx context.Context, ops *control.Service, who core.Identity) (core.ChangeResult, error) {
			return ops.Redeploy(ctx, who, st.Name, core.RedeployRequest{})
		})
	case Refresh:
		s.change(st, "refresh it", func(ctx context.Context, ops *control.Service, who core.Identity) (core.ChangeResult, error) {
			return ops.Refresh(ctx, who, st.Name, false)
		})
	case RunJob:
		before, known := s.envNamed(st.Name)
		_, err := api(s, func(ctx context.Context, ops *control.Service) (core.JobRun, error) {
			return ops.RunJob(ctx, who, st.Name, core.RunJobRequest{Component: "e2e", Params: map[string]string{"GREP": "smoke"}})
		})
		if err == nil && known {
			s.right(st, before, "run a job")
		}
	case Join:
		p := m.pull(st.N)
		if p == nil {
			return
		}
		if _, ok := s.change(st, "add a pull request", func(ctx context.Context, ops *control.Service, who core.Identity) (core.ChangeResult, error) {
			return ops.JoinPullRequest(ctx, who, st.Name, p.PRKey, false)
		}); ok {
			p.stored = true
		}
		p.chosen() // a call that died half way may have stored the join
	case Choose:
		s.choose(st)
	case Leave:
		p := m.pull(st.N)
		if p == nil {
			return
		}
		// Taking it out dismisses it. A call that died half way may have done so, and
		// one that was refused has not. An earlier doubt may be about another tag, so
		// the tag is always that of the newest call.
		if _, ok := s.change(st, "take a pull request out", func(ctx context.Context, ops *control.Service, who core.Identity) (core.ChangeResult, error) {
			return ops.LeavePullRequest(ctx, who, st.Name, p.PRKey, false)
		}); ok && p.tag == "" {
			p.dismissed, p.dismissedTag = yes, ""
		} else if p.dismissed != yes {
			p.dismissed, p.dismissedTag = unsure, p.tag
		}
	case Move:
		host := core.HostID("")
		if st.N > 0 {
			host = core.HostID(fmt.Sprintf("h%d", st.N))
		}
		if _, ok := s.change(st, "move it", func(ctx context.Context, ops *control.Service, who core.Identity) (core.ChangeResult, error) {
			return ops.Move(ctx, who, st.Name, core.MoveRequest{Host: host})
		}); ok && who.Kind == core.IdentityAgent {
			s.violate("Rights", "an agent could move %s", st.Name)
		}
	case Drain:
		if l := s.links[core.HostID(st.Name)]; l != nil && !l.host.Lost() {
			api(s, func(ctx context.Context, ops *control.Service) (struct{}, error) {
				return struct{}{}, ops.DrainHost(ctx, root, l.id, !st.Flag)
			})
			s.drained[l.id] = !st.Flag
			if !st.Flag {
				s.heals = append(s.heals, func() {
					s.drained[l.id] = false
					s.undrain(l.id)
				})
			}
		}
	case AddHost:
		if len(s.links) < 4 {
			id := core.HostID(fmt.Sprintf("h%d", len(s.links)+1))
			s.addHost(id, int64(st.N)*gib).wake()
		}
	}
}

func savedName(n int) string { return fmt.Sprintf("data-%d", n) }

func (s *Sim) create(st Step) {
	m, who := s.model, actor(st.Who)
	req := core.CreateRequest{Name: st.Name, Join: st.Flag}
	if st.Branch == ownServer {
		req.Dependencies = map[string]core.Mode{"postgres": core.ModeDedicated}
	}
	if p := m.pull(st.N); st.Alt%2 == 1 && p != nil && p.state == core.PROpen {
		req.Repositories = map[core.RepoName]string{p.Repo: p.branch}
		p.stored = true // a pull request attaches to the branch that bento up added
	}
	if s.out != nil {
		s.out.touched[st.Name] = true
	}
	res, err := api(s, func(ctx context.Context, ops *control.Service) (core.ChangeResult, error) {
		return ops.Create(ctx, who, req)
	})
	if err != nil {
		return
	}
	if s.out != nil {
		s.out.touched[res.Name] = true
	}
	if core.ValidateEnvName(res.Name) != nil || res.Name == core.MainEnvName {
		s.violate("One environment per name", "the API made an environment named %q", res.Name)
	}
	if e, err := s.w.Store.Environment(outside(), res.ID); err == nil && res.Changed {
		s.right(st, e, "add to it")
	}
	m.byAPI[res.Name] = time.Now()
	for _, p := range m.pulls {
		// bento up ends a dismissal, but the model does not know for which pull requests.
		if p.dismissed == yes {
			p.dismissed = unsure
		}
	}
	// Repeating the call returns the same environment and changes nothing.
	again, err := api(s, func(ctx context.Context, ops *control.Service) (core.ChangeResult, error) {
		return ops.Create(ctx, who, req)
	})
	if err == nil && (again.ID != res.ID || again.Changed) {
		s.violate("Idempotent create", "repeating the call for %s made a change", res.Name)
	}
}

// choose creates an environment from pull requests, or adds them to one.
func (s *Sim) choose(st Step) {
	m, who := s.model, actor(st.Who)
	first := m.pull(st.N)
	if first == nil {
		return
	}
	req := core.CreateRequest{Name: st.Name, Join: st.Flag, PullRequests: []core.PRKey{first.PRKey}}
	if st.Alt%2 == 0 {
		req.Name = ""
	}
	taken := []*pull{first}
	if second := m.pull(st.N + st.Alt); second != first {
		taken, req.PullRequests = append(taken, second), append(req.PullRequests, second.PRKey)
	}
	for _, p := range taken {
		p.chosen() // also when the call dies half way
	}
	if s.out != nil {
		s.out.touched[st.Name] = true
	}
	res, err := api(s, func(ctx context.Context, ops *control.Service) (core.ChangeResult, error) {
		return ops.Create(ctx, who, req)
	})
	if err != nil {
		return
	}
	if s.out != nil {
		s.out.touched[res.Name] = true
	}
	if core.ValidateEnvName(res.Name) != nil || res.Name == core.MainEnvName {
		s.violate("One environment per name", "the API made an environment named %q", res.Name)
	}
	if e, err := s.w.Store.Environment(outside(), res.ID); err == nil && res.Changed {
		s.right(st, e, "add to it")
	}
	m.byAPI[res.Name] = time.Now()
	again, err := api(s, func(ctx context.Context, ops *control.Service) (core.ChangeResult, error) {
		return ops.Create(ctx, who, req)
	})
	if err == nil && (again.ID != res.ID || again.Changed) {
		s.violate("Idempotent create", "repeating the call for %s made a change", res.Name)
	}
}

func (s *Sim) destroy(st Step) {
	before, known := s.envNamed(st.Name)
	_, ok := s.change(st, "destroy it", func(ctx context.Context, ops *control.Service, who core.Identity) (core.ChangeResult, error) {
		return ops.Destroy(ctx, who, st.Name, core.ConfirmRequest{Confirm: !st.Flag})
	})
	if !known {
		return
	}
	after, err := s.w.Store.Environment(outside(), before.ID)
	if err != nil || after.Goal != core.GoalDestroyed {
		return
	}
	if ok && st.Flag {
		s.violate("Guardrails", "%s was destroyed without a confirmation", st.Name)
	}
	// Whether or not the call survived, it is destroyed, so its open pull requests are dismissed.
	s.model.destroyed[st.Name] = time.Now()
	delete(s.model.byAPI, st.Name)
	delete(s.model.living, before.ID)
	s.dismiss(before, after)
}

// dismiss notes what the end of an environment does to the pull requests,
// whether somebody destroyed it or its lifetime ended. before is the
// environment as the model last saw it alive.
func (s *Sim) dismiss(before, after core.Environment) {
	for _, p := range s.model.pulls {
		in, was := after.Layers.Members[p.PRKey.String()]
		_, seen := before.Layers.Members[p.PRKey.String()]
		wish, name := p.wants()
		switch {
		case was && in.State == core.PROpen && p.state == core.PROpen:
			// The tag that counts is the one the environment was built from.
			p.dismissed, p.dismissedTag = unsure, ""
			if tag, ok := intake.ParseTag(in.Title); ok {
				p.dismissedTag = tag.String()
			}
			if p.tag == p.dismissedTag {
				p.dismissed = yes
			}
		case seen != was:
			p.dismissed = unsure
		case p.state == core.PROpen && p.dismissed == no && (wish == wishNamed && name == after.Name || wish == wishSome && len(s.holders(p)) == 0):
			// It asked for this environment and never got in, for example over a
			// conflict. It is dismissed too if the intake had seen it ask.
			p.dismissed, p.dismissedTag = unsure, p.tag
		}
	}
}

// ---- faults ----------------------------------------------------------------------

// during starts a fault that ends after d, or at the next settle step.
func (s *Sim) during(d time.Duration, begin, end func()) {
	begin()
	var once sync.Once
	heal := func() { once.Do(end) }
	s.heals = append(s.heals, heal)
	s.later(d, func() {
		select {
		case s.turn <- struct{}{}:
			defer func() { <-s.turn }()
			heal()
		case <-s.ctx.Done():
		}
	})
}

// span is during for a fault that is on or off. Where two of one kind
// overlap, it stays on until the longer one ends.
func (s *Sim) span(key string, d time.Duration, set func(on bool)) {
	s.during(d, func() {
		if s.on[key]++; s.on[key] == 1 {
			set(true)
		}
	}, func() {
		if s.on[key]--; s.on[key] == 0 {
			set(false)
		}
	})
}

func (s *Sim) fault(st Step) {
	w := s.w
	l := s.links[core.HostID(st.Name)]
	switch st.Kind {
	case Crash:
		s.mu.Lock()
		s.down = st.D
		s.mu.Unlock()
		w.CrashAt(st.N)
		s.heals = append(s.heals, func() { w.CrashAt(0) })
	case Restart:
		s.during(st.D, s.halt, s.resume)
	case Restore:
		path := filepath.Join(s.t.TempDir(), "snapshot.db")
		if err := w.Store.Backup(outside(), path); err != nil {
			s.t.Fatalf("snapshot: %v", err)
		}
		s.during(st.D, func() {}, func() { s.restore(path) })
	case Wipe:
		s.restore("")
	case CutRunner:
		if l != nil {
			s.span("cut "+string(l.id), st.D, l.setCut)
		}
	case LoseReply, Duplicate:
		if l != nil {
			l.mu.Lock()
			if st.Kind == LoseReply {
				l.loseReply += st.N
			} else {
				l.twice += st.N
			}
			l.mu.Unlock()
			s.heals = append(s.heals, func() {
				l.mu.Lock()
				l.loseReply, l.twice = 0, 0
				l.mu.Unlock()
			})
		}
	case Delay:
		if l != nil {
			set := func(d time.Duration) func() {
				return func() {
					l.mu.Lock()
					l.delay = d
					l.mu.Unlock()
				}
			}
			s.during(time.Duration(st.N)*time.Second, set(st.D), set(0))
		}
	case StaleState:
		if l != nil && !l.host.Lost() {
			old := l.host.Report()
			s.during(st.D, func() {}, func() {
				l.mu.Lock()
				l.old = &old
				l.mu.Unlock()
				l.sever()
			})
		}
	case GitDown, RejectToken:
		// Two faults of one kind can overlap, and the shorter one must not end both.
		set, on := s.git.SetDown, &s.gitDown
		if st.Kind == RejectToken {
			set, on = s.git.RejectToken, &s.tokenBad
		}
		s.during(st.D, func() {
			set(true)
			*on++
			if s.gitGone++; s.gitGone == 1 {
				// A poll that had read its lists already may still act on them.
				synctest.Wait()
				s.out = &outage{envs: map[core.EnvID]core.Environment{}, touched: map[string]bool{}}
				for _, e := range s.alive() {
					s.out.envs[e.ID] = e
				}
			}
		}, func() {
			if s.gitGone == 1 {
				s.missingData()
				s.out = nil
			}
			s.gitGone--
			if *on--; *on == 0 {
				set(false)
			}
		})
	case GitStale:
		s.span("stale lists", st.D, s.gitUp.setStale)
	case RegistryDown:
		s.span("registry", st.D, w.Registry.SetDown)
	case Heat:
		if l != nil {
			s.during(st.D, func() { l.heat(1) }, func() { l.heat(-1) })
		}
	case ServerDown:
		server := w.Servers.Server(st.Name)
		s.span("server "+st.Name, st.D, server.SetDown)
	case ServerFail:
		server := w.Servers.Server(st.Name)
		server.FailNext([]fake.Op{fake.OpCreate, fake.OpReset, fake.OpRemove, fake.OpRotate, fake.OpCopy}[st.Alt%5], st.N)
		s.heals = append(s.heals, server.ClearFaults)
	case SlowStart:
		if l != nil {
			s.during(time.Duration(st.N)*time.Second, func() { l.host.StartTakes(st.D) }, func() { l.host.StartTakes(0) })
		}
	case CrashLoop, Kill:
		e, ok := s.envNamed(st.Name)
		host := s.links[e.Host]
		if !ok || host == nil {
			return
		}
		service := services[st.Alt%len(services)]
		if st.Kind == Kill {
			host.host.Kill(e.ID, service)
			return
		}
		s.during(st.D, func() { host.host.Crash(e.ID, service, true) }, func() { host.host.Crash(e.ID, service, false) })
	case FailJob:
		job := jobs[st.Alt%len(jobs)]
		w.FailJobs(job, st.N)
		s.heals = append(s.heals, func() { w.FailJobs(job, 0) })
	case SlowJob:
		job := jobs[st.Alt%len(jobs)]
		s.during(time.Duration(st.N)*time.Second, func() { w.JobTakes(job, st.D) }, func() { w.JobTakes(job, 10*time.Second) })
	case LoseHost:
		left := 0
		for _, other := range s.links {
			if !other.host.Lost() {
				left++
			}
		}
		// The last host stays: an installation without any host settles nowhere.
		if l != nil && !l.host.Lost() && left > 1 {
			l.host.Lose()
			l.sever()
			s.seen.hostGone(l.id)
		}
	case BlobsDown:
		s.span("bucket", st.D, s.blobs.setDown)
	}
}

// outage is what the environments looked like when the Git host stopped answering.
type outage struct {
	envs    map[core.EnvID]core.Environment
	touched map[string]bool // names that people worked on through the API since
}

// restore replaces the store by a snapshot, or by nothing, as after a disk loss.
func (s *Sim) restore(snapshot string) {
	s.halt()
	s.w.Reopen(func(path string) error {
		for _, suffix := range []string{"", "-wal", "-shm"} {
			if err := os.Remove(path + suffix); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
		if snapshot == "" {
			return nil
		}
		data, err := os.ReadFile(snapshot)
		if err != nil {
			return err
		}
		return os.WriteFile(path, data, 0o600)
	})
	if snapshot != "" {
		if err := hygiene.MarkRestored(outside(), s.w.Store, s.blobs.BlobStore); err != nil {
			s.t.Fatal(err)
		}
	}
	s.model.forget(snapshot == "", time.Now())
	s.out = nil // what the store says about before the outage is gone
	if s.gitGone > 0 {
		s.out = &outage{envs: map[core.EnvID]core.Environment{}, touched: map[string]bool{}}
		for _, e := range s.alive() {
			s.out.envs[e.ID] = e
		}
	}
	s.relapsed = snapshot != ""
	s.resume()
}

// undrain ends a drain as an admin does. A control process that has just
// started has not read its hosts yet and says so, and the admin tries again.
func (s *Sim) undrain(id core.HostID) {
	for range 5 {
		_, err := call(s, func(ctx context.Context, ops *control.Service) (struct{}, error) {
			return struct{}{}, ops.DrainHost(ctx, root, id, false)
		})
		if !core.IsReason(err, core.ReasonRunnerUnavailable) {
			return
		}
		time.Sleep(time.Second)
	}
}

// healAll ends every fault.
func (s *Sim) healAll() {
	heals := s.heals
	s.heals = nil
	for _, heal := range heals {
		heal()
	}
	if s.relapsed {
		// The snapshot may be from before an admin ended a drain, who ends it again.
		for _, id := range slices.Sorted(maps.Keys(s.links)) {
			if !s.drained[id] && !s.links[id].host.Lost() {
				s.undrain(id)
			}
		}
		s.relapsed = false
	}
	for _, name := range s.w.Servers.Servers() {
		s.w.Servers.Server(name).ClearFaults()
	}
	for _, l := range s.links {
		l.host.Recover()
	}
}
