package runner

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"bento/internal/atomicfile"
	"bento/internal/core"
)

const (
	maxReport   = 4 << 20
	resultKeep  = 24 * time.Hour
	dockerRetry = 2 * time.Second
)

var runIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// jobs keeps the runs that are in progress and the results of finished ones.
type jobs struct {
	dir string

	mu     sync.Mutex
	active map[string]*job
}

type job struct {
	ctx    context.Context // ends when the run is cancelled
	cancel context.CancelFunc
	done   chan struct{}
	result core.JobResult
	err    error
}

func (j *jobs) open() error { return os.MkdirAll(j.dir, 0o700) }

// runKey names a run together with its project, so nobody gets the result of
// another project by its run ID. Neither part can hold a dot.
func runKey(project, run string) string { return project + "." + run }

func (c container) runKey() string { return runKey(c.label(labelProject), c.label(labelRun)) }

func (j *jobs) path(key string) string { return filepath.Join(j.dir, key+".json") }

func (j *jobs) finished(key string) (core.JobResult, bool) {
	var res core.JobResult
	raw, err := os.ReadFile(j.path(key))
	return res, err == nil && json.Unmarshal(raw, &res) == nil
}

func (j *jobs) get(key string) *job {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.active[key]
}

func (j *jobs) prune(now time.Time) {
	entries, _ := os.ReadDir(j.dir)
	for _, e := range entries {
		if info, err := e.Info(); err == nil && now.Sub(info.ModTime()) > resultKeep {
			os.Remove(filepath.Join(j.dir, e.Name()))
		}
	}
}

// RunJob starts a job container and waits for its end. A repeated RunID
// attaches to the run or returns its stored result, also after a restart.
func (r *runner) RunJob(ctx context.Context, req core.JobRequest) (core.JobResult, error) {
	if !runIDRE.MatchString(req.RunID) {
		return core.JobResult{}, core.Errorf(core.ReasonInvalidRequest, "run id %q is not usable as a file name", req.RunID)
	}
	if err := r.checkProject(req.Project.Name); err != nil {
		return core.JobResult{}, err
	}
	key := runKey(req.Project.Name, req.RunID)
	if res, ok := r.jobs.finished(key); ok {
		return res, nil
	}
	if j := r.jobs.get(key); j != nil {
		return j.wait(ctx)
	}
	releaseJob, err := r.jobTurn(ctx, req)
	if err != nil {
		return core.JobResult{}, err
	}
	if res, ok := r.jobs.finished(key); ok {
		releaseJob()
		return res, nil
	}
	releaseProject, err := r.lockProject(ctx, req.Project.Name)
	if err != nil {
		releaseJob()
		return core.JobResult{}, err
	}
	j, fresh := r.jobs.start(r.ctx, key)
	if !fresh { // housekeeping has just taken it over
		releaseProject()
		releaseJob()
		return j.wait(ctx)
	}
	if res, ok := r.jobs.finished(key); ok { // CancelJob did not see the run yet
		r.jobs.finish(key, j, res, nil)
		releaseProject()
		releaseJob()
		return res, nil
	}
	// From here on the run belongs to the runner, not to this call.
	r.wg.Go(func() {
		defer releaseJob()
		id, err := r.launch(j.ctx, req)
		releaseProject()
		var res core.JobResult
		if err == nil {
			res, err = r.supervise(r.ctx, j, req.RunID, id)
		} else if j.ctx.Err() != nil && r.ctx.Err() == nil {
			res, err = core.JobResult{Cancelled: true}, nil
		}
		r.jobs.finish(key, j, res, err)
	})
	return j.wait(ctx)
}

