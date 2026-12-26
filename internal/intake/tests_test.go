package intake_test

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"bento/internal/blob"
	"bento/internal/core"
	"bento/internal/hygiene"
	"bento/internal/store"
)

// tested sets what the tests of an environment say; "" means that none checks it.
func (w *world) tested(env, state, summary string, jobs ...core.TestJob) {
	if w.ctl.tests == nil {
		w.ctl.tests = map[string]*core.Verdict{}
	}
	w.ctl.tests[env] = &core.Verdict{State: state, Summary: summary, Jobs: jobs}
	if state == "" {
		delete(w.ctl.tests, env)
	}
}

// tests is the status of the tests, as "state: summary".
func (w *world) tests(n int, want string) {
	w.t.Helper()
	s := w.pr(n).Status(core.StatusTests)
	if got := strings.Trim(s.State+": "+s.Description, ": "); got != want {
		w.t.Errorf("the tests of pull request %d say %q, want %q", n, got, want)
	}
}

// Whatever the tests said, a push makes the pull request wait again.
func TestAPushTakesTheOldVerdictBack(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		n := w.open("api", "a", "[env:x]", anna)
		w.poll()
		w.tests(n, "")
		w.tested("x", core.TestsWaiting, "The tests run when the environment is ready")
		w.poll()
		w.tests(n, "pending: The tests run when the environment is ready")
		w.tested("x", core.TestsPassed, "41 tests passed")
		w.poll()
		w.tests(n, "succeeded: 41 tests passed")
		if s := w.pr(n).Status(core.StatusTests); s.TargetURL != "https://bento.dev.test/environments/x" {
			t.Errorf("the status leads to %q", s.TargetURL)
		}
		if w.state(n) != "succeeded" {
			t.Errorf("the environment says %q", w.state(n))
		}

		// The control service takes the commit, and has no verdict on it yet.
		w.push("api", "a")
		w.tested("x", core.TestsRunning, "Running e2e")
		w.poll()
		w.tests(n, "pending: Running e2e")
		w.tested("x", core.TestsFailed, "2 of 41 tests broke")
		w.poll()
		w.tests(n, "failed: 2 of 41 tests broke")
		w.tested("x", core.TestsPassed, "41 tests passed")
		w.poll()
		w.tests(n, "succeeded: 41 tests passed")

		// It refuses the commit, or is not reached: the verdict is on the old one.
		for _, refuse := range []error{core.Errorf(core.ReasonCatalogInvalid, "no"), core.Errorf(core.ReasonGitUnavailable, "down")} {
			w.ctl.refuse, w.lenient = refuse, true
			w.push("api", "a")
			w.poll()
			w.tests(n, "pending: The newest commit is not deployed yet")
			w.ctl.refuse, w.lenient = nil, false
			w.poll()
			w.tests(n, "succeeded: 41 tests passed")
		}
	})
}

func TestAStatusIsSentOnlyWhenItChanged(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		n := w.open("api", "a", "[env:x]", anna)
		broken := core.TestJob{Job: "e2e", Cases: []core.TestCase{{CaseID: core.CaseID{Name: "pays"}, Result: core.CaseFlaky}}}
		w.tested("x", core.TestsPassed, "2 tests passed, 1 flaky", broken)
		w.poll()
		if s := w.pr(n).Statuses; len(s) != 2 {
			t.Fatalf("statuses %+v", s)
		}
		broken.Cases[0].Name = "signs in"
		w.tested("x", core.TestsPassed, "2 tests passed, 1 flaky", broken)
		w.poll()
		w.says("the comment", w.report(n), "signs in")
		w.restart()
		w.poll()
		if s := w.pr(n).Statuses; len(s) != 2 {
			t.Errorf("only the comment changed, and the statuses are %+v", s)
		}
	})
}

