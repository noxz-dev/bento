package mcp

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"bento/internal/core"
)

const (
	maxWait     = time.Minute
	jobPoll     = 2 * time.Second
	defaultTail = 100
	maxTail     = 1000
	maxOutput   = 48 << 10 // bytes of program output in one answer
)

func hints(title string, readOnly, destructive, idempotent bool) *sdk.ToolAnnotations {
	closed := false
	return &sdk.ToolAnnotations{Title: title, ReadOnlyHint: readOnly, DestructiveHint: &destructive, IdempotentHint: idempotent, OpenWorldHint: &closed}
}

func (s *server) addTools(srv *sdk.Server) {
	add(srv, &sdk.Tool{Name: "list_components", Annotations: hints("List components", true, false, true),
		Description: "Lists the platform's components with their repositories, and the dependencies with the modes an environment can use. Call it to find valid component and repository names."}, s.listComponents, s)
	add(srv, &sdk.Tool{Name: "list_environments", Annotations: hints("List environments", true, false, true),
		Description: "Lists all environments with state, creator, branches and URLs."}, s.listEnvironments, s)
	add(srv, &sdk.Tool{Name: "list_pull_requests", Annotations: hints("List pull requests", true, false, true),
		Description: "Lists the open pull requests of the platform's repositories with their branch, author and the environment each one is in. Use it to choose what start_environment should run."}, s.listPullRequests, s)
	add(srv, &sdk.Tool{Name: "start_environment", Annotations: hints("Start an environment", false, false, true),
		Description: "Creates an environment from branches or open pull requests, changes an existing one, or starts a stopped one, then waits up to a minute for the result. Push first: Bento reads branches from the Git host. With plan_only it returns the plan and changes nothing. Changing the mode of a dependency replaces its data and needs confirm."}, s.startEnvironment, s)
	add(srv, &sdk.Tool{Name: "get_environment", Annotations: hints("Get an environment", true, false, true),
		Description: "Returns state, failing step, reason, next actions, component states, URLs and the test login. With commits it waits, up to a minute, until those commits are deployed or have failed; without them wait_seconds waits for the current change."}, s.getEnvironment, s)
	add(srv, &sdk.Tool{Name: "read_logs", Annotations: hints("Read logs", true, false, true),
		Description: "Returns a limited piece of one component's log, from the current container or an earlier one."}, s.readLogs, s)
	add(srv, &sdk.Tool{Name: "run_job", Annotations: hints("Run a job", false, false, false),
		Description: "Runs a job from the catalog, such as the end-to-end tests, and waits up to a minute for its result. If it is still running, call again with the run_id that was returned."}, s.runJob, s)
	add(srv, &sdk.Tool{Name: "redeploy", Annotations: hints("Redeploy", false, false, false),
		Description: "Recreates one component, or all of them, and waits up to a minute. With refresh_baseline the components without a branch move to the newest verified main."}, s.redeploy, s)
	add(srv, &sdk.Tool{Name: "extend_environment", Annotations: hints("Extend an environment", false, false, false),
		Description: "Moves the expiry of an environment, up to the limit for agents."}, s.extend, s)
	add(srv, &sdk.Tool{Name: "reset_data", Annotations: hints("Reset data", false, true, false),
		Description: "Drops and rebuilds the environment's databases and broker vhost, then runs migrations, bootstrap and seed. All data in the environment is lost. An environment that started with saved data gets that again; saved_data loads another one, and empty none. Without confirm it returns the plan and changes nothing."}, s.resetData, s)
	add(srv, &sdk.Tool{Name: "list_saved_data", Annotations: hints("List saved data", true, false, true),
		Description: "Lists the saved copies of environments' databases. start_environment and reset_data take their names."}, s.listSavedData, s)
	add(srv, &sdk.Tool{Name: "save_data", Annotations: hints("Save data", false, false, false),
		Description: "Saves the data of a ready environment under a name, so that other environments can start with it: the PostgreSQL databases, and every server that runs in dedicated mode. The services of the environment stop until the copy is made. Data of other shared servers is not saved."}, s.saveData, s)
	add(srv, &sdk.Tool{Name: "destroy_environment", Annotations: hints("Destroy an environment", false, true, true),
		Description: "Removes the environment with its containers, databases and URLs. Without confirm it returns the plan and changes nothing."}, s.destroy, s)
}

