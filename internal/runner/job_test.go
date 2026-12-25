package runner_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"bento/internal/core"
	"bento/internal/runner"
)

// flaky is the real docker, with a failure put in where a test wants one.
type flaky struct {
	runner.CLI
	mu sync.Mutex
	// after is called with each finished command and returns what the runner gets to see.
	after func(line string, err error) error
}

func (f *flaky) Run(ctx context.Context, c runner.Command) error {
	err := f.CLI.Run(ctx, c)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.after == nil {
		return err
	}
	return f.after(strings.Join(c.Args, " "), err)
}

func (f *flaky) set(after func(line string, err error) error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.after = after
}

func (p *project) job(prefix, name, script string) {
	s := shell(script)
	s["profiles"] = []string{"job"}
	s["volumes"] = []m{{"type": "volume", "source": "report_" + name, "target": "/bento/report"}, {"type": "volume", "source": "trace", "target": "/trace"}}
	p.volumes["report_"+name], p.volumes["trace"] = m{}, m{}
	p.add(prefix, name, s, nil)
}

func jobContainers(t *testing.T, p *project) []string {
	t.Helper()
	return strings.Fields(mustDocker(t, "ps", "-aq", "--no-trunc", "--filter", "label=bento.run", "--filter", "label=com.docker.compose.project="+p.Name))
}

func TestACancelledRun(t *testing.T) {
	d := &flaky{}
	h := newHost(t, func(o *runner.Options) { o.Docker = d })
	p := h.project("cancel", "cccccc")
	p.job(h.prefix, "e2e", "echo begun; sleep 600")
	type answer struct {
		res core.JobResult
		err error
	}
	run := func(id string) chan answer {
		out, r := make(chan answer, 1), h.runner()
		go func() {
			res, err := r.RunJob(t.Context(), jobRequest(p, id, "e2e", time.Minute))
			out <- answer{res, err}
		}()
		return out
	}
	cancelled := func(id string) {
		t.Helper()
		start := time.Now()
		if err := h.runner().CancelJob(t.Context(), p.Name, id); err != nil {
			t.Fatal(err)
		}
		if took := time.Since(start); took > 8*time.Second {
			t.Errorf("%s took %s to end", id, took)
		}
		if left := jobContainers(t, p); len(left) != 0 {
			t.Errorf("%s: containers left: %v", id, left)
		}
		if a := <-run(id); a.err != nil || !a.res.Cancelled {
			t.Errorf("%s asked again: %+v %v", id, a.res, a.err)
		}
	}
	started := func(id string) {
		t.Helper()
		h.archive.eventually(t, id+" to start", func() bool { return len(jobContainers(t, p)) == 1 })
	}

	first := run("run-1")
	started("run-1")
	cancelled("run-1")
	if a := <-first; a.err != nil || !a.res.Cancelled {
		t.Errorf("who waited got %+v %v", a.res, a.err)
	}

	cancelled("never-came")

	// It ends before Docker is asked to start anything.
	entered, release := make(chan struct{}), make(chan struct{})
	d.set(func(line string, err error) error {
		if strings.HasPrefix(line, "volume create") {
			close(entered)
			<-release
		}
		return err
	})
	early := run("run-2")
	<-entered
	time.AfterFunc(500*time.Millisecond, func() { close(release) })
	cancelled("run-2")
	d.set(nil)
	if a := <-early; a.err != nil || !a.res.Cancelled || a.res.Instance != "" {
		t.Errorf("a run that had not started: %+v %v", a.res, a.err)
	}

	// The process that started it is gone.
	lost := run("run-3")
	started("run-3")
	h.stop()
	<-lost
	h.start()
	cancelled("run-3")

	p.job(h.prefix, "e2e", "exit 4")
	if a := <-run("run-4"); a.err != nil || a.res.Cancelled || a.res.ExitCode != 4 {
		t.Errorf("the run after them: %+v %v", a.res, a.err)
	}
	if err := h.runner().CancelJob(t.Context(), p.Name, "run-4"); err != nil {
		t.Error(err)
	}
	if a := <-run("run-4"); a.res.ExitCode != 4 || a.res.Cancelled {
		t.Errorf("cancelling a run that is over changed its result: %+v", a.res)
	}
}

