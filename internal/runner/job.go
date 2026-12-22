package runner

import (
	"archive/tar"
	"bytes"
	"cmp"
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
	"unicode/utf8"

	"bento/internal/core"
)

const (
	reportDir         = "/bento/report"
	maxReport         = 4 << 20
	resultKeep        = 24 * time.Hour
	defaultJobTimeout = 30 * time.Minute
)

var runIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// jobs keeps the runs that are in progress and the results of finished ones.
type jobs struct {
	dir string

	mu     sync.Mutex
	active map[string]*job
}

type job struct {
	done   chan struct{}
	result core.JobResult
	err    error
}

func (j *jobs) open() error { return os.MkdirAll(j.dir, 0o700) }

func (j *jobs) path(run string) string { return filepath.Join(j.dir, run+".json") }

func (j *jobs) finished(run string) (core.JobResult, bool) {
	var res core.JobResult
	raw, err := os.ReadFile(j.path(run))
	return res, err == nil && json.Unmarshal(raw, &res) == nil
}

func (j *jobs) get(run string) *job {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.active[run]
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
	if res, ok := r.jobs.finished(req.RunID); ok {
		return res, nil
	}
	if j := r.jobs.get(req.RunID); j != nil {
		return j.wait(ctx)
	}
	// Two runs of one job would share the volume for reports.
	releaseJob, err := r.locks.acquire(ctx, jobLock(req.Project.Name, req.Component))
	if err != nil {
		return core.JobResult{}, err
	}
	if res, ok := r.jobs.finished(req.RunID); ok {
		releaseJob()
		return res, nil
	}
	releaseProject, err := r.lockProject(ctx, req.Project.Name)
	if err != nil {
		releaseJob()
		return core.JobResult{}, err
	}
	// From here on the run belongs to the runner, not to this call.
	j := r.jobs.start(req.RunID)
	r.wg.Go(func() {
		defer releaseJob()
		c, err := r.launch(r.ctx, req)
		releaseProject()
		var res core.JobResult
		if err == nil {
			res, err = r.supervise(r.ctx, req.RunID, c)
		}
		r.jobs.finish(req.RunID, j, res, err)
	})
	return j.wait(ctx)
}

func jobLock(project, component string) string { return "job/" + project + "/" + component }

func (j *jobs) start(run string) *job {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.active == nil {
		j.active = map[string]*job{}
	}
	running := &job{done: make(chan struct{})}
	j.active[run] = running
	return running
}

func (j *jobs) store(run string, res core.JobResult) error {
	raw, err := json.Marshal(res)
	if err != nil {
		return err
	}
	return writeFile(j.path(run), raw)
}

// finish answers everyone who waits. An error is not stored anywhere, so
// repeating the call tries again.
func (j *jobs) finish(run string, running *job, res core.JobResult, err error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	running.result, running.err = res, err
	close(running.done)
	delete(j.active, run)
}

func (j *job) wait(ctx context.Context) (core.JobResult, error) {
	select {
	case <-j.done:
		return j.result, j.err
	case <-ctx.Done():
		return core.JobResult{}, ctx.Err()
	}
}

