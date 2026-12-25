package intake

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"bento/internal/core"
)

// answer writes to the pull requests. Everything it says is derived from the
// state after apply, and it writes only what is new.
func (p *pass) answer() {
	statuses := map[core.EnvID]*core.Status{}
	status := func(g *group) *core.Status {
		if g == nil || g.env == nil || g.gone {
			return nil
		}
		if st, ok := statuses[g.env.ID]; ok {
			return st
		}
		var out *core.Status
		if st, err := p.Control.Status(p.ctx, g.env.ID); err != nil {
			p.fail(err)
		} else {
			out = &st
		}
		statuses[g.env.ID] = out
		return out
	}
	for _, pl := range p.pulls {
		p.fail(p.replies(pl, status))
	}
	clear(statuses) // a command may have changed something
	for _, pl := range p.pulls {
		if pl.moved == "" { // its last report is in the record
			// First the tests: the comment tells whether they had a status, should the
			// store be lost, and the other report rewrites it.
			if r, ok := p.testsReport(pl, status(pl.group)); ok {
				p.fail(p.postTests(pl, r))
			}
			if r, ok := p.report(pl, status(pl.group)); ok {
				p.fail(p.post(pl, r))
			}
		}
		if pl.State == core.PROpen {
			p.fail(p.suggest(pl))
		}
	}
	p.fail(p.postFinal())
}

// replies carries out and answers the open commands of a pull request, each once.
// What fails stays open for the next pass, until it is too old.
func (p *pass) replies(pl *pull, status func(*group) *core.Status) error {
	for len(pl.mem.Open) > 0 {
		if err := p.saveDirty(pl); err != nil {
			return err // without a record, the next pass would do it again
		}
		c := &pl.mem.Open[0]
		if p.now.Sub(c.At) <= oneTimeLimit {
			if c.Answer == "" {
				text := c.Refusal
				if text == "" {
					var err error
					if text, err = p.carryOut(pl, *c, status); err != nil {
						return err
					}
				}
				if p.ctx.Err() != nil {
					return p.ctx.Err()
				}
				c.Answer, pl.memDirty = text, true
				if err := p.saveDirty(pl); err != nil {
					return err
				}
			}
			if err := p.Provider.Reply(p.ctx, pl.PRKey, c.Thread, signed(c.Answer)); err != nil {
				return err
			}
		}
		pl.mem.Open, pl.memDirty = pl.mem.Open[1:], true
	}
	return p.saveDirty(pl)
}

func (p *pass) saveDirty(pl *pull) error {
	if !pl.memDirty || !pl.memKnown {
		return nil
	}
	err := core.SaveKV(p.ctx, p.Store, memoryKey(pl.PRKey), pl.mem)
	pl.memDirty = err != nil
	return err
}

// carryOut returns the answer, or an error when the next pass has to try again.
func (p *pass) carryOut(pl *pull, req open, status func(*group) *core.Status) (string, error) {
	g := pl.group
	switch req.Verb {
	case VerbLeave:
		if pl.tagged {
			return "The title of this pull request carries " + code(pl.tag.String()) + ", and the title wins. Remove the tag to leave.", nil
		}
		if g == nil { // otherwise somebody has joined it by click since
			return "This pull request is in no environment now.", nil
		}
	case VerbRedeploy:
		if g == nil || g.env == nil {
			return "This pull request is in no environment, so there is nothing to redeploy. `/bento up` creates one.", nil
		}
		actor, _ := p.identity(req.By)
		var components []string
		err := g.err // the environment lacks the newest commit then
		if err == nil {
			components, err = p.components(g.env.ID, pl)
		}
		if err == nil {
			err = p.Control.Redeploy(p.ctx, g.env.ID, components, actor)
		}
		switch {
		case err != nil && transient(err):
			return "", fmt.Errorf("redeploy %s for %s: %w", g.name, pl.PRKey, err)
		case err != nil:
			return "The redeploy was refused. " + explain(err), nil
		}
		return "Redeploying " + strings.Join(codes(components), ", ") + " in " + code(g.name) + ".", nil
	case VerbTest:
		if g == nil || g.env == nil {
			return "This pull request is in no environment, so there is nothing to test. `/bento up` creates one.", nil
		}
		actor, _ := p.identity(req.By)
		err := g.err // the environment lacks the newest commit then
		if err == nil {
			err = p.Control.Retest(p.ctx, g.env.ID, actor)
		}
		switch {
		case err != nil && transient(err):
			return "", fmt.Errorf("test %s for %s: %w", g.name, pl.PRKey, err)
		case err != nil:
			return "The tests do not run. " + explain(err), nil
		}
		return "The tests of " + code(g.name) + " run again.", nil
	}
	// The others answer with the environment.
	var b strings.Builder
	if pl.tagged && req.Verb.membership() {
		fmt.Fprintf(&b, "The title of this pull request carries %s, and the title wins over a comment.\n\n", code(pl.tag.String()))
	}
	switch st := status(g); {
	case pl.problem != nil:
		b.WriteString(explain(pl.problem))
	case g != nil && g.err != nil && transient(g.err):
		fmt.Fprintf(&b, "%s cannot be changed at the moment. Bento keeps trying.", code(g.name))
	case g != nil && g.err != nil:
		b.WriteString(explain(g.err))
	case st != nil:
		b.WriteString(p.describe(st))
	case g != nil:
		fmt.Fprintf(&b, "%s cannot be read at the moment.", code(g.name))
	default:
		b.WriteString("This pull request is in no environment. `/bento up` creates one for this branch.")
	}
	return b.String(), nil
}

