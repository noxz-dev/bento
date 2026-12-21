package runner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"bento/internal/core"
)

const (
	composeName   = "compose.yaml"
	reloadTimeout = 30 * time.Second
	precheckLimit = 2 * time.Minute
)

// Apply makes the containers equal to the project and changes only what differs.
func (r *runner) Apply(ctx context.Context, req core.ApplyRequest) (core.ApplyResult, error) {
	return locked(ctx, r, req.Project.Name, func(ctx context.Context) (core.ApplyResult, error) {
		log := slog.With("env", req.Project.Env, "revision", req.Project.Revision)
		start := time.Now()
		res, err := r.apply(ctx, req)
		if err != nil {
			log.Warn("apply failed", "error", err)
			return res, err
		}
		log.Info("applied", "recreated", res.Recreated, "took", time.Since(start).Round(time.Millisecond))
		return res, r.refresh(ctx)
	})
}

func (r *runner) apply(ctx context.Context, req core.ApplyRequest) (core.ApplyResult, error) {
	var res core.ApplyResult
	name := req.Project.Name
	file, err := parseCompose(req.Project.Compose)
	if err != nil {
		return res, err
	}
	services := req.Services
	if len(services) == 0 {
		services = file.running()
	}
	if err := file.check(r.opts.Prefix, services, req.Values); err != nil {
		return res, err
	}
	rec, err := r.projects.save(req.Project, file, composeName, req.Values, req.Services, true)
	if err != nil {
		return res, err
	}
	r.secrets.addValues(name, req.Values)
	release, err := r.images.ensure(ctx, file, services)
	if err != nil {
		return res, err
	}
	defer release()

	env := environ(req.Values)
	before, err := r.projectContainers(ctx, name)
	if err != nil {
		return res, err
	}
	changed, err := r.changed(ctx, name, env, file, services, before)
	if err != nil {
		return res, err
	}
	for _, s := range req.Recreate {
		if slices.Contains(services, s) {
			changed[s] = true
		}
	}

	// A service with a precheck, such as nginx, needs the names of the others, so it comes last.
	var first, last []string
	for _, s := range services {
		if len(rec.Services[s].Precheck) > 0 && changed[s] {
			last = append(last, s)
		} else {
			first = append(first, s)
		}
	}
	for _, group := range [][]string{first, last} {
		if len(group) == 0 {
			continue
		}
		for _, s := range group {
			if changed[s] && len(rec.Services[s].Precheck) > 0 {
				if err := r.precheck(ctx, rec, s, env); err != nil {
					return res, err
				}
			}
		}
		if err := r.replace(ctx, rec, group, changed, req.Recreate, before, env); err != nil {
			return res, err
		}
	}

	if len(req.Services) == 0 {
		var left []container
		for _, c := range before {
			if _, wanted := file.services[c.label(labelService)]; !wanted {
				left = append(left, c)
			}
		}
		if err := r.discard(ctx, left); err != nil {
			return res, err
		}
	}

	after, err := r.projectContainers(ctx, name)
	if err != nil {
		return res, err
	}
	old := map[string]bool{}
	for _, c := range before {
		old[c.ID] = true
	}
	for _, c := range after {
		if s := c.label(labelService); !old[c.ID] && !slices.Contains(res.Recreated, s) {
			res.Recreated = append(res.Recreated, s)
		}
		if _, err := r.capture.Track(r.ctx, c, rec.Revision); err != nil {
			return res, err
		}
	}
	slices.Sort(res.Recreated)
	return res, r.reload(ctx, rec, after, res.Recreated)
}

// projectContainers lists a project's service containers, without job runs.
func (r *runner) projectContainers(ctx context.Context, name string) ([]container, error) {
	return containers(ctx, r.docker, labelProject+"="+name, labelOneoff+"=False")
}

// changed predicts which services Compose will replace or create, with the
// rule Compose uses: the hash of the configuration and the image's ID. Their
// old containers are stopped and read to the end first.
func (r *runner) changed(ctx context.Context, name string, env []string, file composeFile, services []string, have []container) (map[string]bool, error) {
	var out strings.Builder
	err := r.docker.Run(ctx, Command{Args: r.projects.compose(name, composeName, "config", "--hash", "*"), Env: env, Stdout: &out})
	if err != nil {
		return nil, r.composeError(name, "", err, "the compose file is not valid")
	}
	hashes := map[string]string{}
	for line := range strings.Lines(out.String()) {
		if f := strings.Fields(line); len(f) == 2 {
			hashes[f[0]] = f[1]
		}
	}
	changed := map[string]bool{}
	for _, s := range services {
		id, err := output(ctx, r.docker, "image", "inspect", "--format", "{{.Id}}", file.services[s].image)
		if err != nil {
			return nil, core.Wrap(core.ReasonApplyFailed, err, "read the image of %s", s)
		}
		i := slices.IndexFunc(have, func(c container) bool { return c.label(labelService) == s })
		changed[s] = i < 0 || have[i].label(labelHash) != hashes[s] || have[i].label(labelImage) != id
	}
	return changed, nil
}