// ---- catalog and list -------------------------------------------------------

type noInput struct{}

type componentView struct {
	Kind         core.Kind     `json:"kind"`
	Repository   core.RepoName `json:"repository,omitempty"`
	Stage        core.Stage    `json:"stage,omitempty"`
	Overridable  bool          `json:"overridable"`
	Exposed      string        `json:"exposed_as,omitempty"`
	Dependencies []string      `json:"dependencies,omitempty"`
	Services     []string      `json:"services,omitempty"`
	Shared       []string      `json:"shared,omitempty"`
}

func (s *server) listComponents(ctx context.Context, actor core.Identity, _ noInput) (any, error) {
	c, err := s.ops.Catalog(ctx, actor)
	if err != nil {
		return nil, err
	}
	components := map[string]componentView{}
	for name, d := range c.Components {
		v := componentView{Kind: d.Kind, Repository: d.Repository, Stage: d.Stage, Overridable: d.Scope != core.ScopeShared,
			Dependencies: slices.Sorted(maps.Keys(d.Needs.Dependencies)), Services: d.Needs.Services, Shared: d.Needs.Shared}
		if d.Expose != nil {
			v.Exposed = d.Expose.Name
		}
		components[name] = v
	}
	modes := map[string][]core.Mode{}
	for name, d := range c.Dependencies {
		modes[name] = d.Modes
	}
	return map[string]any{"components": components, "dependencies": modes}, nil
}

type environmentView struct {
	Name     string            `json:"name"`
	State    core.State        `json:"state"`
	Creator  string            `json:"created_by"`
	Role     core.Role         `json:"your_role"`
	Branches map[string]string `json:"branches,omitempty"`
	URLs     map[string]string `json:"urls,omitempty"`
	Reason   core.Reason       `json:"reason,omitempty"`
	Expires  *time.Time        `json:"expires_at,omitempty"`
}

func (s *server) listEnvironments(ctx context.Context, actor core.Identity, _ noInput) (any, error) {
	all, err := s.ops.List(ctx, actor)
	if err != nil {
		return nil, err
	}
	out := make([]environmentView, 0, len(all))
	for _, e := range all {
		v := environmentView{Name: e.Name, State: e.State, Creator: e.Creator.String(), Role: e.Role, Branches: e.Branches, URLs: e.URLs, Expires: e.ExpiresAt}
		if e.Problem != nil {
			v.Reason = e.Problem.Reason
		}
		out = append(out, v)
	}
	return map[string]any{"environments": out}, nil
}

type pullRequestView struct {
	Key         string     `json:"pull_request"` // as start_environment takes it
	Title       string     `json:"title"`
	Branch      string     `json:"branch"`
	Author      string     `json:"author"`
	Mine        bool       `json:"yours,omitempty"`
	Draft       bool       `json:"draft,omitempty"`
	URL         string     `json:"url,omitempty"`
	Components  []string   `json:"components"`
	Build       string     `json:"build,omitempty"`
	Environment string     `json:"environment,omitempty"`
	State       core.State `json:"environment_state,omitempty"`
}

func (s *server) listPullRequests(ctx context.Context, actor core.Identity, _ noInput) (any, error) {
	all, err := s.ops.PullRequests(ctx, actor)
	if err != nil {
		return nil, err
	}
	out := make([]pullRequestView, 0, len(all.PullRequests))
	for _, pr := range all.PullRequests {
		v := pullRequestView{Key: pr.PRKey.String(), Title: pr.Title, Branch: pr.Branch, Author: pr.Author.String(), Mine: pr.Mine, Draft: pr.Draft, URL: pr.URL,
			Components: pr.Components, Build: pr.Build}
		if pr.Environment != nil {
			v.Environment, v.State = pr.Environment.Name, pr.Environment.State
		}
		out = append(out, v)
	}
	answer := map[string]any{"pull_requests": out}
	if len(all.Unread) > 0 {
		answer["not_read"] = all.Unread
	}
	return answer, nil
}