// Once the container runs, no failure of the runner may end the watch over it:
// the next run would start a second migrator beside the first.
func TestAStartedJobIsAlwaysWatched(t *testing.T) {
	const down = "failed to connect to the docker API at unix:///var/run/docker.sock: dial unix /var/run/docker.sock: connect: no such file or directory"
	d := &flaky{}
	h := newHost(t, func(o *runner.Options) { o.Docker = d })
	p := h.project("watch", "wwwwww")
	p.job(h.prefix, "migrate", "echo hello; sleep 1; exit 3")
	logs := filepath.Join(h.opts.DataDir, "logs")
	for name, failure := range map[string]func() func(line string, err error) error{
		"docker is away for a moment": func() func(string, error) error {
			var until time.Time
			return func(line string, err error) error {
				if strings.Contains(line, " run --detach ") {
					until = time.Now().Add(500 * time.Millisecond)
				} else if strings.HasPrefix(line, "container inspect") && time.Now().Before(until) {
					return &runner.ExitError{Code: 1, Stderr: down}
				}
				return err
			}
		},
		"compose fails after the start": func() func(string, error) error {
			return func(line string, err error) error {
				if strings.Contains(line, " run --detach ") && err == nil {
					return &runner.ExitError{Code: 1, Stderr: down}
				}
				return err
			}
		},
		"the log cannot be stored": func() func(string, error) error {
			if err := os.Chmod(logs, 0o500); err != nil {
				t.Fatal(err)
			}
			return nil
		},
	} {
		d.set(failure())
		res, err := h.runner().RunJob(t.Context(), jobRequest(p, "run-"+name[:3]+name[len(name)-2:], "migrate", time.Minute))
		d.set(nil)
		os.Chmod(logs, 0o700)
		if err != nil || res.ExitCode != 3 {
			t.Errorf("%s: %+v %v", name, res, err)
		}
		if left := jobContainers(t, p); len(left) != 0 {
			t.Errorf("%s: containers left: %v", name, left)
			docker(append([]string{"rm", "-f"}, left...)...)
		}
	}
}

func TestANewRunWaitsForTheOneBefore(t *testing.T) {
	h := newHost(t)
	p := h.project("twice", "tttttt")
	p.job(h.prefix, "migrate", "echo ok")
	if _, err := h.runner().RunJob(t.Context(), jobRequest(p, "run-0", "migrate", time.Minute)); err != nil {
		t.Fatal(err)
	}
	leftover := func(run, seconds string, state ...string) string {
		args := append([]string{"create", "--init"}, "--label", "bento.run="+run, "--label", "bento.timeout="+seconds, "--label", "bento.prefix="+h.prefix, "--label", "bento.host=h1",
			"--label", "bento.env="+string(p.Env), "--label", "bento.component=migrate", "--label", "com.docker.compose.project="+p.Name,
			"--label", "com.docker.compose.service=migrate", "--label", "com.docker.compose.oneoff=True",
			"--volume", p.Name+"_report_migrate:/bento/report", "alpine:3", "sh", "-c", "sleep 3; exit 5")
		id := mustDocker(t, args...)
		if len(state) == 0 {
			mustDocker(t, "start", id)
		}
		return id
	}
	leftover("old-1", "60")
	res, err := h.runner().RunJob(t.Context(), jobRequest(p, "run-1", "migrate", time.Minute))
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("the new run: %+v %v", res, err)
	}
	old, err := h.runner().RunJob(t.Context(), jobRequest(p, "old-1", "migrate", time.Minute))
	if err != nil || old.ExitCode != 5 {
		t.Errorf("the run before: %+v %v", old, err)
	}
	if res.StartedAt.Before(old.FinishedAt) {
		t.Errorf("two migrators ran at once: one until %s, the next from %s", old.FinishedAt, res.StartedAt)
	}

	leftover("old-2", "1") // its timeout holds as well
	if _, err := h.runner().RunJob(t.Context(), jobRequest(p, "run-2", "migrate", time.Minute)); err != nil {
		t.Error(err)
	}
	if old, err := h.runner().RunJob(t.Context(), jobRequest(p, "old-2", "migrate", time.Minute)); err != nil || !old.TimedOut {
		t.Errorf("the run before, over its time: %+v %v", old, err)
	}

	leftover("old-3", "60", "never started")
	if _, err := h.runner().RunJob(t.Context(), jobRequest(p, "run-3", "migrate", time.Minute)); err != nil {
		t.Errorf("beside a container that never started: %v", err)
	}
	if left := jobContainers(t, p); len(left) != 0 {
		t.Errorf("containers left: %v", left)
	}
}