// replace brings one group of services up. Containers that will go are
// stopped and their logs read to the end before Compose may delete them.
func (r *runner) replace(ctx context.Context, rec record, group []string, changed map[string]bool, recreate []string, have []container, env []string) error {
	var stopped []container
	var forced []string
	for _, c := range have {
		s := c.label(labelService)
		if !slices.Contains(group, s) || !changed[s] {
			continue
		}
		stopped = append(stopped, c)
		if slices.Contains(recreate, s) {
			forced = append(forced, c.ID)
		}
	}
	if err := r.stopAndDrain(ctx, stopped); err != nil {
		return err
	}
	if len(forced) > 0 {
		if _, err := output(ctx, r.docker, append([]string{"rm", "--force"}, forced...)...); err != nil && !missing(err) {
			return r.composeError(rec.Name, "", err, "remove containers")
		}
	}
	args := append([]string{"up", "--detach", "--no-deps", "--no-build", "--pull", "never"}, group...)
	if _, err := r.composeRun(ctx, rec.Name, composeName, env, args...); err != nil {
		// The old containers that still exist are the last ones that worked.
		for _, c := range stopped {
			if _, err := output(ctx, r.docker, "start", c.ID); err != nil && !missing(err) {
				slog.Warn("could not start the previous container", "env", rec.Env, "container", c.short(), "error", err)
			}
		}
		return r.composeError(rec.Name, "", err, "docker compose up failed")
	}
	at := time.Now()
	for _, c := range stopped {
		r.capture.End(c.ID, at)
	}
	return nil
}

func (r *runner) composeRun(ctx context.Context, project, file string, env []string, args ...string) (string, error) {
	var out strings.Builder
	err := r.docker.Run(ctx, Command{Args: r.projects.compose(project, file, args...), Env: env, Stdout: &out})
	return strings.TrimSpace(out.String()), err
}

// composeError keeps what docker said, without progress lines and secrets.
func (r *runner) composeError(project, component string, err error, what string) error {
	text := err.Error()
	if e, ok := isExit(err); ok {
		var keep []string
		for line := range strings.Lines(e.Stderr) {
			t := strings.TrimSpace(line)
			f := strings.Fields(t)
			if len(f) >= 3 && slices.Contains([]string{"Container", "Network", "Volume", "Image"}, f[0]) && !strings.Contains(t, "Error") {
				continue
			}
			if t != "" {
				keep = append(keep, t)
			}
		}
		if len(keep) > 0 {
			text = strings.Join(keep[max(0, len(keep)-20):], "\n")
		}
	} else if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return core.Wrap(core.ReasonApplyFailed, err, "%s", what)
	}
	e := core.Errorf(core.ReasonApplyFailed, "%s: %s", what, r.secrets.redact(project, text))
	e.Component = component
	return e
}

func (r *runner) revisionOf(c container) int {
	rec, _ := r.projects.get(c.label(labelProject))
	if n := atoi(c.label(labelRevision)); n > 0 {
		return n
	}
	return rec.Revision
}

// stopAndDrain stops containers and reads their logs to the end. A log that
// cannot be read must not block an update, so that is only a warning.
func (r *runner) stopAndDrain(ctx context.Context, list []container, stopArgs ...string) error {
	if len(list) == 0 {
		return nil
	}
	args := append([]string{"stop"}, stopArgs...)
	for _, c := range list {
		args = append(args, c.ID)
	}
	if _, err := output(ctx, r.docker, args...); err != nil && !missing(err) {
		return core.Wrap(core.ReasonApplyFailed, err, "stop containers")
	}
	var g errgroup.Group
	g.SetLimit(8)
	for _, c := range list {
		if c.State.StartedAt.IsZero() {
			continue
		}
		g.Go(func() error {
			if err := r.capture.Finish(ctx, c, r.revisionOf(c)); err != nil && !missing(err) {
				slog.Warn("a log could not be read to its end", "instance", c.short(), "error", err)
			}
			return nil
		})
	}
	return g.Wait()
}

