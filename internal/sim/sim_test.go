package sim

import (
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"bento/internal/core"
	"bento/internal/reconciler/plan"
	"bento/internal/reconciler/reconcilertest"
)

var (
	seedsFlag   = flag.String("sim.seeds", "", "seeds to run, such as 7 or 1-300 or 3,9,20-40; the default is a short list. A long list needs a longer -timeout")
	keepFlag    = flag.String("sim.keep", "", "play only these steps of the seed, by index, as a failure report says")
	workersFlag = flag.Int("sim.workers", max(1, runtime.NumCPU()/2), "seeds that run at once")
	shrinkFlag  = flag.Duration("sim.shrink", 3*time.Minute, "real time to spend on making a failing scenario shorter; 0 leaves it as it is")
	limitFlag   = flag.Duration("sim.limit", Limit, "real time one run may take before the test ends with the stacks of all goroutines")
	procsFlag   = flag.Int("sim.procs", 1, "processors for each seed: 1 repeats exactly, more find races that need real parallelism and may not repeat")
	detailFlag  = flag.Bool("sim.detail", false, "a failure also prints every revision, event and status")
)

func TestMain(m *testing.M) {
	flag.Parse()
	Limit, Procs, Detail = *limitFlag, *procsFlag, *detailFlag
	time.Local = time.UTC
	// The runner end of the protocol logs to the default logger.
	slog.SetDefault(slog.New(slog.DiscardHandler))
	if !*childFlag {
		runtime.GOMAXPROCS(min(runtime.GOMAXPROCS(0), max(*workersFlag, 2)))
	}
	// Many of these tests wait for a process or share the processors anyway,
	// so the usual limit of tests at once only makes the last ones start late.
	chosen := false
	flag.Visit(func(f *flag.Flag) { chosen = chosen || f.Name == "test.parallel" })
	if !chosen {
		flag.Set("test.parallel", "64")
	}
	os.Exit(m.Run())
}

// quick are the seeds of a plain go test: six whose scenarios are short.
var quick = []uint64{1, 3, 4, 5, 6, 14}

func parseSeeds(text string) ([]uint64, error) {
	if text == "" && testing.Short() {
		return quick[:3], nil
	}
	if text == "" {
		return quick, nil
	}
	var out []uint64
	for _, part := range strings.Split(text, ",") {
		low, high, ranged := strings.Cut(strings.TrimSpace(part), "-")
		a, err := strconv.ParseUint(low, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("seed %q: %w", part, err)
		}
		b := a
		if ranged {
			if b, err = strconv.ParseUint(high, 10, 64); err != nil || b < a {
				return nil, fmt.Errorf("seeds %q are not a range", part)
			}
		}
		for s := a; s <= b; s++ {
			out = append(out, s)
		}
	}
	return out, nil
}