// ---- status -----------------------------------------------------------------

type componentState struct {
	State    string `json:"state"`
	Commit   string `json:"commit,omitempty"`
	Ref      string `json:"ref,omitempty"`
	ExitCode *int   `json:"exit_code,omitempty"`
	Restarts int    `json:"restarts,omitempty"`
}

// statusView is core.Status without what only a dashboard needs.
type statusView struct {
	Name          string                    `json:"name"`
	State         core.State                `json:"state"`
	Settled       bool                      `json:"settled"`
	Revision      int                       `json:"revision"`
	Step          core.Step                 `json:"step,omitempty"`
	Reason        core.Reason               `json:"reason,omitempty"`
	Message       string                    `json:"message,omitempty"`
	Output        string                    `json:"output,omitempty"`
	Hint          string                    `json:"hint,omitempty"`
	NextActions   []core.Action             `json:"next_actions,omitempty"`
	QueuePosition int                       `json:"queue_position,omitempty"`
	WaitingFor    []string                  `json:"waiting_for_images,omitempty"`
	Behind        []string                  `json:"behind_main,omitempty"`
	Components    map[string]componentState `json:"components,omitempty"`
	URLs          map[string]string         `json:"urls,omitempty"`
	Login         *core.Login               `json:"login,omitempty"`
	Expires       *time.Time                `json:"expires_at,omitempty"`
}

func viewOf(st core.Status, done bool) statusView {
	v := statusView{Name: st.Name, State: st.State, Settled: done, Revision: st.Revision, Step: st.Step, Reason: st.Reason, Message: message(st.Reason, st.Message), Output: quoted(st.Output),
		Hint: st.Hint, NextActions: st.NextActions, QueuePosition: st.QueuePosition, WaitingFor: st.WaitingFor, Behind: st.Behind,
		URLs: st.URLs, Login: st.Login, Expires: st.ExpiresAt, Components: map[string]componentState{}}
	for name, c := range st.Components {
		v.Components[name] = componentState{State: c.State, Commit: c.Commit.Short(), Ref: c.Ref, ExitCode: c.ExitCode, Restarts: c.Restarts}
	}
	return v
}

// wait returns the status after at most a minute.
func (s *server) wait(ctx context.Context, actor core.Identity, name string, commits map[core.RepoName]core.Commit) (statusView, error) {
	res, err := s.ops.Wait(ctx, actor, name, core.WaitRequest{Commits: commits, Timeout: core.Duration(maxWait)})
	if err != nil {
		return statusView{}, err
	}
	return viewOf(res.Status, res.Done), nil
}

type changeView struct {
	Changed bool        `json:"changed"`
	Status  *statusView `json:"status,omitempty"`
	Plan    *core.Plan  `json:"plan,omitempty"`
	Note    string      `json:"note,omitempty"`
}

func planOnly(res core.ChangeResult, note string) changeView {
	plan := res.Plan
	plan.Problems = slices.Clone(plan.Problems)
	for i, p := range plan.Problems {
		p.Message, p.Component, p.Output = message(p.Reason, p.Message), component(p.Component), quoted(p.Output)
		plan.Problems[i] = p
	}
	return changeView{Plan: &plan, Note: note}
}

func (s *server) changed(ctx context.Context, actor core.Identity, res core.ChangeResult, commits map[core.RepoName]core.Commit) (any, error) {
	status, err := s.wait(ctx, actor, res.Name, commits)
	if err != nil {
		return nil, err
	}
	v := changeView{Changed: res.Changed, Status: &status}
	if !status.Settled {
		v.Note = "Still working. Call get_environment with wait_seconds to follow it."
	}
	return v, nil
}