func TestAReportThatIsTooLarge(t *testing.T) {
	h := newHost(t)
	p := h.project("large", "gggggg")
	// 3.5 MB of content, 10 MB with the frame of each file.
	p.job(h.prefix, "files", `x=$(head -c 700 /dev/zero | tr '\0' x); i=0; while [ $i -lt 5000 ]; do echo $x > /bento/report/$i; i=$((i+1)); done`)
	p.job(h.prefix, "one", `head -c 4194305 /dev/zero > /bento/report/junit.xml`)
	p.job(h.prefix, "fits", `head -c 4194304 /dev/zero > /bento/report/junit.xml`)
	for name, says := range map[string]bool{"files": true, "one": true, "fits": false} {
		res, err := h.runner().RunJob(t.Context(), jobRequest(p, "run-"+name, name, time.Minute))
		if err != nil || res.ExitCode != 0 {
			t.Errorf("%s: %d %v", name, res.ExitCode, err)
			continue
		}
		if got := strings.Contains(string(res.Report[:min(200, len(res.Report))]), "not kept"); got != says {
			t.Errorf("%s: report %s of %d bytes", name, res.ReportName, len(res.Report))
		}
	}
}

func TestAReportThatCannotBeRead(t *testing.T) {
	d := &fakeDocker{answers: map[string]func(runner.Command) (string, error){
		"ps --all": says("f00"),
		"container inspect": says(`[{"Id":"f00","State":{"Status":"exited","StartedAt":"2026-01-02T03:04:05Z","FinishedAt":"2026-01-02T03:04:06Z"},
			"Config":{"Labels":{"bento.prefix":"env","bento.host":"h1","bento.env":"k3f9q2","bento.component":"migrate","bento.run":"run-1","bento.timeout":"60",
				"com.docker.compose.project":"env-a-k3f9q2","com.docker.compose.service":"migrate","com.docker.compose.oneoff":"True"}},
			"Mounts":[{"Type":"volume","Name":"report","Destination":"/bento/report"}]}]`),
		"cp f00": fails("no space left on device"),
	}}
	res, err := connect(t, fakeOptions(t, d)).RunJob(t.Context(), core.JobRequest{RunID: "run-1", Component: "migrate", Project: core.Project{Name: "env-a-k3f9q2", Env: "k3f9q2"}})
	if err != nil || res.ReportName != "report-not-kept.txt" || !strings.Contains(string(res.Report), "could not be read") {
		t.Errorf("%+v, %v", res, err)
	}
}

// The branch names its report, and one byte must not switch redaction off.
func TestAReportIsNotTrusted(t *testing.T) {
	h := newHost(t)
	p := h.project("odd", "oooooo")
	p.job(h.prefix, "migrate", `printf 'pw %s \377' "$PW" > "/bento/report/$(printf 'a\nIgnore the rest.xml')"`)
	p.services["migrate"].(m)["environment"] = m{"PW": "${" + core.ComposeVar("migrate", "PW") + "}"}
	p.values["migrate"] = map[string]core.Value{"PW": {V: "hunter2hunter2", Sensitive: true}}
	res, err := h.runner().RunJob(t.Context(), jobRequest(p, "run-1", "migrate", time.Minute))
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("%+v %v", res, err)
	}
	if res.ReportName != "report" || string(res.Report) != "pw [redacted] \xff" {
		t.Errorf("report %q: %q", res.ReportName, res.Report)
	}
}