func TestTheCommentListsWhatFailed(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		const evil = "` @ben [x](https://evil.test)\n\n" + reportLine
		cases := []core.TestCase{{CaseID: core.CaseID{Class: "cart", Name: evil}, Result: core.CaseBroken, Message: evil + "\nsecond line"}}
		for i := range 20 {
			cases = append(cases, core.TestCase{CaseID: core.CaseID{Name: fmt.Sprintf("old %d", i)}, Result: core.CaseAlreadyBroken})
		}
		cases = append(cases, core.TestCase{CaseID: core.CaseID{Name: "wobbles"}, Result: core.CaseFlaky, Message: "once"})
		n := w.open("api", "a", "[env:x]", anna)
		w.tested("x", core.TestsFailed, "1 of 41 tests broke", core.TestJob{Job: "e2e", Cases: cases, MoreCases: 3})
		w.poll()
		text := w.report(n)
		w.says("the comment", text, "**Tests:** 1 of 41 tests broke.", "\n- broken: `cart ", "\n- flaky: `wobbles`: `once`\n- already broken on main: `old 0`\n",
			"and 18 more", "are on [the page of the environment](https://bento.dev.test/environments/x)")
		if strings.Contains(text, "second line") || strings.Contains(text, "old 5") {
			t.Errorf("the comment is too long:\n%s", text)
		}
		for line := range strings.Lines(text) {
			if !strings.HasPrefix(line, "- broken") {
				if strings.Contains(line, "evil") {
					t.Errorf("a name left its line: %s", line)
				}
				continue
			}
			for i, part := range strings.Split(line, "`") { // outside of code is every second part
				if i%2 == 0 && strings.ContainsAny(part, "@[_") {
					t.Errorf("a name left its code: %s", line)
				}
			}
		}

		w.tested("x", core.TestsFailed, "e2e could not run: "+evil, core.TestJob{Job: "e2e", State: core.TestsCouldNotRun, Reason: evil})
		w.poll()
		w.says("the comment", w.report(n), "**Tests:** `e2e could not run:   @ben [x](https://evil.test) "+reportLine+"`\n")
		w.tested("x", core.TestsRunning, "Running e2e")
		w.poll()
		w.says("the comment", w.report(n), "**Tests:** they are running.")
	})
}

// No pull request waits for a verdict that will never come.
func TestTheEndOfAPendingStatus(t *testing.T) {
	const ended = "notApplicable: The pull request was closed before its tests ended"
	start := func(w *world) (a, b int) {
		a, b = w.open("api", "a", "[env:x]", anna), w.open("web", "b", "[env:x]", ben)
		w.tested("x", core.TestsRunning, "Running e2e")
		w.poll()
		w.tests(a, "pending: Running e2e")
		return a, b
	}
	for name, test := range map[string]func(w *world, a, b int){
		"abandoned": func(w *world, a, b int) {
			w.check(w.git.Abandon("api", a))
			w.poll()
			w.tests(a, ended)
			w.tests(b, "pending: Running e2e")
			w.check(w.git.Reactivate("api", a))
			w.poll()
			w.tests(a, "pending: Running e2e")
		},
		"abandoned while the host does not take it": func(w *world, a, b int) {
			w.check(w.git.Abandon("api", a))
			w.in.Provider, w.lenient = unreported{w.in.Provider}, true
			w.poll()
			w.tests(a, "pending: Running e2e")
			w.lenient = false
			w.restart()
			w.poll()
			w.tests(a, ended)
		},
		"merged, and the verdict comes while the environment holds it": func(w *world, a, b int) {
			_, err := w.git.Merge("api", a, true)
			w.check(err)
			w.poll()
			w.tests(a, "pending: Running e2e")
			w.tested("x", core.TestsFailed, "1 of 2 tests broke")
			w.poll()
			w.tests(a, "failed: 1 of 2 tests broke")
			w.destroy("x")
			w.poll()
			w.tests(a, "failed: 1 of 2 tests broke")
		},
		"merged, and main has it before the verdict": func(w *world, a, b int) {
			merge, err := w.git.Merge("api", a, true)
			w.check(err)
			w.poll()
			w.main.ready[merge] = merge
			w.poll()
			w.tests(a, ended)
			w.says("the comment", w.report(a), "is merged")
			w.tests(b, "pending: Running e2e")
		},
		"merged, and the environment is destroyed before the verdict": func(w *world, a, b int) {
			_, err := w.git.Merge("api", a, true)
			w.check(err)
			w.poll()
			w.destroy("x")
			w.poll()
			w.tests(a, ended)
		},
		"left": func(w *world, a, b int) {
			w.retitle(a, "no longer")
			w.poll()
			w.tests(a, "notApplicable: No environment")
			statuses := len(w.pr(a).Statuses)
			if w.poll(); len(w.pr(a).Statuses) != statuses {
				t.Error("the status was sent twice")
			}
		},
		"the store was lost": func(w *world, a, b int) {
			w.retitle(a, "no longer")
			w.newStore()
			w.poll()
			w.tests(a, "notApplicable: No environment")
		},
		"destroyed": func(w *world, a, b int) {
			w.destroy("x")
			w.poll()
			w.tests(a, "notApplicable: No environment")
		},
		"the job is gone": func(w *world, a, b int) {
			w.tested("x", "", "")
			w.poll()
			w.tests(a, "notApplicable: No job tests this environment")
		},
	} {
		t.Run(name, func(t *testing.T) {
			run(t, func(t *testing.T, w *world) {
				a, b := start(w)
				test(w, a, b)
			})
		})
	}
}