// launch creates the job's container, or finds the one an earlier process created.
func (r *runner) launch(ctx context.Context, req core.JobRequest) (container, error) {
	ctx, cancel := context.WithTimeout(ctx, workLimit)
	defer cancel()
	name := req.Project.Name
	existing, err := containers(ctx, r.docker, labelRun+"="+req.RunID, labelProject+"="+name)
	if err != nil {
		return container{}, err
	}
	for _, c := range existing {
		if !c.State.StartedAt.IsZero() {
			return c, nil
		}
	}
	if err := r.discard(ctx, existing); err != nil {
		return container{}, err
	}
	file, err := parseCompose(req.Project.Compose)
	if err != nil {
		return container{}, err
	}
	if err := file.check(r.opts.Prefix, []string{req.Component}, req.Values); err != nil {
		return container{}, err
	}
	fileName := "job-" + req.Component + ".yaml"
	if _, err := r.projects.save(req.Project, file, fileName, req.Values, []string{req.Component}, false); err != nil {
		return container{}, err
	}
	r.secrets.addValues(name, req.Values)
	release, err := r.images.ensure(ctx, file, []string{req.Component})
	if err != nil {
		return container{}, err
	}
	defer release()
	if err := r.address(ctx, name, file.networks, nil); err != nil {
		return container{}, err
	}
	if err := r.freshReport(ctx, name, req.Component, file); err != nil {
		return container{}, err
	}
	timeout := cmp.Or(req.Timeout.D(), defaultJobTimeout)
	id, err := r.composeRun(ctx, name, fileName, environ(req.Values),
		"run", "--detach", "--no-deps", "--no-TTY",
		"--name", name+"-"+req.Component+"-"+req.RunID,
		"--label", labelRun+"="+req.RunID,
		"--label", labelRevision+"="+strconv.Itoa(req.Project.Revision),
		"--label", labelTimeout+"="+strconv.Itoa(max(1, int(timeout.Seconds()))),
		req.Component)
	if err != nil {
		return container{}, r.composeError(name, req.Component, err, "the job "+req.Component+" could not be started")
	}
	list, err := inspect(ctx, r.docker, lastLine(id))
	if err != nil {
		return container{}, err
	}
	if len(list) == 0 {
		return container{}, core.Errorf(core.ReasonApplyFailed, "the container of job %s disappeared", req.Component)
	}
	slog.Info("job started", "env", req.Project.Env, "revision", req.Project.Revision, "job", req.Component, "run", req.RunID)
	_, err = r.capture.Track(r.ctx, list[0], req.Project.Revision)
	return list[0], err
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
	_, err := output(ctx, r.docker, slices.Concat([]string{"create", "--name", helper, "--pull", "never", "--network", "none", "--volume", volume + ":" + reportDir},
		labels(labelHost+"="+string(r.opts.HostID), labelOneoff+"=True", labelHelper+"=true"), []string{service.image, "none"})...)
	if err != nil {
		return fail(err)
	}
	var dir bytes.Buffer
	t := tar.NewWriter(&dir)
	if err := errors.Join(t.WriteHeader(&tar.Header{Name: path.Base(reportDir) + "/", Mode: 0o1777, ModTime: time.Now(), Typeflag: tar.TypeDir}), t.Close()); err != nil {
		return fail(err)
	}
	err = r.docker.Run(ctx, Command{Args: []string{"cp", "-", helper + ":" + path.Dir(reportDir)}, Stdin: &dir})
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
// reading, not the job.
func (r *runner) supervise(ctx context.Context, run string, c container) (core.JobResult, error) {
	res := core.JobResult{StartedAt: c.State.StartedAt, Instance: c.short()}
	deadline := c.State.StartedAt.Add(time.Duration(atoi(c.label(labelTimeout))) * time.Second)
	for {
		list, err := inspect(ctx, r.docker, c.ID)
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		if err == nil && len(list) == 0 {
			return res, core.Errorf(core.ReasonApplyFailed, "the container of job %s was removed while it ran", c.component())
		}
		if err == nil && !list[0].active() {
			c = list[0]
			break
		}
		if left := time.Until(deadline); left > 0 {
			waitCtx, cancel := context.WithTimeout(ctx, left)
			_, err = output(waitCtx, r.docker, "wait", c.ID)
			cancel()
		} else {
			res.TimedOut = true
			_, err = output(ctx, r.docker, "stop", "-t", "10", c.ID)
		}
		if err != nil && !errors.Is(err, context.DeadlineExceeded) && !missing(err) {
			slog.Warn("waiting for a job failed", "instance", c.short(), "error", err)
			select {
			case <-time.After(2 * time.Second):
			case <-ctx.Done():
			}
		}
	}
	res.ExitCode, res.FinishedAt = c.State.ExitCode, c.State.FinishedAt
	if err := r.capture.Finish(ctx, c, r.revisionOf(c)); err != nil {
		slog.Warn("a job log could not be read to its end", "instance", c.short(), "error", err)
	}
	var err error
	if res.ReportName, res.Report, err = r.jobReport(ctx, c); err != nil {
		slog.Warn("job report not read", "instance", c.short(), "error", err)
	}
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	if err := r.jobs.store(run, res); err != nil {
		slog.Error("job result not stored", "run", run, "error", err)
	}
	if _, err := output(ctx, r.docker, "rm", "--force", "--volumes", c.ID); err != nil && !missing(err) {
		slog.Warn("job container not removed", "instance", c.short(), "error", err)
	}
	r.capture.End(c.ID, c.State.FinishedAt)
	for _, m := range c.Mounts {
		if m.Destination == reportDir && m.Type == "volume" {
			if _, err := output(ctx, r.docker, "volume", "rm", m.Name); err != nil && !missing(err) {
				slog.Warn("report volume not removed", "volume", m.Name, "error", err)
			}
		}
	}
	return res, nil
}

// jobReport reads what the job left in its report directory: one file as it
// is, several as a tar archive.
func (r *runner) jobReport(ctx context.Context, c container) (name string, content []byte, err error) {
	if !slices.ContainsFunc(c.Mounts, func(m struct{ Type, Name, Destination string }) bool { return m.Destination == reportDir }) {
		return "", nil, nil
	}
	pr, pw := io.Pipe()
	defer pr.Close()
	done := make(chan error, 1)
	copyCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		err := r.docker.Run(copyCtx, Command{Args: []string{"cp", c.ID + ":" + reportDir, "-"}, Stdout: pw})
		pw.CloseWithError(err)
		done <- err
	}()
	type file struct {
		name string
		body []byte
	}
	var files []file
	total := 0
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
		if total += len(body); total > maxReport {
			return "", nil, fmt.Errorf("the report is larger than %d bytes", maxReport)
		}
		if utf8.Valid(body) {
			body = []byte(r.secrets.redact(c.label(labelProject), string(body)))
		}
		_, inner, _ := strings.Cut(path.Clean(h.Name), "/") // docker puts the directory's name in front
		files = append(files, file{inner, body})
	}
	pr.Close()
	<-done
	switch len(files) {
	case 0:
		return "", nil, nil
	case 1:
		return path.Base(files[0].name), files[0].body, nil
	}
	var buf bytes.Buffer
	t := tar.NewWriter(&buf)
	for _, f := range files {
		if err := t.WriteHeader(&tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.body)), Typeflag: tar.TypeReg}); err != nil {
			return "", nil, err
		}
		if _, err := t.Write(f.body); err != nil {
			return "", nil, err
		}
	}
	if err := t.Close(); err != nil {
		return "", nil, err
	}
	return "report.tar", buf.Bytes(), nil
}

// resumeJobs takes over the runs an earlier process started, so that their
// timeout holds and their result is there when control asks again.
func (r *runner) resumeJobs(ctx context.Context, list []container) {
	for _, c := range list {
		run := c.label(labelRun)
		if !runIDRE.MatchString(run) || c.State.StartedAt.IsZero() {
			continue
		}
		j := r.jobs.start(run)
		r.wg.Go(func() {
			release, err := r.locks.acquire(ctx, jobLock(c.label(labelProject), c.label(labelService)))
			var res core.JobResult
			if err == nil {
				defer release()
				res, err = r.supervise(ctx, run, c)
			}
			r.jobs.finish(run, j, res, err)
		})
	}
}