func parseKeep(text string) ([]int, error) {
	if text == "" {
		return nil, nil
	}
	var out []int
	for _, part := range strings.Split(text, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, nil
}

// TestSeeds runs the scenario of every seed. A failure prints the seed, the
// shortest part of the scenario that still fails, and the command to repeat it.
//
// Every seed runs in a process of its own with one processor. Inside a bubble
// the clock is simulated, but the order in which goroutines run at one instant
// is not: with one processor it varies far less, so a failure repeats. A run
// that does not end takes only its own process with it. -sim.procs gives each
// seed more processors.
func TestSeeds(t *testing.T) {
	t.Parallel()
	seeds, err := parseSeeds(*seedsFlag)
	if err != nil {
		t.Fatal(err)
	}
	keep, err := parseKeep(*keepFlag)
	if err != nil {
		t.Fatal(err)
	}
	if *childFlag {
		for _, seed := range seeds {
			oneSeed(t, seed, keep)
		}
		return
	}
	if *workersFlag < 1 {
		t.Fatalf("-sim.workers=%d plays no seed", *workersFlag)
	}
	began := time.Now()
	var virtual, failed atomic.Int64
	work := make(chan uint64)
	var workers sync.WaitGroup
	for range min(*workersFlag, len(seeds)) {
		workers.Go(func() {
			for seed := range work {
				t.Run(fmt.Sprintf("seed-%d", seed), func(t *testing.T) {
					out, err := child(seed, *keepFlag, *shrinkFlag, *limitFlag).CombinedOutput()
					var report []string
					for _, line := range strings.Split(string(out), "\n") {
						if rest, ok := strings.CutPrefix(line, virtualMark); ok {
							n, _ := strconv.ParseInt(rest, 10, 64)
							virtual.Add(n)
						} else if !strings.HasPrefix(line, traceMark) && !strings.HasPrefix(line, "=== ") && !strings.HasPrefix(strings.TrimSpace(line), "--- ") && line != "FAIL" && line != "PASS" {
							report = append(report, line)
						}
					}
					if err != nil {
						failed.Add(1)
						t.Errorf("seed %d: %v\n%s", seed, err, strings.Join(report, "\n"))
					}
				})
			}
		})
	}
	for _, seed := range seeds {
		work <- seed
	}
	close(work)
	workers.Wait()
	t.Logf("%d seeds, %d failed, %s of simulated time in %s", len(seeds), failed.Load(), time.Duration(virtual.Load()).Round(time.Minute), time.Since(began).Round(time.Second))
}

var childFlag = flag.Bool("sim.child", false, "run the seeds in this process; TestSeeds sets it for the processes it starts")

// What a process for one seed prints for the one that started it.
const virtualMark, traceMark = "simulated nanoseconds: ", "trace: "

// child is this test binary again, for one seed and with Procs processors.
func child(seed uint64, keep string, shrink, limit time.Duration) *exec.Cmd {
	cmd := exec.Command(os.Args[0], "-test.run=^TestSeeds$", "-test.v", "-test.timeout=0", "-sim.child", fmt.Sprintf("-sim.seeds=%d", seed),
		"-sim.keep="+keep, "-sim.shrink="+shrink.String(), "-sim.limit="+limit.String(), fmt.Sprintf("-sim.procs=%d", Procs), fmt.Sprintf("-sim.detail=%v", Detail))
	cmd.Env = append(os.Environ(), fmt.Sprintf("GOMAXPROCS=%d", Procs))
	return cmd
}

func oneSeed(t *testing.T, seed uint64, keep []int) {
	steps := Generate(seed)
	if keep != nil {
		steps = pickSteps(steps, keep)
	}
	res := Run(t, seed, steps, Sabotage{})
	fmt.Printf("%s%d\n", virtualMark, res.Virtual)
	for _, line := range res.Trace {
		fmt.Println(traceMark + line)
	}
	if !res.Failed() {
		return
	}
	kept := keep
	if keep == nil && *shrinkFlag > 0 {
		var all []int
		if all, res = Shrink(t, res, Sabotage{}, *shrinkFlag); len(all) < len(Generate(seed)) {
			kept = all
		}
	}
	t.Error(res.Report(kept))
}

// TestSameSeedSameTrace plays seeds twice, each time in a new process: the
// scenario, and what the settled system looks like at each settle step, have
// to be the same.
func TestSameSeedSameTrace(t *testing.T) {
	if testing.Short() {
		t.Skip("left out with -short")
	}
	t.Parallel()
	for _, seed := range []uint64{3, 5} {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			if a, b := Generate(seed), Generate(seed); !slices.Equal(a, b) {
				t.Fatal("the seed gave two scenarios")
			}
			var traces [2][]string
			var both sync.WaitGroup
			for i := range traces {
				both.Go(func() {
					out, err := child(seed, "", 0, *limitFlag).CombinedOutput()
					if err != nil {
						t.Errorf("seed %d: %v\n%s", seed, err, out)
					}
					for _, line := range strings.Split(string(out), "\n") {
						if rest, ok := strings.CutPrefix(line, traceMark); ok {
							traces[i] = append(traces[i], rest)
						}
					}
				})
			}
			both.Wait()
			if a, b := strings.Join(traces[0], "\n"), strings.Join(traces[1], "\n"); a != b {
				t.Fatalf("seed %d gave two traces:\n%s\n\nand:\n%s", seed, a, b)
			}
			if steps := len(Generate(seed)); len(traces[0]) <= steps {
				t.Fatalf("the trace has %d lines for %d steps, so it says nothing about the settled system:\n%s", len(traces[0]), steps, strings.Join(traces[0], "\n"))
			}
		})
	}
}