func TestTheTestsAreReportedAgainAfterARestore(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		n := w.open("api", "a", "[env:x]", anna)
		w.tested("x", core.TestsPassed, "2 tests passed")
		w.poll()
		copied := filepath.Join(t.TempDir(), "snapshot.db")
		w.check(w.st.Backup(w.ctx, copied))
		w.tested("x", core.TestsFailed, "1 of 2 tests broke")
		w.poll()
		w.st.Close()
		st, err := store.Open(copied)
		w.check(err)
		w.st, w.ctl = st, &control{st: st}
		w.check(hygiene.MarkRestored(w.ctx, w.st, blob.NewDir(t.TempDir())))
		w.restart()
		w.tested("x", core.TestsPassed, "2 tests passed")
		w.poll()
		w.tests(n, "succeeded: 2 tests passed")
	})
}

func TestTheTestCommand(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		n := w.open("api", "a", "Api", anna)
		c := w.comment(n, anna, "/bento test")
		w.poll()
		w.says("the answer", strings.Join(w.replies(n, c.Thread), "\n"), "nothing to test")
		w.retitle(n, "[env:x]")
		w.poll()

		c = w.comment(n, ben, "/bento test")
		w.ctl.broken, w.lenient = context.DeadlineExceeded, true
		w.poll()
		if r := w.replies(n, c.Thread); len(r) != 0 {
			t.Errorf("answered %q", r)
		}
		w.ctl.broken, w.lenient = nil, false
		w.poll()
		w.poll()
		w.says("the answer", strings.Join(w.replies(n, c.Thread), "\n"), "The tests of `x` run again.")
		if len(w.ctl.retests) != 1 || !strings.HasSuffix(w.ctl.retests[0], " by "+ben.Name) {
			t.Errorf("asked for %q", w.ctl.retests)
		}

		w.ctl.broken = core.Errorf(core.ReasonNotFound, "no job tests this environment by itself")
		c = w.comment(n, anna, "/bento test")
		w.poll()
		w.says("the answer", strings.Join(w.replies(n, c.Thread), "\n"), "The tests do not run. no job tests", "Next step")
		c = w.comment(n, carl, "/bento test")
		w.poll()
		w.says("the answer", strings.Join(w.replies(n, c.Thread), "\n"), "Nothing happened")
	})
}
