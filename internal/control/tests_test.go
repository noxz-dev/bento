package control_test

import (
	"slices"
	"testing"
	"time"

	"bento/internal/core"
	"bento/internal/reconciler/reconcilertest"
	"bento/internal/verifier"
)

func TestTheStatusHasTheVerdict(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("api", "shop", nil)
		p.up(anna, branch("api", "shop"))
		if st := p.describe(anna, "shop"); st.Tests != nil {
			t.Errorf("a verdict without a job for it: %+v", st.Tests)
		}
		_, err := p.ops.Retest(t.Context(), anna, "shop")
		refused(t, err, core.ReasonInvalidRequest) // nothing tests by itself here

		p.Tests = func(reconcilertest.Call) (string, int) {
			return `<testsuite><testcase name="pays"><failure message="went wrong"/></testcase></testsuite>`, 1
		}
		d := p.World.Central().Components["e2e"]
		d.Verify = &core.Verify{When: core.VerifyReady}
		p.SetComponent("e2e", d)
		v := verifier.New(verifier.Deps{Store: p.Store, Blobs: p.Blobs, Reconciler: p.manager, Log: p.Logger()})
		p.ops.UseTests(v)
		_, err = p.ops.Retest(t.Context(), anna, "shop")
		refused(t, err, core.ReasonNotFound) // the revision is older than the field

		p.Push("api", "other", nil)
		id := p.up(anna, core.CreateRequest{Name: "other", Overrides: map[string]core.Override{"api": {Ref: "other"}}})
		if st := p.describe(anna, "other"); st.Tests == nil || st.Tests.State != core.TestsWaiting || st.Tests.Revision != 1 {
			t.Fatalf("before the tests: %+v", st.Tests)
		}
		final := func(attempt int) {
			t.Helper()
			for range 60 {
				if err := v.Pass(t.Context()); err != nil {
					t.Fatal(err)
				}
				if got := p.describe(ben, "other").Tests; got.Final() {
					if got.State != core.TestsFailed || got.Counts.Broken != 1 || got.Jobs[0].Cases[0].Message != "went wrong" || got.Attempt != attempt {
						t.Errorf("the verdict: %+v", got)
					}
					return
				}
				time.Sleep(5 * time.Second)
			}
			t.Fatal("no verdict")
		}
		final(1)
		for _, e := range ok[[]core.Summary](t)(p.ops.List(t.Context(), ben)) {
			if want := map[string]string{"other": core.TestsFailed}[e.Name]; e.TestState != want {
				t.Errorf("the list says %q about the tests of %s, want %q", e.TestState, e.Name, want)
			}
		}

		_, err = p.ops.Retest(t.Context(), agent, "other") // as with a job, only what it created
		refused(t, err, core.ReasonForbidden)
		if got := ok[core.Verdict](t)(p.ops.Retest(t.Context(), ben, "other")); got.State != core.TestsWaiting || got.Attempt != 2 {
			t.Errorf("after the request: %+v", got)
		}
		final(2)
		runs := p.describe(ben, "other").Tests.Jobs[0].Runs
		main := core.MainTests{"e2e": {At: time.Now(), Failed: []core.MainCase{{CaseID: core.CaseID{Name: "pays"}, Seconds: new(2.0)}}}}
		if err := p.Store.SaveVerifiedBaseline(t.Context(), p.Baseline(), main); err != nil {
			t.Fatal(err)
		}
		got := ok[core.JobTests](t)(p.ops.JobTests(t.Context(), ben, "other", runs[1]))
		if got.Run.ID != runs[1] || got.Report != core.ReportRead || !slices.Equal(got.Runs, runs) || len(got.Runs) != 2 || got.Main == nil || len(got.Cases) != 1 {
			t.Fatalf("the report: %+v", got)
		}
		if c := got.Cases[0]; c.Name != "pays" || c.Message != "went wrong" || c.Result != "failed" || c.Main != "failed" || *c.MainSeconds != 2 || c.Other != "failed" {
			t.Errorf("the case: %+v", c)
		}
		_, err = p.ops.JobTests(t.Context(), core.Identity{}, "other", runs[0])
		refused(t, err, core.ReasonUnauthorized)
		_, err = p.ops.JobTests(t.Context(), ben, "shop", runs[0])
		refused(t, err, core.ReasonNotFound)
		p.ready(id)
	})
}