// tour is a short scenario that goes through the places the broken worlds break.
var tour = []Step{
	{Gap: time.Second, Kind: Open, Who: 0, Repo: "api", Branch: "feature/login", Name: "[env:alpha]", Build: BuildOK},
	{Gap: 5 * time.Second, Kind: Open, Who: 1, Repo: "web", Branch: "feature/pay", Name: "[env:beta]", Build: BuildOK},
	{Gap: 5 * time.Second, Kind: Open, Who: 2, Repo: "migrator", Branch: "feature/search", Name: "[env:gamma]", Build: BuildOK},
	{Gap: 3 * time.Minute, Kind: Settle},
	{Gap: 10 * time.Second, Kind: Push, N: 0, Build: BuildOK},
	{Gap: 10 * time.Second, Kind: Stop, Who: 1, Name: "beta"},
	{Gap: 10 * time.Second, Kind: Destroy, Who: 0, Name: "alpha"},
	{Gap: 10 * time.Second, Kind: Retitle, N: 1, Name: ""},
	{Gap: 10 * time.Second, Kind: Open, Who: 2, Repo: "worker", Branch: "feature/search", Name: "[env:delta]", Build: BuildOK},
	{Gap: 10 * time.Second, Kind: Open, Who: 0, Repo: "jobs", Branch: "feature/pay", Name: "[env:omega]", Build: BuildOK},
	{Gap: 10 * time.Second, Kind: Create, Who: 1, Name: "scratch"},
	{Gap: 10 * time.Second, Kind: Create, Who: 1, Name: "trial"},
	{Gap: 3 * time.Minute, Kind: Settle},
}

// away cuts a host off for so long that its environments move, and looks at
// the world while both copies exist.
var away = []Step{
	{Gap: time.Second, Kind: Open, Who: 0, Repo: "api", Branch: "feature/login", Name: "[env:alpha]", Build: BuildOK},
	{Gap: 3 * time.Minute, Kind: Settle},
	{Gap: 10 * time.Second, Kind: CutRunner, Name: "h1", D: 8 * time.Minute},
	{Gap: 5 * time.Minute, Kind: Stop, Who: whoDora, Name: "alpha"},
	{Gap: time.Minute, Kind: Settle},
}

// pushes come while the tests of the push before run.
var pushes = []Step{
	{Gap: time.Second, Kind: Open, Who: 0, Repo: "api", Branch: "feature/login", Name: "[env:alpha]", Build: BuildOK},
	{Gap: 2 * time.Minute, Kind: Push, N: 0, Build: BuildOK},
	{Gap: 100 * time.Second, Kind: Push, N: 0, Build: BuildOK},
	{Gap: 80 * time.Second, Kind: Redeploy, Who: 0, Name: "alpha"},
	{Gap: 80 * time.Second, Kind: Stop, Who: 0, Name: "alpha"},
	{Gap: time.Minute, Kind: Start, Who: 0, Name: "alpha"},
	{Gap: 3 * time.Minute, Kind: Settle},
}