type startInput struct {
	Name         string                        `json:"name,omitempty" jsonschema:"environment name; derived from the branch when left out"`
	Branches     map[string]string             `json:"branches,omitempty" jsonschema:"repository name to branch; applies to every component of the repository"`
	PullRequests []string                      `json:"pull_requests,omitempty" jsonschema:"open pull requests to run, each as repository#number, at most one of each repository; the environment follows them and ends with the last one"`
	Components   map[string]componentInput     `json:"components,omitempty" jsonschema:"overrides for single components, by component name"`
	Dependencies map[string]string             `json:"dependencies,omitempty" jsonschema:"dependency name to shared or dedicated"`
	Commits      map[core.RepoName]core.Commit `json:"commits,omitempty" jsonschema:"repository name to the commit you pushed; waits for these commits"`
	SavedData    string                        `json:"saved_data,omitempty" jsonschema:"name of saved data that a new environment starts with, see list_saved_data; for an existing one use reset_data"`
	Confirm      bool                          `json:"confirm,omitempty" jsonschema:"accept the loss of data when a dependency mode changes"`
	PlanOnly     bool                          `json:"plan_only,omitempty" jsonschema:"return the plan and change nothing"`
}

type componentInput struct {
	Branch string `json:"branch,omitempty" jsonschema:"branch to follow"`
	Commit string `json:"commit,omitempty" jsonschema:"full commit hash to pin instead"`
}

func (s *server) startEnvironment(ctx context.Context, actor core.Identity, in startInput) (any, error) {
	set := map[string]core.Override{}
	for name, c := range in.Components {
		if (c.Branch == "") == (c.Commit == "") {
			return nil, core.Errorf(core.ReasonInvalidRequest, "component %q needs either a branch or a commit", name)
		}
		set[name] = core.Override{Ref: c.Branch, Commit: core.Commit(c.Commit), Pinned: c.Commit != ""}
	}
	repos := map[core.RepoName]string{}
	for repo, branch := range in.Branches {
		repos[core.RepoName(repo)] = branch
	}
	var pulls []core.PRKey
	for _, text := range in.PullRequests {
		key, err := core.ParsePRKey(text)
		if err != nil {
			return nil, err
		}
		pulls = append(pulls, key)
	}
	modes := map[string]core.Mode{}
	for name, m := range in.Dependencies {
		modes[name] = core.Mode(m)
	}

	var current *core.Status
	if in.Name != "" {
		st, err := s.ops.Describe(ctx, actor, in.Name)
		switch {
		case err == nil && st.State != core.StateDestroying && st.State != core.StateDestroyed:
			current = &st
		case err != nil && !core.IsReason(err, core.ReasonNotFound):
			return nil, err
		}
	}
	if current == nil {
		res, err := s.ops.Create(ctx, actor, core.CreateRequest{Name: in.Name, Overrides: set, Repositories: repos, PullRequests: pulls, Dependencies: modes, Data: in.SavedData, DryRun: in.PlanOnly})
		if err != nil {
			return nil, err
		}
		if in.PlanOnly {
			return planOnly(res, "Nothing was created."), nil
		}
		return s.changed(ctx, actor, res, in.Commits)
	}

	if in.SavedData != "" && in.SavedData != current.Data {
		return nil, core.Errorf(core.ReasonInvalidRequest, "the environment exists already; load saved data into it with reset_data")
	}
	res := core.ChangeResult{Name: in.Name}
	if len(pulls) > 0 {
		// Create with join takes everything at once, but it never asks before a mode changes.
		if len(modes) > 0 {
			return nil, core.Errorf(core.ReasonInvalidRequest, "change dependencies in a call of their own, without pull_requests")
		}
		var err error
		res, err = s.ops.Create(ctx, actor, core.CreateRequest{Name: in.Name, Join: true, Overrides: set, Repositories: repos, PullRequests: pulls, DryRun: in.PlanOnly})
		if err != nil {
			return nil, err
		}
	} else if len(set)+len(repos)+len(modes) > 0 {
		var err error
		res, err = s.ops.Update(ctx, actor, in.Name, core.UpdateRequest{Set: set, Repositories: repos, Dependencies: modes, Confirm: in.Confirm, DryRun: in.PlanOnly})
		if err != nil {
			return nil, err
		}
	}
	stopped := current.State == core.StateStopped
	if in.PlanOnly {
		note := "Nothing was changed."
		if stopped {
			note = "Nothing was changed. The environment is stopped and would be started."
		}
		return planOnly(res, note), nil
	}
	if stopped {
		started, err := s.ops.Start(ctx, actor, in.Name, false)
		if err != nil {
			return nil, err
		}
		res.Name, res.Changed = in.Name, res.Changed || started.Changed
	}
	return s.changed(ctx, actor, res, in.Commits)
}

