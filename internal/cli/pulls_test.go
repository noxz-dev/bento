package cli

import (
	"strings"
	"testing"

	"bento/internal/core"
)

func TestPullRequestsAreListed(t *testing.T) {
	f := setup(t)
	f.ops.Set("PullRequests", core.PullRequestsView{Unread: []core.RepoName{"jobs"}, PullRequests: []core.PullRequestView{
		{PRKey: core.PRKey{Repo: "api", Number: 412}, Title: "Checkout", Mine: true, Environment: &core.PullRequestPlace{Name: "shop", State: core.StateReady}},
		{PRKey: core.PRKey{Repo: "web", Number: 88}, Title: "Card form", Draft: true},
	}})
	contains(t, f.run(0, "pr", "ls"), "api#412", "shop (ready)", "Draft: Card form")
	contains(t, f.err.String(), "could not read jobs")
	if out := f.run(0, "pr", "ls", "--free"); strings.Contains(out, "api#412") || !strings.Contains(out, "web#88") {
		t.Errorf("%q", out)
	}
	if out := f.run(0, "pr", "ls", "--mine"); strings.Contains(out, "web#88") {
		t.Errorf("%q", out)
	}
}

func TestPullRequestsBecomeAnEnvironment(t *testing.T) {
	f := setup(t)
	f.ops.Set("Create", core.ChangeResult{Name: "shop", Plan: core.Plan{Actions: []core.PlanAction{{Step: core.StepStart, Description: "start api"}}}})
	f.ops.Set("Wait", core.WaitResult{Done: true, Status: core.Status{Summary: core.Summary{Name: "shop", State: core.StateReady}}})
	contains(t, f.run(0, "pr", "up", "api#412", "web#88", "--name", "shop"), "start api", "shop is ready")
	calls := f.ops.Calls("Create")
	if len(calls) != 2 || !calls[0].Args[0].(core.CreateRequest).DryRun {
		t.Fatalf("%d creates", len(calls))
	}
	req := calls[1].Args[0].(core.CreateRequest)
	if req.DryRun || !req.Join || len(req.PullRequests) != 2 || req.PullRequests[1] != (core.PRKey{Repo: "web", Number: 88}) {
		t.Errorf("%+v", req)
	}
	f.run(1, "pr", "up", "api-412")
	contains(t, f.err.String(), "such as api#412")
}