// TestCheckerCanFail proves that the checks are not blind: the tour passes in
// a sound world, and in each broken world the invariant that is about the
// broken thing fails.
func TestCheckerCanFail(t *testing.T) {
	if testing.Short() {
		t.Skip("left out with -short")
	}
	t.Parallel()
	calm := tour[:4]
	scenario := func(inv string) []Step {
		switch inv {
		case "Stop keeps data": // the stopped environment keeps its pull request, so nothing ends it
			return slices.DeleteFunc(slices.Clone(tour), func(st Step) bool { return st.Kind == Retitle })
		case "Convergence":
			return []Step{tour[0], {Gap: time.Second, Kind: Crash, N: 3, D: time.Minute}, {Gap: 3 * time.Minute, Kind: Settle}}
		case "One copy at work":
			return away
		case "No orphans":
			return calm
		case "Saved data is there":
			return []Step{tour[0], tour[3], {Gap: 10 * time.Second, Kind: Save, Who: 0, Name: "alpha"}, tour[3]}
		case "Tests give way":
			return pushes
		}
		return tour
	}
	for name, steps := range map[string][]Step{"sound-tour": tour, "sound-away": away, "sound-pushes": pushes} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if res := Run(t, 1, steps, Sabotage{}); res.Failed() {
				t.Fatal(res.Report(nil))
			}
		})
	}
	// A project that the store does not know is removed, once an admin confirmed it.
	t.Run("sound-ghost", func(t *testing.T) {
		t.Parallel()
		if res := Run(t, 1, calm, Sabotage{ghost: true}); res.Failed() {
			t.Fatal(res.Report(nil))
		}
	})
	// The runner is given the password long after it was logged.
	t.Run("password-logged-early", func(t *testing.T) {
		t.Parallel()
		var once sync.Once
		bad := Sabotage{before: func(s *Sim, c *reconcilertest.Call) bool {
			if c.Op == "create" {
				once.Do(func() {
					s.log.Info("a tenant", "password", must(plan.Credentials{Secrets: s.w.Secrets}.Tenant(outside(), c.Env, "postgres")))
				})
			}
			return false
		}}
		steps := []Step{{Gap: time.Second, Kind: ServerDown, Name: "rabbitmq", D: 5 * time.Minute}, tour[0], tour[3]}
		res := Run(t, 1, steps, bad)
		if !slices.ContainsFunc(res.Violations, func(v Violation) bool { return v.Invariant == "Secrets stay hidden" }) {
			t.Fatalf("the password in the log was not found, only: %v", res.Violations)
		}
	})
	// The table leaves "Data stays" to "Order".
	t.Run("move-without-data", func(t *testing.T) {
		t.Parallel()
		steps := []Step{{Gap: time.Second, Kind: Create, Who: 1, Name: "scratch", Branch: ownServer}, tour[3]}
		for host := range 2 { // it is already on one of them
			steps = append(steps, Step{Gap: 10 * time.Second, Kind: Move, Who: 1, Name: "scratch", N: host + 1}, tour[3])
		}
		if res := Run(t, 1, steps, Sabotage{}); res.Failed() {
			t.Fatal(res.Report(nil))
		}
		res := Run(t, 1, steps, Sabotage{before: skipOp("write volume")})
		if !slices.ContainsFunc(res.Violations, func(v Violation) bool { return v.Invariant == "Order" }) {
			t.Fatalf("the lost data was not found, only: %v", res.Violations)
		}
	})
	for inv, bad := range Sabotages {
		t.Run(strings.ReplaceAll(inv, " ", "-"), func(t *testing.T) {
			t.Parallel()
			if !known(inv) {
				t.Fatalf("%q is not in the table", inv)
			}
			res := Run(t, 1, scenario(inv), bad)
			if !slices.ContainsFunc(res.Violations, func(v Violation) bool { return v.Invariant == inv }) {
				t.Fatalf("with %s, %q did not fail. It found: %v", bad.Name, inv, res.Violations)
			}
		})
	}
}

// TestShrink proves that a failing scenario gets shorter and still fails.
func TestShrink(t *testing.T) {
	if testing.Short() {
		t.Skip("left out with -short")
	}
	t.Parallel()
	bad := Sabotages["Stop keeps data"]
	steps := []Step{tour[0], tour[1], tour[3], tour[4], tour[5], {Gap: 3 * time.Minute, Kind: Settle}}
	res := Run(t, 1, steps, bad)
	if !res.Failed() {
		t.Fatal("the broken world passed")
	}
	keep, small := Shrink(t, res, bad, 3*time.Minute)
	if !small.Failed() || len(keep) > 3 || len(keep) != len(small.Steps) {
		t.Fatalf("%d steps were shrunk to %d, failed: %v", len(steps), len(keep), small.Failed())
	}
	if report := small.Report(keep); !strings.Contains(report, "Stop keeps data") || !strings.Contains(report, "trace (") {
		t.Fatalf("the report does not show what broke:\n%s", report)
	}
	if cmd := Command(7, []int{0, 2}); !strings.Contains(cmd, "-sim.seeds=7 -sim.keep=0,2") {
		t.Fatalf("the command does not say how to repeat it: %s", cmd)
	}
}

// TestShrinkNeedsLaterStep: the step that broke the invariant is not the last
// one that matters, because the fault has to last through the gap after it.
func TestShrinkNeedsLaterStep(t *testing.T) {
	if testing.Short() {
		t.Skip("left out with -short")
	}
	t.Parallel()
	bad := Sabotage{before: func(s *Sim, c *reconcilertest.Call) bool {
		if c.Op == "apply" && !s.link("h1").reachable() {
			s.violate("Order", "an apply while h1 is cut off")
		}
		return false
	}}
	steps := []Step{
		{Gap: time.Second, Kind: MainMoves, Repo: "web", Build: BuildOK},
		{Gap: time.Second, Kind: CutRunner, Name: "h1", D: 20 * time.Minute},
		tour[0],
		{Gap: 8 * time.Minute, Kind: Settle},
	}
	res := Run(t, 1, steps, bad)
	if !res.Failed() || res.Violations[0].Step != 2 {
		t.Fatalf("the broken world has to fail after step 2: %v", res.Violations)
	}
	if keep, small := Shrink(t, res, bad, 3*time.Minute); !small.Failed() || !slices.Equal(keep, []int{1, 2, 3}) {
		t.Fatalf("shrunk to the steps %v, failed: %v", keep, small.Failed())
	}
}