// components are those of the pull request's repository in the newest revision.
func (p *pass) components(id core.EnvID, pl *pull) ([]string, error) {
	e, err := p.Store.Environment(p.ctx, id)
	if err != nil {
		return nil, err
	}
	rev, err := p.Store.Revision(p.ctx, id, e.Revision)
	if err != nil {
		return nil, err
	}
	var out []string
	for name := range rev.Components {
		if d := rev.Descriptors[name]; d.Repository == pl.Repo && !(d.Kind == core.KindJob && d.Stage == core.StageOnDemand) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	if len(out) == 0 {
		return nil, core.Errorf(core.ReasonNotFound, "the environment has no component of %s that can be redeployed; an on-demand job is run instead", pl.Repo)
	}
	return out, nil
}

// report builds the status and the one comment of a pull request. ok is false
// when there is nothing to say, or not enough is known to say it.
func (p *pass) report(pl *pull, st *core.Status) (r core.PRReport, ok bool) {
	g := pl.group
	var b strings.Builder
	switch {
	case g == nil && pl.problem != nil:
		r.State, r.Summary = core.StatusFailed, "No environment: "+message(pl.problem)
		fmt.Fprintf(&b, "**No environment.** %s", explain(pl.problem))
		if pl.tagged {
			fmt.Fprintf(&b, "\n\nThe title asks for %s.", code(pl.tag.String()))
			if pl.tag.Name != "" {
				fmt.Fprintf(&b, " %s would work.", code("[env:"+core.NameFromBranch(pl.tag.Name, false)+"]"))
			}
		}
	case g == nil:
		if pl.State != core.PROpen || !reported(pl) {
			return r, false // a closed one keeps its last report, and where bento never wrote it stays silent
		}
		r.State, r.Summary = core.StatusSucceeded, "No environment"
		b.WriteString("This pull request is in no environment.")
		if pl.rec.Dismissed {
			b.WriteString(" It was taken out, or its environment was destroyed. Comment `/bento up` or change the tag in the title to start again.")
		}
	case g.gone, g.err != nil && transient(g.err) && g.env == nil:
		return r, false
	case g.env == nil:
		r.State, r.Summary = core.StatusFailed, "No environment yet: "+message(g.err)
		fmt.Fprintf(&b, "**No environment yet.** %s", explain(g.err))
	case st == nil:
		return r, false
	default:
		r.State, r.Summary = overall(st), fmt.Sprintf("%s is %s", g.name, st.State)
		r.URL = p.envURL(g.name)
		b.WriteString(p.describe(st))
		results, err := p.results(g.env.ID)
		if err != nil {
			p.fail(err)
			return r, false
		}
		b.WriteString(results)
		b.WriteString(testsText(st.Tests, r.URL))
		if g.err != nil && !transient(g.err) && core.ReasonOf(g.err) != st.Reason {
			r.State, r.Summary = core.StatusFailed, g.name+": "+message(g.err)
			fmt.Fprintf(&b, "\n\n**The last change was not applied.** %s", explain(g.err))
		}
		if pl.State == core.PRCompleted {
			b.WriteString("\n\nThis pull request is merged. The environment keeps its last commit until the registry has an image of `main` that contains the merge.")
		}
	}
	r.Comment = reportText(b.String())
	r.Summary = oneLine(r.Summary)
	return r, true
}

// finalReport is the last word on a merged pull request that its environment
// does not need any more.
func finalReport(pl *pull, env string) *core.PRReport {
	return &core.PRReport{
		State: core.StatusSucceeded, Summary: oneLine("Merged and part of the baseline of " + env),
		Comment: reportText(fmt.Sprintf("This pull request is merged. %s now runs `main` at %s, which contains it.", code(env), code(pl.moved.Short()))),
	}
}

// postFinal writes the final reports. They are in the records, because later
// passes do not read these pull requests any more.
func (p *pass) postFinal() error {
	records, err := p.Store.PRRecords(p.ctx)
	if err != nil {
		return err
	}
	for _, r := range records {
		if !p.read[r.Repo] {
			continue
		}
		p.fail(p.endTests(r))
		if r.Final == nil {
			continue
		}
		if err := p.Provider.Report(p.ctx, r.PRKey, *r.Final); err != nil {
			p.fail(err)
			continue
		}
		err := p.Store.UpdatePRRecord(p.ctx, r.PRKey, func(r *core.PRRecord) { r.Final = nil })
		p.fail(err)
	}
	return nil
}

// reported tells whether bento wrote a report on the pull request. A store
// that was lost or restored may be younger than a report, so the comments
// count as well whenever the pass has read them.
func reported(pl *pull) bool {
	return pl.rec.LastReport != "" || slices.ContainsFunc(pl.comments, func(c core.PRComment) bool { return lastLine(c.Text) == reportSignature })
}

// results is a line about the newest run of every on-demand job that somebody
// started. Those of the tests are in the verdict.
func (p *pass) results(id core.EnvID) (string, error) {
	runs, err := p.Store.JobRuns(p.ctx, id, 0)
	if err != nil {
		return "", err
	}
	newest := map[string]core.JobRun{}
	for _, j := range runs { // newest first
		if _, seen := newest[j.Component]; !seen && j.Stage == core.StageOnDemand && !j.Automatic {
			newest[j.Component] = j
		}
	}
	var b strings.Builder
	for _, name := range slices.Sorted(maps.Keys(newest)) {
		j := newest[name]
		what := "**" + j.State + "**"
		switch {
		case j.FinishedAt == nil:
			what = "is **running**"
		case j.State == core.JobTimeout:
			what = "**timed out**"
		case j.ExitCode != nil && *j.ExitCode != 0:
			what += fmt.Sprintf(" with exit code %d", *j.ExitCode)
		}
		fmt.Fprintf(&b, "\n- Job %s %s at commit %s", code(name), what, code(j.Commit.Short()))
	}
	if b.Len() == 0 {
		return "", nil
	}
	return "\n" + b.String(), nil
}

func overall(st *core.Status) core.StatusState {
	switch st.State {
	case core.StateReady, core.StateStopped:
		return core.StatusSucceeded
	case core.StateFailed, core.StateDegraded:
		return core.StatusFailed
	}
	return core.StatusPending
}

// post writes a report only when it differs from the last one, and its status
// only when that differs.
func (p *pass) post(pl *pull, r core.PRReport) error {
	hash := reportHash(pl, r)
	if hash == pl.rec.LastReport {
		return nil
	}
	status := r
	status.Comment = ""
	statusHash := reportHash(pl, status)
	if statusHash == pl.rec.LastStatus {
		r.State = ""
	}
	if err := p.Provider.Report(p.ctx, pl.PRKey, r); err != nil {
		return err
	}
	pl.change(func(rec *core.PRRecord) { rec.LastReport, rec.LastStatus = hash, statusHash })
	return p.saveRecord(p.ctx, pl)
}

// reportHash contains the commit, because a push may reset the status on the host.
func reportHash(pl *pull, r core.PRReport) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{string(pl.Head), string(r.State), r.Summary, r.URL, r.Comment}, "\x00")))
	return hex.EncodeToString(sum[:8])
}