// CancelJob ends a run whose result nobody needs any more, and returns when
// nothing of it is left. A run that never got here cannot start afterwards.
func (r *runner) CancelJob(ctx context.Context, project, run string) error {
	if !runIDRE.MatchString(run) {
		return core.Errorf(core.ReasonInvalidRequest, "run id %q is not usable as a file name", run)
	}
	if err := r.checkProject(project); err != nil {
		return err
	}
	key := runKey(project, run)
	if _, ok := r.jobs.finished(key); !ok {
		if err := r.jobs.store(key, core.JobResult{Cancelled: true}); err != nil {
			return core.Wrap(core.ReasonApplyFailed, err, "remember that run %s is cancelled", run)
		}
	}
	j := r.jobs.get(key)
	if j == nil { // nobody watches it, but its container may run
		list, err := r.ownContainers(ctx, labelRun+"="+run, labelProject+"="+project)
		if err != nil {
			return core.Wrap(core.ReasonApplyFailed, err, "look for run %s", run)
		}
		for _, c := range list {
			if c.job() && !c.State.StartedAt.IsZero() {
				j = r.resume(c)
			}
		}
	}
	if j == nil {
		return nil
	}
	j.cancel()
	if _, err := j.wait(ctx); ctx.Err() != nil {
		return ctx.Err()
	} else if err != nil {
		slog.Warn("a cancelled run ended without a result", "run", run, "error", err)
	}
	return nil
}

// jobTurn waits until no other run of the job is left, and holds the job until
// release. Two runs at once would work on the same data and share the volume
// for reports. A container that nobody watches is taken over first.
func (r *runner) jobTurn(ctx context.Context, req core.JobRequest) (release func(), err error) {
	project, component := req.Project.Name, req.Component
	for try := 0; ; try++ {
		release, err := r.locks.acquire(ctx, jobLock(project, component))
		if err != nil {
			return nil, err
		}
		before, err := r.earlierRuns(ctx, req)
		if err == nil && len(before) == 0 {
			return release, nil
		}
		release()
		if err != nil {
			return nil, err
		}
		if try == 2 {
			e := core.Errorf(core.ReasonApplyFailed, "run %s of %s left a container whose result this host cannot store, so no new run starts; check the free disk space", before[0].label(labelRun), component)
			e.Component = component
			return nil, e
		}
		for _, c := range before {
			slog.Warn("a new run of a job waits for the one before", "project", project, "job", component, "run", req.RunID, "before", c.label(labelRun))
			if _, err := r.resume(c).wait(ctx); ctx.Err() != nil {
				return nil, ctx.Err()
			} else if err != nil {
				slog.Warn("the run before ended without a result", "run", c.label(labelRun), "error", err)
			}
		}
	}
}

// earlierRuns lists the containers of other runs of the job, and removes those
// that never started. It needs the job's lock.
func (r *runner) earlierRuns(ctx context.Context, req core.JobRequest) (started []container, err error) {
	list, err := r.ownContainers(ctx, labelRun, labelProject+"="+req.Project.Name, labelService+"="+req.Component)
	if err != nil {
		return nil, core.Wrap(core.ReasonApplyFailed, err, "look for earlier runs of %s", req.Component)
	}
	var dead []container
	for _, c := range list {
		if !c.job() {
			continue
		} else if c.State.StartedAt.IsZero() {
			dead = append(dead, c)
		} else if c.label(labelRun) != req.RunID {
			started = append(started, c)
		}
	}
	return started, r.discard(ctx, dead)
}

func jobLock(project, component string) string { return "job/" + project + "/" + component }

// start registers a run. fresh is false when someone watches it already.
func (j *jobs) start(ctx context.Context, key string) (running *job, fresh bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if running := j.active[key]; running != nil {
		return running, false
	}
	running = &job{done: make(chan struct{})}
	running.ctx, running.cancel = context.WithCancel(ctx)
	j.active[key] = running
	return running, true
}

func (j *jobs) store(key string, res core.JobResult) error {
	raw, err := json.Marshal(res)
	if err != nil {
		return err
	}
	return atomicfile.Write(j.path(key), raw, 0o600)
}

// finish answers everyone who waits. An error is not stored anywhere, so
// repeating the call tries again.
func (j *jobs) finish(key string, running *job, res core.JobResult, err error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	running.result, running.err = res, err
	running.cancel()
	close(running.done)
	delete(j.active, key)
}

func (j *job) wait(ctx context.Context) (core.JobResult, error) {
	select {
	case <-j.done:
		return j.result, j.err
	case <-ctx.Done():
		return core.JobResult{}, ctx.Err()
	}
}