// TestJobOnReachableHost starts a job while one run of it is on a host that is
// cut off and one on a host that is not.
func TestJobOnReachableHost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSim(t, 1, Sabotage{})
		s.addHost("h3", 4*gib)
		s.link("h1").setCut(true)
		for n := range 30 { // the order of a map must not matter
			for _, host := range []core.HostID{"h1", "h2", "h3"} {
				s.seen.jobStarts(&reconcilertest.Call{Op: "job", Env: "k3f9q2", Host: host, Job: &core.JobRequest{RunID: "on-" + string(host), Component: fmt.Sprint("job-", n)}})
			}
			if len(s.broken()) != n+1 {
				t.Fatalf("the run on h2 was not found when one started on h3: %v", s.broken())
			}
		}
	})
}

func TestTable(t *testing.T) {
	seen := map[string]bool{}
	for _, inv := range Invariants {
		if seen[inv.Name] || inv.Design == "" || inv.How == "" || inv.When == "" {
			t.Errorf("the line %q of the table is double or not filled in", inv.Name)
		}
		seen[inv.Name] = true
	}
	// The table is checked against the design itself: every place it names is
	// a section there, and every invariant the design lists has a line.
	text, err := os.ReadFile("../../docs/DESIGN.md")
	if err != nil {
		t.Fatal(err)
	}
	sections := map[string]bool{}
	var chapter, section string
	var listed []string
	for _, line := range strings.Split(string(text), "\n") {
		if rest, ok := strings.CutPrefix(line, "## "); ok {
			chapter, section = rest, ""
		} else if rest, ok := strings.CutPrefix(line, "### "); ok {
			section = rest
			sections[chapter+" / "+section] = true
		} else if name, _, ok := strings.Cut(strings.TrimPrefix(line, "- "), ". "); ok && strings.HasPrefix(line, "- ") && chapter == "Simulation testing" && section == "Invariants" {
			listed = append(listed, name)
		}
	}
	for _, inv := range Invariants {
		for _, place := range strings.Split(inv.Design, "; ") {
			if !sections[place] {
				t.Errorf("%s: the design has no section %q", inv.Name, place)
			}
		}
	}
	if len(listed) < 10 {
		t.Fatalf("the list of invariants in the design was not found: %v", listed)
	}
	for _, name := range listed {
		if !seen[name] {
			t.Errorf("the design lists the invariant %q, and the table has no line for it", name)
		}
	}
}