type getInput struct {
	Name        string                        `json:"name" jsonschema:"environment name"`
	Commits     map[core.RepoName]core.Commit `json:"commits,omitempty" jsonschema:"repository name to the commit you pushed; waits until these are deployed or have failed"`
	WaitSeconds int                           `json:"wait_seconds,omitempty" jsonschema:"how long to wait for the current change to finish, at most 60"`
}

func (s *server) getEnvironment(ctx context.Context, actor core.Identity, in getInput) (any, error) {
	if len(in.Commits) == 0 && in.WaitSeconds <= 0 {
		st, err := s.ops.Describe(ctx, actor, in.Name)
		if err != nil {
			return nil, err
		}
		return viewOf(st, st.State.Settled()), nil
	}
	timeout := maxWait
	if in.WaitSeconds > 0 {
		timeout = min(timeout, time.Duration(in.WaitSeconds)*time.Second)
	}
	res, err := s.ops.Wait(ctx, actor, in.Name, core.WaitRequest{Commits: in.Commits, Timeout: core.Duration(timeout)})
	if err != nil {
		return nil, err
	}
	return viewOf(res.Status, res.Done), nil
}

// ---- logs and jobs ----------------------------------------------------------

type logsInput struct {
	Name      string    `json:"name" jsonschema:"environment name"`
	Component string    `json:"component" jsonschema:"component name"`
	Instance  string    `json:"instance,omitempty" jsonschema:"an earlier container, by the instance ID shown in an answer"`
	Revision  int       `json:"revision,omitempty" jsonschema:"the container of this revision"`
	Since     time.Time `json:"since,omitzero" jsonschema:"only lines at or after this time"`
	Until     time.Time `json:"until,omitzero" jsonschema:"only lines before this time"`
	Tail      int       `json:"tail,omitempty" jsonschema:"number of newest lines, 100 by default and at most 1000"`
}

func (s *server) readLogs(ctx context.Context, actor core.Identity, in logsInput) (any, error) {
	tail := in.Tail
	if tail <= 0 {
		tail = defaultTail
	}
	tail = min(tail, maxTail)
	page, err := s.ops.Logs(ctx, actor, in.Name, core.LogsRequest{Component: in.Component, Instance: in.Instance, Revision: in.Revision, Since: in.Since, Until: in.Until, Tail: tail})
	if err != nil {
		return nil, err
	}
	text, cut := formatLines(page.Lines)
	head := fmt.Sprintf("Log of %s in %s, container %s, revision %d: %d lines.", in.Component, in.Name, cmp.Or(page.Instance.ID, "unknown"), page.Instance.Revision, len(page.Lines))
	if cut || page.Truncated {
		head += " Older lines are left out; use until or tail to reach them."
	}
	return programOutput{head, in.Component, text}, nil
}

// formatLines keeps the newest lines that fit.
func formatLines(lines []core.LogLine) (text string, cut bool) {
	var kept []string
	size := 0
	for i := len(lines) - 1; i >= 0; i-- {
		l := lines[i]
		line := l.At.UTC().Format("2006-01-02T15:04:05.000Z") + " " + l.Text
		if l.Stream == "stderr" {
			line = l.At.UTC().Format("2006-01-02T15:04:05.000Z") + " [stderr] " + l.Text
		}
		if len(line) > 4096 {
			line = line[:4096] + "... (cut)"
		}
		if size += len(line) + 1; size > maxOutput {
			cut = true
			break
		}
		kept = append(kept, line)
	}
	slices.Reverse(kept)
	return strings.Join(kept, "\n"), cut
}