// launch starts the job's container, or finds the one that an earlier call
// started, and returns its ID. An error means that no container runs, so a new
// run is safe.
func (r *runner) launch(ctx context.Context, req core.JobRequest) (id string, err error) {
	limit, cancelLimit := context.WithTimeout(r.ctx, workLimit)
	defer cancelLimit()
	ctx, cancel := context.WithTimeout(ctx, workLimit)
	defer cancel()
	name := req.Project.Name
	if id, err := r.startedRun(ctx, req); err != nil || id != "" {
		return id, err
	}
	file, err := parseCompose(req.Project.Compose)
	if err != nil {
		return "", err
	}
	if err := file.check(r.opts.Prefix, []string{req.Component}, req.Values); err != nil {
		return "", err
	}
	fileName := "job-" + req.Component + ".yaml"
	if _, err := r.projects.save(req.Project, file, fileName, req.Values, []string{req.Component}, false); err != nil {
		return "", err
	}
	r.secrets.addValues(name, req.Values)
	release, err := r.images.ensure(ctx, file, []string{req.Component})
	if err != nil {
		return "", err
	}
	defer release()
	if err := r.address(ctx, name, file.networks, nil); err != nil {
		return "", err
	}
	if err := r.freshReport(ctx, name, req.Component, file); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	// Docker may still start a container after its client was killed, so a cancelled
	// run waits here and is stopped once it is known.
	out, err := r.composeRun(limit, name, fileName, environ(req.Values),
		"run", "--detach", "--no-deps", "--no-TTY",
		"--name", name+"-"+req.Component+"-"+req.RunID,
		"--label", labelRun+"="+req.RunID, "--label", labelHelper+"=",
		"--label", labelRevision+"="+strconv.Itoa(req.Project.Revision),
		"--label", labelTimeout+"="+strconv.Itoa(max(1, int(req.Timeout.D().Seconds()))),
		req.Component)
	if err != nil {
		failure := r.composeError(name, req.Component, err, "the job "+req.Component+" could not be started")
		// Compose can fail after Docker has started the container.
		for {
			id, err := r.startedRun(r.ctx, req)
			if err == nil && id == "" {
				return "", failure
			}
			if err == nil {
				slog.Warn("the job runs although its start reported an error", "run", req.RunID, "error", failure)
				return id, nil
			}
			slog.Warn("it is not known yet whether the job runs", "run", req.RunID, "error", err)
			if !pause(r.ctx, dockerRetry) {
				return "", r.ctx.Err()
			}
		}
	}
	slog.Info("job started", "env", req.Project.Env, "revision", req.Project.Revision, "job", req.Component, "run", req.RunID)
	return lastLine(out), nil
}

// startedRun returns the ID of the run's container if it was ever started.
func (r *runner) startedRun(ctx context.Context, req core.JobRequest) (string, error) {
	list, err := r.ownContainers(ctx, labelRun+"="+req.RunID, labelProject+"="+req.Project.Name)
	if err != nil {
		return "", err
	}
	for _, c := range list {
		if c.job() && !c.State.StartedAt.IsZero() {
			return c.ID, nil
		}
	}
	return "", nil
}

func pause(ctx context.Context, d time.Duration) bool {
	select {
	case <-time.After(d):
		return true
	case <-ctx.Done():
		return false
	}
}