// regressions are scenarios that once broke an invariant. Each stays here as
// the design asks: "the scenario is added as a fixed regression seed".
var regressions = map[string][]Step{
	// The api component stayed pinned to the branch after its pull request was on main.
	"rollback, then merge": {
		{Gap: time.Second, Kind: Open, Who: 0, Repo: "api", Branch: "feature/login", Name: "[env:alpha]", Build: BuildOK},
		{Gap: 2 * time.Minute, Kind: Push, N: 0, Build: BuildOK},
		{Gap: 2 * time.Minute, Kind: Rollback, Who: 0, Name: "alpha", N: 0},
		{Gap: 2 * time.Minute, Kind: Merge, N: 0, Flag: true, Build: BuildOK},
		{Gap: time.Minute, Kind: Settle},
	},
	// A pull request that followed a branch of one environment and then got a
	// tag for another was dismissed from the second when the first ended.
	"tag after following a branch": {
		{Gap: time.Second, Kind: Open, Who: 1, Repo: "api", Branch: "feature/login", Name: "", Build: BuildOK},
		{Gap: time.Minute, Kind: Create, Who: 1, Name: "scratch", N: 0, Alt: 1},
		{Gap: time.Second, Kind: Open, Who: 0, Repo: "web", Branch: "feature/pay", Name: "[env:beta]", Build: BuildOK},
		{Gap: 3 * time.Minute, Kind: Settle},
		{Gap: time.Second, Kind: Retitle, N: 0, Name: "[env:beta]"},
		{Gap: 3 * time.Minute, Kind: Settle},
		{Gap: time.Second, Kind: Destroy, Who: 1, Name: "scratch"},
		{Gap: 3 * time.Minute, Kind: Settle},
	},
	// The store goes back to a snapshot from before a data reset, a destroy and
	// a create: one environment has new passwords the store does not know, one
	// is in the store and gone from the hosts, one is on the hosts and unknown.
	// The store goes back to before a reset that has only dropped the data.
	"restore into a reset": {
		{Gap: 51 * time.Second, Kind: Open, Who: 0, Repo: "api", Branch: "feature/pay", Name: "[env:alpha]", Build: BuildOK},
		{Gap: 92 * time.Second, Kind: Restore, D: 79 * time.Second},
		{Gap: 49 * time.Second, Kind: Reset, Who: 0, Name: "alpha"},
	},
	"restore over a reset, a destroy and a create": {
		{Gap: time.Second, Kind: Open, Who: 0, Repo: "api", Branch: "feature/login", Name: "[env:alpha]", Build: BuildOK},
		{Gap: time.Second, Kind: Open, Who: 0, Repo: migratorRepo, Branch: "feature/login", Name: "[env:alpha]", Build: BuildOK},
		{Gap: time.Second, Kind: Open, Who: 1, Repo: "web", Branch: "feature/pay", Name: "[env:beta]", Build: BuildOK},
		{Gap: 3 * time.Minute, Kind: Settle},
		{Gap: time.Second, Kind: Restore, D: 9 * time.Minute},
		{Gap: time.Minute, Kind: Reset, Who: 0, Name: "alpha"},
		{Gap: 2 * time.Minute, Kind: Destroy, Who: 1, Name: "beta"},
		{Gap: 2 * time.Minute, Kind: Create, Who: 2, Name: "gamma"},
		{Gap: 6 * time.Minute, Kind: Settle},
	},
	// The store goes back to before a report that the pull request still shows,
	// and the environment is again as the older report said. Nothing was written.
	"restore to before the last report": {
		{Gap: time.Second, Kind: Open, Who: 1, Repo: "web", Branch: "feature/login", Name: "[env]", Build: BuildOK},
		{Gap: 4 * time.Minute, Kind: ServerDown, Name: "rabbitmq", D: 4 * time.Minute},
		{Gap: 3 * time.Second, Kind: Restore, D: 5 * time.Minute},
		{Gap: 2*time.Minute + 30*time.Second, Kind: GitDown, D: 4 * time.Minute},
		{Gap: 5 * time.Minute, Kind: Settle},
	},
	// The store is lost just after a tag was taken away. The new store knows of
	// no report, and the pull request kept the status of the environment.
	"empty store after a tag was removed": {
		{Gap: time.Second, Kind: Open, Who: 1, Repo: "jobs", Branch: "bugfix/login", Name: "[env:beta]", Build: BuildOK},
		{Gap: 3 * time.Minute, Kind: Settle},
		{Gap: 5 * time.Second, Kind: Retitle, N: 0, Name: ""},
		{Gap: 13 * time.Second, Kind: Wipe},
		{Gap: 3 * time.Minute, Kind: Settle},
	},
	// A command is written, the environment is destroyed two seconds later, and
	// only then the comment is read. It was taken for new, and the tag counted again.
	"a command from before the destroy": {
		{Gap: time.Second, Kind: Open, Who: 0, Repo: "api", Branch: "feature/search", Name: "[env:beta]", Build: BuildOK},
		{Gap: 3 * time.Minute, Kind: Settle},
		{Gap: 5 * time.Second, Kind: Comment, N: 0, Name: "/bento up"},
		{Gap: 2 * time.Second, Kind: Destroy, Who: 0, Name: "beta"},
		{Gap: 5 * time.Minute, Kind: Settle},
	},
	// A rollback to a revision from before a pull request joined holds its
	// component at the old commit of main. The hold has to end with the merge.
	"rollback past a join, then merge": {
		{Gap: time.Second, Kind: Open, Who: 0, Repo: "web", Branch: "feature/login", Name: "[env:alpha]", Build: BuildOK},
		{Gap: 3 * time.Minute, Kind: Settle},
		{Gap: time.Second, Kind: Open, Who: 0, Repo: "api", Branch: "feature/pay", Name: "[env:alpha]", Build: BuildOK},
		{Gap: 3 * time.Minute, Kind: Settle},
		{Gap: time.Second, Kind: Rollback, Who: 0, Name: "alpha", N: 0},
		{Gap: 3 * time.Minute, Kind: Settle},
		{Gap: time.Second, Kind: Merge, N: 1, Flag: true, Build: BuildOK},
		{Gap: 3 * time.Minute, Kind: Settle},
	},
	// A conflicted environment keeps its members. One who took its tag away
	// while the conflict lasted has to be out once the conflict is over.
	"leave a conflicted environment": {
		{Gap: time.Second, Kind: Open, Who: 0, Repo: "web", Branch: "feature/login", Name: "[env:beta]", Build: BuildOK},
		{Gap: time.Second, Kind: Open, Who: 1, Repo: "worker", Branch: "feature/pay", Name: "[env:beta]", Build: BuildOK},
		{Gap: 3 * time.Minute, Kind: Settle},
		{Gap: time.Second, Kind: Open, Who: 2, Repo: "web", Branch: "feature/search", Name: "[env:beta]", Build: BuildOK},
		{Gap: 3 * time.Minute, Kind: Settle},
		{Gap: time.Second, Kind: Retitle, N: 1, Name: ""},
		{Gap: 3 * time.Minute, Kind: Settle},
		{Gap: time.Second, Kind: Retitle, N: 2, Name: ""},
		{Gap: 3 * time.Minute, Kind: Settle},
	},
	// The store is lost while the newest commit of a main branch has no image.
	// The environment that comes back pinned no commit for that component.
	"empty store while main is building": {
		{Gap: time.Second, Kind: Open, Who: 0, Repo: "web", Branch: "feature/login", Name: "[env:alpha]", Build: BuildOK},
		{Gap: 3 * time.Minute, Kind: Settle},
		{Gap: time.Second, Kind: MainMoves, Repo: "api", Alt: 1, Build: BuildLate},
		{Gap: 10 * time.Second, Kind: Wipe},
		{Gap: 3 * time.Minute, Kind: Settle},
	},
}