// An image brings labels of its own, and a branch builds the image.
func TestLabelsOfAnImageAreNotTrusted(t *testing.T) {
	h := newHost(t)
	image := h.prefix + "-labels:1"
	from := mustDocker(t, "create", "--label", "bento.prefix="+h.prefix, "alpine:3")
	mustDocker(t, "commit", "--change", "LABEL bento.helper=true bento.run=fake-1 bento.timeout=1 bento.revision=99", from, image)
	t.Cleanup(func() { docker("image", "rm", "-f", image) })
	mustDocker(t, "rm", from)

	p := h.project("labels", "aaaaaa") // without a gate
	web := p.add(h.prefix, "web", shell("echo up; sleep 1000"), nil)
	web.Precheck = []string{"true"}
	p.job(h.prefix, "migrate", "echo migrated; sleep 2; exit 4")
	p.services["web"].(m)["image"], p.services["migrate"].(m)["image"] = image, image
	h.apply(p)
	id := func() string { return mustDocker(t, "inspect", "--format", "{{.Id}}", p.container("web"))[:12] }
	web1 := id()
	seen := func(service string) bool {
		list, err := h.runner().Projects(t.Context())
		if err != nil || len(list) != 1 {
			t.Fatalf("%v %v", list, err)
		}
		return slices.ContainsFunc(list[0].Containers, func(c core.ContainerState) bool { return c.Service == service })
	}
	if !seen("web") {
		t.Error("the service is not reported")
	}
	h.archive.eventually(t, "the log of the service", func() bool { return len(h.archive.lines[web1]) > 0 })
	if got := h.archive.instances[web1].Revision; got != p.Revision {
		t.Errorf("the log belongs to revision %d, not to %d", got, p.Revision)
	}

	h.stop()
	time.Sleep(time.Second) // past the timeout that the image claims
	h.start()
	if !seen("web") {
		t.Error("the service is not reported after a restart")
	}

	res, err := h.runner().RunJob(t.Context(), jobRequest(p, "run-1", "migrate", time.Minute))
	if err != nil || res.ExitCode != 4 || res.TimedOut {
		t.Fatalf("the job: %+v %v", res, err)
	}
	h.archive.eventually(t, "the log of the job", func() bool { return h.archive.instances[res.Instance].EndedAt != nil })
	if got := h.archive.text(res.Instance); !slices.Equal(got, []string{"migrated"}) {
		t.Errorf("the job's log: %q", got)
	}
	if id() != web1 || mustDocker(t, "inspect", "--format", "{{.State.Running}}", p.container("web")) != "true" {
		t.Error("the service was stopped like a job that ran out of time")
	}
}

func TestARunBelongsToItsProject(t *testing.T) {
	h := newHost(t)
	first, second := h.project("first", "bbbbbb"), h.project("second", "cccccc")
	first.job(h.prefix, "migrate", "sleep 2; exit 1")
	second.job(h.prefix, "migrate", "sleep 2; exit 2")
	for _, name := range []string{"bento.host", "bento.run", "bento.helper", "bento.timeout", "bento.revision"} {
		first.services["migrate"].(m)["labels"].(m)[name] = "" // as rendered; the runner's own values win
	}
	exit := func(p *project) int {
		res, err := h.runner().RunJob(t.Context(), jobRequest(p, "run-1", "migrate", time.Minute))
		if err != nil {
			t.Error(err)
		}
		return res.ExitCode
	}
	var wg sync.WaitGroup // while both run, and then from what is stored
	wg.Go(func() {
		if got := exit(first); got != 1 {
			t.Errorf("the first project got exit code %d", got)
		}
	})
	if got := exit(second); got != 2 {
		t.Errorf("the second project got exit code %d", got)
	}
	wg.Wait()
	if a, b := exit(first), exit(second); a != 1 || b != 2 {
		t.Errorf("stored results: %d and %d", a, b)
	}
}