// freshReport creates an empty volume for the job's report that any user may
// write to. A new volume belongs to root, and a job may run as someone else.
// Copying into a container that never starts sets the mode without running
// anything and without more rights for the job.
func (r *runner) freshReport(ctx context.Context, project, component string, file composeFile) error {
	service := file.services[component]
	if service.report == "" {
		return nil
	}
	fail := func(err error) error {
		e := core.Wrap(core.ReasonApplyFailed, err, "prepare the report directory of %s", component)
		e.Component = component
		return e
	}
	volume, helper := project+"_"+service.report, project+"-"+component+"-report"
	for _, old := range [][]string{{"rm", "--force", "--volumes", helper}, {"volume", "rm", volume}} { // left by a crash
		if _, err := output(ctx, r.docker, old...); err != nil && !missing(err) {
			return fail(err)
		}
	}
	labels := func(more ...string) (args []string) {
		for _, l := range append(more, labelProject+"="+project, labelPrefix+"="+r.opts.Prefix) {
			args = append(args, "--label", l)
		}
		return args
	}
	if _, err := output(ctx, r.docker, slices.Concat([]string{"volume", "create"}, labels(labelVolume+"="+service.report), []string{volume})...); err != nil {
		return fail(err)
	}
	_, err := output(ctx, r.docker, slices.Concat([]string{"create", "--name", helper, "--pull", "never", "--network", "none", "--volume", volume + ":" + core.ReportDir},
		labels(labelHost+"="+string(r.opts.HostID), labelOneoff+"=True", labelHelper+"=true", labelRun+"="), []string{service.image, "none"})...)
	if err != nil {
		return fail(err)
	}
	var dir bytes.Buffer
	t := tar.NewWriter(&dir)
	if err := errors.Join(t.WriteHeader(&tar.Header{Name: path.Base(core.ReportDir) + "/", Mode: 0o1777, ModTime: time.Now(), Typeflag: tar.TypeDir}), t.Close()); err != nil {
		return fail(err)
	}
	err = r.docker.Run(ctx, Command{Args: []string{"cp", "-", helper + ":" + path.Dir(core.ReportDir)}, Stdin: &dir})
	if _, rerr := output(context.WithoutCancel(ctx), r.docker, "rm", "--force", "--volumes", helper); err == nil && rerr != nil {
		err = rerr
	}
	if err != nil {
		return fail(err)
	}
	return nil
}

func lastLine(s string) string { return s[strings.LastIndexByte(s, '\n')+1:] }

func atoi(s string) int { n, _ := strconv.Atoi(s); return n }

// supervise waits for a job container, reads its log and report, stores the
// result, and only then removes the container: a crash in between repeats the
// reading, not the job. It gives up only when the container is gone or the
// runner stops.
func (r *runner) supervise(ctx context.Context, j *job, run, id string) (core.JobResult, error) {
	var res core.JobResult
	var c container
	var deadline time.Time
	for tracked := false; ; {
		list, err := inspect[container](ctx, r.docker, "container", id)
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		if err == nil && len(list) == 0 {
			return res, core.Errorf(core.ReasonApplyFailed, "the container of run %s was removed while it ran", run)
		}
		if err == nil {
			c = list[0]
			deadline = c.State.StartedAt.Add(time.Duration(atoi(c.label(labelTimeout))) * time.Second)
			if !tracked {
				tracked = true
				if _, err := r.capture.Track(r.ctx, c, r.revisionOf(c)); err != nil {
					slog.Warn("the log of a job cannot be stored", "instance", c.short(), "error", err)
				}
			}
			if !c.active() {
				break
			}
			if j.ctx.Err() != nil {
				res.Cancelled = true
				_, err = output(ctx, r.docker, "stop", "-t", "0", id) // nobody reads its last words
			} else if left := time.Until(deadline); left > 0 {
				waitCtx, cancel := context.WithTimeout(j.ctx, left)
				_, err = output(waitCtx, r.docker, "wait", id)
				cancel()
				if j.ctx.Err() != nil {
					continue
				}
			} else {
				res.TimedOut = true
				_, err = output(ctx, r.docker, "stop", "-t", "10", id)
			}
		}
		if err != nil && !errors.Is(err, context.DeadlineExceeded) && !missing(err) {
			slog.Warn("watching a job failed for now", "run", run, "error", err)
			pause(ctx, dockerRetry)
		}
	}
	res.StartedAt, res.FinishedAt, res.ExitCode, res.Instance = c.State.StartedAt, c.State.FinishedAt, c.State.ExitCode, c.short()
	// An earlier watch may have stopped it.
	res.TimedOut = res.TimedOut || !res.FinishedAt.Before(deadline)
	if err := r.capture.Finish(ctx, c, r.revisionOf(c)); err != nil {
		slog.Warn("a job log could not be read to its end", "instance", c.short(), "error", err)
	}
	var err error
	if res.ReportName, res.Report, err = r.jobReport(ctx, c); err != nil {
		slog.Warn("job report not read", "instance", c.short(), "error", err)
		res.ReportName, res.Report = notKept, []byte("The report was not kept: it could not be read from the job's container.\n")
	}
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	if err := r.jobs.store(c.runKey(), res); err != nil {
		// Without the container a repeated call would start the job again.
		slog.Error("job result not stored; its container is kept", "run", run, "error", err)
		return res, nil
	}
	if _, err := output(ctx, r.docker, "rm", "--force", "--volumes", c.ID); err != nil && !missing(err) {
		slog.Warn("job container not removed", "instance", c.short(), "error", err)
	}
	r.capture.End(c.ID, c.State.FinishedAt)
	for _, m := range c.Mounts {
		if m.Destination == core.ReportDir && m.Type == "volume" {
			if _, err := output(ctx, r.docker, "volume", "rm", m.Name); err != nil && !missing(err) {
				slog.Warn("report volume not removed", "volume", m.Name, "error", err)
			}
		}
	}
	return res, nil
}