// suggestSlack covers a pull request that was opened together with the one that
// created the environment, before the intake had seen either.
const suggestSlack = time.Hour

// suggest offers a pull request without any tag or command the environments
// its author has work in. It needs the comments of this pass, because an earlier
// suggestion is recognised there as well.
func (p *pass) suggest(pl *pull) error {
	if !*p.Config.Intake.Suggest || !pl.justRead || !pl.matched ||
		pl.tagged || pl.group != nil || pl.rec.Suggested || pl.rec.Dismissed || pl.mem.LastEnv != "" || len(pl.mem.Commands) > 0 {
		return nil
	}
	if slices.ContainsFunc(pl.comments, func(c core.PRComment) bool { return own(c.Text) && joinRE.MatchString(c.Text) }) {
		pl.change(func(r *core.PRRecord) { r.Suggested = true })
		return p.saveRecord(p.ctx, pl)
	}
	var names []string
	for _, e := range p.envs {
		if e.Goal != core.GoalRunning || !e.Involves(pl.author) || pl.CreatedAt.Before(e.CreatedAt.Add(-suggestSlack)) {
			continue
		}
		if g := p.groups[e.Name]; g.gone || g.has(pl.Repo) {
			continue
		}
		names = append(names, e.Name)
	}
	if len(names) == 0 {
		return nil
	}
	slices.Sort(names)
	if err := p.Provider.Reply(p.ctx, pl.PRKey, "", signed(p.suggestion(pl.PRKey, names))); err != nil {
		return err
	}
	pl.change(func(r *core.PRRecord) { r.Suggested = true })
	return p.saveRecord(p.ctx, pl)
}

func (g *group) has(repo core.RepoName) bool {
	return slices.ContainsFunc(g.pulls, func(pl *pull) bool { return pl.Repo == repo }) ||
		slices.ContainsFunc(g.kept, func(m core.Member) bool { return m.Repo == repo })
}