func (r *runner) discard(ctx context.Context, list []container, stopArgs ...string) error {
	if len(list) == 0 {
		return nil
	}
	if err := r.stopAndDrain(ctx, list, stopArgs...); err != nil {
		return err
	}
	args := []string{"rm", "--force", "--volumes"} // anonymous volumes only
	for _, c := range list {
		args = append(args, c.ID)
	}
	if _, err := output(ctx, r.docker, args...); err != nil && !missing(err) {
		return core.Wrap(core.ReasonApplyFailed, err, "remove containers")
	}
	for _, c := range list {
		r.capture.End(c.ID, time.Now())
	}
	return nil
}

// precheck runs the service's own test in a throwaway container, so a broken
// configuration never replaces a working one.
func (r *runner) precheck(ctx context.Context, rec record, service string, env []string) error {
	ctx, cancel := context.WithTimeout(ctx, precheckLimit)
	defer cancel()
	container := rec.Name + "-" + service + "-precheck"
	if _, err := output(ctx, r.docker, "rm", "--force", container); err != nil && !missing(err) { // left by a crash
		return core.Wrap(core.ReasonApplyFailed, err, "remove the previous check")
	}
	args := []string{"run", "--rm", "--no-deps", "--no-TTY", "--label", labelPrecheck + "=true", "--name", container, service}
	args = append(args, rec.Services[service].Precheck...)
	if _, err := r.composeRun(ctx, rec.Name, composeName, env, args...); err != nil {
		return r.composeError(rec.Name, service, err, fmt.Sprintf("the check of %s failed; the running one was kept", service))
	}
	return nil
}

// reload tells services that depend on a replaced one, and were not replaced
// themselves, to look it up again.
func (r *runner) reload(ctx context.Context, rec record, list []container, recreated []string) error {
	for _, service := range slices.Sorted(maps.Keys(rec.Services)) {
		s := rec.Services[service]
		behind := slices.ContainsFunc(s.ReloadAfter, func(n string) bool { return slices.Contains(recreated, n) })
		if len(s.Reload) == 0 || !behind || slices.Contains(recreated, service) {
			continue
		}
		i := slices.IndexFunc(list, func(c container) bool { return c.label(labelService) == service && c.State.Running })
		if i < 0 {
			continue
		}
		ctx, cancel := context.WithTimeout(ctx, reloadTimeout)
		_, err := output(ctx, r.docker, append([]string{"exec", list[i].ID}, s.Reload...)...)
		cancel()
		if err != nil {
			return r.composeError(rec.Name, service, err, "reload "+service)
		}
	}
	return nil
}

// Stop stops a project's containers and keeps them, with networks and volumes.
func (r *runner) Stop(ctx context.Context, project string) error {
	_, err := locked(ctx, r, project, func(ctx context.Context) (struct{}, error) {
		list, err := containers(ctx, r.docker, labelProject+"="+project, labelPrefix+"="+r.opts.Prefix)
		if err != nil {
			return struct{}{}, err
		}
		if err := r.stopAndDrain(ctx, list); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, r.refresh(ctx)
	})
	return err
}

// Remove deletes everything of a project. It finds it by Compose's labels, so
// it also works when the project's directory is lost.
func (r *runner) Remove(ctx context.Context, project string) error {
	_, err := locked(ctx, r, project, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, r.remove(ctx, project)
	})
	return err
}

func (r *runner) remove(ctx context.Context, project string) error {
	list, err := containers(ctx, r.docker, labelProject+"="+project)
	if err != nil {
		return err
	}
	for _, c := range list {
		if c.label(labelPrefix) != r.opts.Prefix {
			return core.Errorf(core.ReasonConflict, "project %s has container %s, which this installation did not create; nothing was removed", project, c.Name)
		}
	}
	if err := r.discard(ctx, list, "-t", "5"); err != nil {
		return err
	}
	for _, kind := range []string{"network", "volume"} {
		ids, err := output(ctx, r.docker, kind, "ls", "--quiet", "--filter", "label="+labelProject+"="+project)
		if err != nil {
			return core.Wrap(core.ReasonApplyFailed, err, "list %ss", kind)
		}
		if ids == "" {
			continue
		}
		if _, err := output(ctx, r.docker, append([]string{kind, "rm"}, strings.Fields(ids)...)...); err != nil && !missing(err) {
			return core.Wrap(core.ReasonApplyFailed, err, "remove %ss of %s", kind, project)
		}
	}
	if err := r.projects.remove(project); err != nil {
		return err
	}
	slog.Info("project removed", "project", project, "containers", len(list))
	return r.refresh(ctx)
}