// reportNameRE is what a job may call its report: the name is shown to people and agents.
var reportNameRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)

// notKept is the name of the text that takes the place of a report.
const notKept = "report-not-kept.txt"

// jobReport reads what the job left in its report directory: one file as it
// is, several as a tar archive. In place of one that is too large it returns a
// text that says so.
func (r *runner) jobReport(ctx context.Context, c container) (name string, content []byte, err error) {
	if !slices.ContainsFunc(c.Mounts, func(m struct{ Type, Name, Destination string }) bool { return m.Destination == core.ReportDir }) {
		return "", nil, nil
	}
	pr, pw := io.Pipe()
	defer pr.Close()
	done := make(chan error, 1)
	copyCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		err := r.docker.Run(copyCtx, Command{Args: []string{"cp", c.ID + ":" + core.ReportDir, "-"}, Stdout: pw})
		pw.CloseWithError(err)
		done <- err
	}()
	tooLarge := func() (string, []byte, error) {
		return notKept, fmt.Appendf(nil, "The report was not kept: it is larger than %d bytes. Several files count as the tar archive they are sent in.\n", maxReport), nil
	}
	var first []byte // the only file, unless there are more
	files := 0
	var archive bytes.Buffer
	out := tar.NewWriter(&archive)
	for t := tar.NewReader(pr); ; {
		h, err := t.Next()
		if err == io.EOF {
			break
		} else if err != nil {
			return "", nil, err
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		body, err := io.ReadAll(io.LimitReader(t, maxReport+1))
		if err != nil {
			return "", nil, err
		}
		if len(body) > maxReport {
			return tooLarge()
		}
		body = []byte(r.secrets.redact(c.label(labelProject), string(body)))
		_, inner, _ := strings.Cut(path.Clean(h.Name), "/") // docker puts the directory's name in front
		if files++; files == 1 {
			name, first = "report", body
			if base := path.Base(inner); reportNameRE.MatchString(base) {
				name = base
			}
		}
		if err := out.WriteHeader(&tar.Header{Name: inner, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			return "", nil, err
		}
		if _, err := out.Write(body); err != nil {
			return "", nil, err
		}
		if files > 1 && archive.Len() > maxReport {
			return tooLarge()
		}
	}
	pr.Close()
	<-done
	if files < 2 {
		return name, first, nil
	}
	if err := out.Close(); err != nil {
		return "", nil, err
	}
	if archive.Len() > maxReport {
		return tooLarge()
	}
	return "report.tar", archive.Bytes(), nil
}

// resumeJobs takes over the runs that nobody watches: those an earlier process
// started, so that their timeout holds and their result is there when control
// asks again, and those whose result could not be stored.
func (r *runner) resumeJobs(list []container) {
	for _, c := range list {
		if c.job() && !c.State.StartedAt.IsZero() {
			r.resume(c)
		}
	}
}

// resume watches a job container, unless someone does already.
func (r *runner) resume(c container) *job {
	run := c.label(labelRun)
	j, fresh := r.jobs.start(r.ctx, c.runKey())
	if fresh {
		if res, ok := r.jobs.finished(c.runKey()); ok && res.Cancelled {
			j.cancel() // the runner ended while it cancelled the run
		}
		r.wg.Go(func() {
			release, err := r.locks.acquire(r.ctx, jobLock(c.label(labelProject), c.label(labelService)))
			var res core.JobResult
			if err == nil {
				defer release()
				res, err = r.supervise(r.ctx, j, run, c.ID)
			}
			r.jobs.finish(c.runKey(), j, res, err)
		})
	}
	return j
}