type jobInput struct {
	Name      string            `json:"name" jsonschema:"environment name"`
	Component string            `json:"component,omitempty" jsonschema:"the job to start, a component of kind job"`
	Params    map[string]string `json:"params,omitempty" jsonschema:"parameters, passed as BENTO_PARAM_<NAME>"`
	Commit    core.Commit       `json:"commit,omitempty" jsonschema:"use the job's image of this commit"`
	RunID     string            `json:"run_id,omitempty" jsonschema:"follow a run that was started before instead of starting one"`
}

func (s *server) runJob(ctx context.Context, actor core.Identity, in jobInput) (any, error) {
	if (in.Component == "") == (in.RunID == "") {
		return nil, core.Errorf(core.ReasonInvalidRequest, "name either a component to run or a run_id to follow")
	}
	var run core.JobRun
	var err error
	if in.RunID != "" {
		run, err = s.ops.JobRun(ctx, actor, in.Name, in.RunID)
	} else {
		run, err = s.ops.RunJob(ctx, actor, in.Name, core.RunJobRequest{Component: in.Component, Commit: in.Commit, Params: in.Params})
	}
	if err != nil {
		return nil, err
	}
	deadline := time.NewTimer(maxWait)
	defer deadline.Stop()
	poll := time.NewTicker(jobPoll)
	defer poll.Stop()
	for waiting := true; waiting && run.State == "running"; {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline.C:
			waiting = false
		case <-poll.C:
			if run, err = s.ops.JobRun(ctx, actor, in.Name, run.ID); err != nil {
				return nil, err
			}
		}
	}

	head := fmt.Sprintf("Job %s, run_id %s: %s.", run.Component, run.ID, run.State)
	if run.State == "running" {
		return map[string]any{"run_id": run.ID, "state": run.State, "note": "Still running. Call run_job again with this run_id."}, nil
	}
	if run.ExitCode != nil {
		head += fmt.Sprintf(" Exit code %d.", *run.ExitCode)
	}
	if run.FinishedAt != nil {
		head += fmt.Sprintf(" It took %s.", run.FinishedAt.Sub(run.StartedAt).Round(time.Second))
	}
	if run.ReportRef != "" {
		if _, report, err := s.ops.JobReport(ctx, actor, in.Name, run.ID); err == nil {
			text := string(report)
			if len(text) > maxOutput {
				text = text[:maxOutput]
				head += " The report is cut."
			}
			return programOutput{head + " Its report follows.", run.Component, text}, nil
		}
	}
	page, err := s.ops.Logs(ctx, actor, in.Name, core.LogsRequest{Component: run.Component, Instance: run.LogRef, Tail: defaultTail})
	if err != nil {
		return map[string]any{"run_id": run.ID, "state": run.State, "exit_code": run.ExitCode, "note": "The log cannot be read right now."}, nil
	}
	text, _ := formatLines(page.Lines)
	return programOutput{head + " The end of its log follows.", run.Component, text}, nil
}

// ---- changes ----------------------------------------------------------------

type redeployInput struct {
	Name            string `json:"name" jsonschema:"environment name"`
	Component       string `json:"component,omitempty" jsonschema:"component to recreate; all when left out"`
	RefreshBaseline bool   `json:"refresh_baseline,omitempty" jsonschema:"also move components without a branch to the newest verified main"`
}

func (s *server) redeploy(ctx context.Context, actor core.Identity, in redeployInput) (any, error) {
	res, err := s.ops.Redeploy(ctx, actor, in.Name, core.RedeployRequest{Component: in.Component, RefreshBaseline: in.RefreshBaseline})
	if err != nil {
		return nil, err
	}
	res.Name = in.Name
	return s.changed(ctx, actor, res, nil)
}