func TestRegressions(t *testing.T) {
	t.Parallel()
	for name, steps := range regressions {
		t.Run(strings.ReplaceAll(name, " ", "-"), func(t *testing.T) {
			t.Parallel()
			if res := Run(t, 1, steps, Sabotage{}); res.Failed() {
				t.Fatal(res.Report(nil))
			}
		})
	}
}

var printFlag = flag.Bool("sim.print", false, "print the scenarios of the seeds and do not run them")

func TestPrint(t *testing.T) {
	if !*printFlag {
		t.Skip("needs -sim.print")
	}
	seeds, _ := parseSeeds(*seedsFlag)
	for _, seed := range seeds {
		for i, st := range Generate(seed) {
			fmt.Printf("%d: %3d  %s\n", seed, i, st)
		}
	}
}

var stuckFlag = flag.Uint64("sim.stuck", 0, "make the scenario of this seed shorter, which does not end; each try is a process of its own and may take -sim.limit, which is one minute here unless it is set. A long scenario needs a longer -sim.shrink")

// TestShrinkStuck shortens a scenario that spins. Such a run cannot be ended
// from inside, so every try runs this test binary again and waits for it to
// give up.
func TestShrinkStuck(t *testing.T) {
	seed := *stuckFlag
	if seed == 0 {
		t.Skip("needs -sim.stuck")
	}
	keep, err := parseKeep(*keepFlag)
	if err != nil {
		t.Fatal(err)
	}
	if keep == nil {
		for i := range Generate(seed) {
			keep = append(keep, i)
		}
	}
	// A try that spins takes the whole limit, and the usual one is longer than
	// the time to spend.
	limit := time.Minute
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "sim.limit" {
			limit = *limitFlag
		}
	})
	spins := func(candidate []int) bool {
		err := child(seed, joinInts(candidate), 0, limit).Run()
		var exit *exec.ExitError
		return errors.As(err, &exit) && exit.ExitCode() == stuckExit
	}
	if !spins(keep) {
		t.Fatalf("seed %d ends within %s with these steps", seed, limit)
	}
	keep = Minimize(keep, time.Now().Add(*shrinkFlag), spins)
	t.Logf("seed %d still spins with %d steps:", seed, len(keep))
	for _, st := range pickSteps(Generate(seed), keep) {
		t.Logf("  %s", st)
	}
	t.Logf("repeat it with: %s -sim.limit=%s", Command(seed, keep), limit)
}