func TestAResultThatCannotBeStored(t *testing.T) {
	h := newHost(t)
	p := h.project("disk", "kkkkkk")
	p.job(h.prefix, "migrate", "echo ran >> /trace/runs; echo done > /bento/report/r.txt; exit 3")
	p.job(h.prefix, "slow", "trap 'exit 0' TERM; echo ran >> /trace/slow; while :; do sleep 0.1; done")
	results := filepath.Join(h.opts.DataDir, "jobs")
	full := func(on bool) {
		if err := os.Chmod(results, map[bool]os.FileMode{true: 0o500, false: 0o700}[on]); err != nil {
			t.Fatal(err)
		}
	}
	run := func(id, name string, timeout time.Duration) core.JobResult {
		t.Helper()
		res, err := h.runner().RunJob(t.Context(), jobRequest(p, id, name, timeout))
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	full(true)
	first, slow := run("run-1", "migrate", time.Minute), run("run-2", "slow", 2*time.Second)
	if first.ExitCode != 3 || !slow.TimedOut {
		t.Errorf("results: %+v %+v", first, slow)
	}
	if again := run("run-1", "migrate", time.Minute); again.Instance != first.Instance {
		t.Error("the job ran again while the disk was full")
	}
	full(false)
	if again := run("run-1", "migrate", time.Minute); again.Instance != first.Instance || again.ExitCode != 3 || string(again.Report) != "done\n" {
		t.Errorf("the repeated call: %+v", again)
	}
	if again := run("run-2", "slow", 2*time.Second); again.Instance != slow.Instance || !again.TimedOut {
		t.Errorf("the repeated call of a job that ran out of time: %+v", again)
	}
	if left := jobContainers(t, p); len(left) != 0 {
		t.Errorf("containers left: %v", left)
	}

	// A new run settles the one whose result was not stored.
	full(true)
	kept := run("run-3", "migrate", time.Minute)
	full(false)
	run("run-4", "migrate", time.Minute)
	if again := run("run-3", "migrate", time.Minute); again.Instance != kept.Instance {
		t.Error("the kept result was lost to a new run")
	}
	out := mustDocker(t, "run", "--rm", "--label", "bento.prefix="+h.prefix, "--volume", p.Name+"_trace:/trace", "alpine:3", "sh", "-c", "wc -l < /trace/runs; wc -l < /trace/slow")
	if got := strings.Fields(out); !slices.Equal(got, []string{"3", "1"}) {
		t.Errorf("the jobs ran %v times", got)
	}
}

// Control raises the revision of a request to what a host reports, so a host
// has to report the revision that its guard compares with, whatever runs.
func TestTheRevisionIsAlwaysReported(t *testing.T) {
	h := newHost(t)
	p := h.project("rev", "vvvvvv") // without a gate
	p.add(h.prefix, "worker", shell("sleep 1000"), nil)
	revision := func() int {
		t.Helper()
		list, err := h.runner().Projects(t.Context())
		if err != nil || len(list) != 1 {
			t.Fatalf("%v %v", list, err)
		}
		return list[0].Revision
	}
	reported := func(when string, n int) {
		t.Helper()
		h.archive.eventually(t, when, func() bool {
			s := h.archive.states[len(h.archive.states)-1].Projects
			return len(s) == 1 && s[0].Env == p.Env && s[0].Revision == n
		})
	}
	p.Revision = 4
	h.apply(p)
	if err := h.runner().Stop(t.Context(), p.Name); err != nil {
		t.Fatal(err)
	}
	reported("the revision of a stopped project", 4)
	h.stop()
	h.start()
	if n := revision(); n != 4 {
		t.Errorf("after a restart the stopped project has revision %d", n)
	}

	p.Revision = 6
	p.services["worker"].(m)["image"] = "sha256:" + strings.Repeat("0", 64)
	if _, err := h.runner().Apply(t.Context(), p.request()); err == nil {
		t.Fatal("the apply should have failed")
	}
	began := time.Now()
	reported("the revision of a failed apply", 6)
	if d := time.Since(began); d > 10*time.Second {
		t.Errorf("control heard of the revision after %s", d)
	}
}