type extendInput struct {
	Name  string  `json:"name" jsonschema:"environment name"`
	Hours float64 `json:"hours" jsonschema:"how many hours to add"`
}

func (s *server) extend(ctx context.Context, actor core.Identity, in extendInput) (any, error) {
	if in.Hours <= 0 || in.Hours > 24*365 {
		return nil, core.Errorf(core.ReasonInvalidRequest, "hours must be a positive number")
	}
	if _, err := s.ops.Extend(ctx, actor, in.Name, core.Duration(in.Hours*float64(time.Hour)), false); err != nil {
		return nil, err
	}
	st, err := s.ops.Describe(ctx, actor, in.Name)
	if err != nil {
		return nil, err
	}
	return map[string]any{"name": st.Name, "expires_at": st.ExpiresAt}, nil
}

type confirmInput struct {
	Name    string `json:"name" jsonschema:"environment name"`
	Confirm bool   `json:"confirm,omitempty" jsonschema:"must be true for anything to happen"`
}

const askConfirm = "Nothing was changed. This removes data. Call again with confirm set to true to do it."

type resetInput struct {
	Name      string `json:"name" jsonschema:"environment name"`
	SavedData string `json:"saved_data,omitempty" jsonschema:"name of saved data to load, see list_saved_data"`
	Empty     bool   `json:"empty,omitempty" jsonschema:"start with empty databases, also when the environment started with saved data"`
	Confirm   bool   `json:"confirm,omitempty" jsonschema:"must be true for anything to happen"`
}

func (s *server) resetData(ctx context.Context, actor core.Identity, in resetInput) (any, error) {
	res, err := s.ops.ResetData(ctx, actor, in.Name, core.ResetRequest{Data: in.SavedData, Empty: in.Empty, Confirm: in.Confirm, DryRun: !in.Confirm})
	if err != nil {
		return nil, err
	}
	if !in.Confirm {
		return planOnly(res, askConfirm), nil
	}
	res.Name = in.Name
	return s.changed(ctx, actor, res, nil)
}

func (s *server) destroy(ctx context.Context, actor core.Identity, in confirmInput) (any, error) {
	res, err := s.ops.Destroy(ctx, actor, in.Name, core.ConfirmRequest{Confirm: in.Confirm, DryRun: !in.Confirm})
	if err != nil {
		return nil, err
	}
	if !in.Confirm {
		return planOnly(res, askConfirm), nil
	}
	return changeView{Changed: res.Changed, Note: "The environment is being removed."}, nil
}

// ---- saved data ---------------------------------------------------------------

type savedDataView struct {
	Name         string          `json:"name"`
	State        core.SavedState `json:"state"`
	Problem      string          `json:"problem,omitempty"`
	From         string          `json:"saved_from"`
	CreatedBy    string          `json:"created_by"`
	CreatedAt    time.Time       `json:"created_at"`
	Dependencies []string        `json:"dependencies"`
	LeftOut      []string        `json:"starts_empty,omitempty"`
}

func (s *server) listSavedData(ctx context.Context, actor core.Identity, _ noInput) (any, error) {
	all, err := s.ops.SavedData(ctx, actor)
	if err != nil {
		return nil, err
	}
	out := make([]savedDataView, 0, len(all))
	for _, d := range all {
		out = append(out, savedDataView{d.Name, d.State, d.Problem, d.From, d.CreatedBy.String(), d.CreatedAt, d.Dependencies, d.LeftOut})
	}
	return map[string]any{"saved_data": out}, nil
}

type saveInput struct {
	Environment string `json:"environment" jsonschema:"name of the environment whose data is saved"`
	Name        string `json:"name" jsonschema:"name for the saved data, in lowercase letters, digits and hyphens"`
}

func (s *server) saveData(ctx context.Context, actor core.Identity, in saveInput) (any, error) {
	res, err := s.ops.SaveData(ctx, actor, in.Environment, core.SaveDataRequest{Name: in.Name})
	if err != nil {
		return nil, err
	}
	res.Name = in.Environment
	return s.changed(ctx, actor, res, nil)
}
