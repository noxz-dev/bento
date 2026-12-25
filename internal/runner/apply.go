package runner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"bento/internal/core"
)

const (
	composeName   = "compose.yaml"
	reloadTimeout = 30 * time.Second
	// reloadPatience is how long a failing reload is repeated.
	reloadPatience = 5 * time.Second
	precheckLimit  = 2 * time.Minute
	restartLimit   = 30 * time.Second // systemd gives a runner that stops a minute
)

// Apply makes the containers equal to the project and changes only what differs.
func (r *runner) Apply(ctx context.Context, req core.ApplyRequest) (core.ApplyResult, error) {
	return locked(ctx, r, req.Project.Name, func(ctx context.Context) (core.ApplyResult, error) {
		log := slog.With("env", req.Project.Env, "revision", req.Project.Revision)
		start := time.Now()
		res, err := r.apply(ctx, req)
		if err != nil {
			log.Warn("apply failed", "error", err)
			r.notice() // the revision may have risen all the same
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
	before, err := r.takeOver(ctx, name)
	if err != nil {
		return res, err
	}
	if err := r.address(ctx, name, file.networks, nil); err != nil {
		return res, err
	}
	env := environ(req.Values)
	changed, err := r.changed(ctx, name, env, file, services, before)
	if err != nil {
		return res, err
	}
	recreate := slices.Clone(req.Recreate)
	for i, s := range recreate {
		if behind := core.Sleeper(s); file.services[behind].labels[labelComponent] == s {
			recreate[i] = behind
		}
	}
	for _, c := range before {
		if s := c.label(labelService); slices.Contains(services, s) && c.broken(file.services[s].networks) {
			recreate = append(recreate, s)
		}
	}
	for _, s := range recreate {
		if slices.Contains(services, s) {
			changed[s] = true
		}
	}

	// Noted before anything is replaced: a repeated apply finds nothing to
	// replace, but still owes the reload.
	owed := slices.Concat(rec.Reload, rec.behind(func(s string) bool { return changed[s] }))
	if err := r.projects.setReload(name, owed); err != nil {
		return res, err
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
		if err := r.replace(ctx, rec, group, changed, recreate, before, env); err != nil {
			return res, err
		}
	}

	if len(req.Services) == 0 {
		var left []container
		for _, c := range before {
			if !slices.Contains(services, c.label(labelService)) {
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
	replaced := func(s string) bool { return slices.Contains(res.Recreated, s) }
	owed = slices.DeleteFunc(slices.Concat(owed, rec.behind(replaced)), replaced)
	slices.Sort(owed)
	if err := r.reload(ctx, rec, after, slices.Compact(owed)); err != nil {
		return res, err
	}
	return res, r.projects.setReload(name, nil)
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
func (r *runner) replace(ctx context.Context, rec record, group []string, changed map[string]bool, recreate []string, have []container, env []string) (err error) {
	// A request that wakes a service now waits until the group is up.
	release, err := r.still(ctx, rec.Name, group)
	if err != nil {
		return err
	}
	defer release()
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
	defer func() {
		if err != nil {
			r.startAgain(ctx, rec, stopped)
		}
	}()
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
		return r.composeError(rec.Name, "", err, "docker compose up failed")
	}
	at := time.Now()
	for _, c := range stopped {
		r.capture.End(c.ID, at)
	}
	for _, s := range group { // all of them run now
		if err := r.projects.markAwake(rec.Name, s, r.projects.mark(rec.Name, s)); err != nil {
			return err
		}
	}
	return nil
}

// startAgain brings back the old containers that still exist, which are the last
// ones that worked, also when the update failed because ctx ended.
func (r *runner) startAgain(ctx context.Context, rec record, list []container) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), restartLimit)
	defer cancel()
	for _, c := range list {
		// Docker may still be stopping it, and "start" would then do nothing.
		if _, err := output(ctx, r.docker, "restart", c.ID); err != nil && !missing(err) {
			slog.Warn("could not start the previous container", "env", rec.Env, "container", c.short(), "error", err)
		}
	}
}

// composeRun runs Compose, again with other subnets when Docker refuses one.
func (r *runner) composeRun(ctx context.Context, project, file string, env []string, args ...string) (string, error) {
	var refused []netip.Prefix
	for try := 0; ; try++ {
		out := &tailBuffer{max: 4 << 10} // a check can print without end
		err := r.docker.Run(ctx, Command{Args: r.projects.compose(project, file, args...), Env: env, Stdout: out})
		if try > 0 && nameTaken(err) && try < subnetTries {
			// Docker was still creating it when the refusal ended the run before.
			// By the next run Compose sees it.
			if !pause(ctx, 200*time.Millisecond) {
				return "", ctx.Err()
			}
			continue
		}
		if err == nil || !overlap(err) || try >= subnetTries {
			return strings.TrimSpace(out.b.String()), err
		}
		if again, rerr := r.readdress(ctx, project, err.Error(), &refused); rerr != nil {
			return "", rerr
		} else if !again {
			return "", err
		}
	}
}

// composeError keeps what docker said, without progress lines and secrets,
// apart from the runner's own words: a branch controls part of it.
func (r *runner) composeError(project, component string, err error, what string) error {
	fail := func(words, output string) error {
		e := core.Errorf(core.ReasonApplyFailed, "%s", words)
		e.Component, e.Output = component, r.secrets.redact(project, output)
		return e
	}
	if r.dockerDown() {
		// An outage, which control waits out, and not a fault of the project.
		return core.Errorf(core.ReasonRunnerUnavailable, "%s: Docker does not answer on this host", what)
	}
	if e, ok := errors.AsType[*ExitError](err); ok && e.Stderr != "" {
		text := e.Stderr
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
		return fail(what, text)
	} else if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return core.Wrap(core.ReasonApplyFailed, err, "%s", what)
	}
	return fail(what+": "+r.secrets.redact(project, err.Error()), "")
}

// dockerDown asks Docker itself, because a branch controls part of what a failed command printed.
func (r *runner) dockerDown() bool {
	ctx, cancel := context.WithTimeout(r.ctx, 10*time.Second)
	defer cancel()
	_, err := output(ctx, r.docker, "version", "--format", "{{.Server.Version}}")
	return err != nil && r.ctx.Err() == nil
}

func (r *runner) revisionOf(c container) int {
	rec, _ := r.projects.get(c.label(labelProject))
	if n := atoi(c.label(labelRevision)); c.job() && n > 0 {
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
	args := []string{"run", "--rm", "--no-deps", "--no-TTY", "--label", labelHelper + "=true", "--label", labelRun + "=", "--name", container, service}
	args = append(args, rec.Services[service].Precheck...)
	if _, err := r.composeRun(ctx, rec.Name, composeName, env, args...); err != nil {
		return r.composeError(rec.Name, service, err, fmt.Sprintf("the check of %s failed; the running one was kept", service))
	}
	return nil
}

// behind lists the services that have to look up a changed one again.
func (r record) behind(changed func(service string) bool) []string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(r.Services)) {
		if s := r.Services[name]; len(s.Reload) > 0 && !changed(name) && slices.ContainsFunc(s.ReloadAfter, changed) {
			out = append(out, name)
		}
	}
	return out
}

// reload tells the services to look up the ones they depend on again.
func (r *runner) reload(ctx context.Context, rec record, list []container, services []string) error {
	for _, service := range services {
		i := slices.IndexFunc(list, func(c container) bool { return c.label(labelService) == service && c.State.Running })
		if i < 0 {
			continue
		}
		if err := r.reloadOne(ctx, list[i], rec.Services[service].Reload); err != nil {
			return r.composeError(rec.Name, service, err, "reload "+service)
		}
	}
	return nil
}

// reloadOne repeats a reload that fails for a few seconds, because a process
// that has just started cannot take one yet: nginx has no pid file.
func (r *runner) reloadOne(ctx context.Context, c container, command []string) error {
	ctx, cancel := context.WithTimeout(ctx, reloadTimeout)
	defer cancel()
	for began := time.Now(); ; {
		err := r.docker.Run(ctx, Command{Args: append([]string{"exec", c.ID}, command...)})
		if err == nil {
			return nil
		}
		now, ierr := inspect[container](ctx, r.docker, "container", c.ID)
		if ierr == nil && (len(now) == 0 || !now[0].State.Running || !now[0].State.StartedAt.Equal(c.State.StartedAt)) {
			return nil // its next start, or the one just now, looks everything up
		}
		if time.Since(began) > reloadPatience {
			return err
		}
		if !pause(ctx, 200*time.Millisecond) {
			return err
		}
	}
}

// Stop stops a project's containers and keeps them, with networks and volumes.
func (r *runner) Stop(ctx context.Context, project string) error {
	_, err := locked(ctx, r, project, func(ctx context.Context) (struct{}, error) {
		rec, _ := r.projects.get(project)
		release, err := r.still(ctx, project, slices.Collect(maps.Keys(rec.Services)))
		if err != nil {
			return struct{}{}, err
		}
		defer release()
		list, err := r.ownContainers(ctx, labelProject+"="+project)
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

// Remove deletes everything of a project that this runner applied. It finds it
// by its labels, so it also works when the project's directory is lost. What
// another runner on the same daemon applied stays.
func (r *runner) Remove(ctx context.Context, project string) error {
	_, err := locked(ctx, r, project, func(ctx context.Context) (struct{}, error) {
		if err := r.remove(ctx, project); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, r.refresh(ctx)
	})
	return err
}

// parts are the containers and networks of a project by the runner they belong to.
type parts struct {
	mine, others                 []container
	mineNetworks, othersNetworks []string
}

func (r *runner) parts(ctx context.Context, project string) (parts, error) {
	var p parts
	list, err := containers(ctx, r.docker, labelProject+"="+project)
	if err != nil {
		return p, err
	}
	for _, c := range list {
		switch {
		case r.own(c):
			p.mine = append(p.mine, c)
		case c.label(labelPrefix) == r.opts.Prefix && c.label(labelHost) != "":
			p.others = append(p.others, c)
		default:
			return p, core.Errorf(core.ReasonConflict, "project %s has container %s, which this installation did not create; nothing was changed", project, c.Name)
		}
	}
	nets, err := networks(ctx, r.docker, labelProject+"="+project)
	if err != nil {
		return p, err
	}
	for _, n := range nets {
		switch n.Labels[labelHost] {
		case string(r.opts.HostID):
			p.mineNetworks = append(p.mineNetworks, n.ID)
		case "": // not bento's
		default:
			p.othersNetworks = append(p.othersNetworks, n.ID)
		}
	}
	return p, nil
}

func (r *runner) removeObjects(ctx context.Context, project, kind string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	if _, err := output(ctx, r.docker, append([]string{kind, "rm"}, ids...)...); err != nil && !missing(err) {
		return core.Wrap(core.ReasonApplyFailed, err, "remove %ss of %s", kind, project)
	}
	return nil
}

func (r *runner) remove(ctx context.Context, project string) error {
	p, err := r.parts(ctx, project)
	if err != nil {
		return err
	}
	if err := r.discard(ctx, p.mine, "-t", "5"); err != nil {
		return err
	}
	if err := r.removeObjects(ctx, project, "network", p.mineNetworks); err != nil {
		return err
	}
	if len(p.others)+len(p.othersNetworks) > 0 {
		slog.Info("the project moved to another runner on this daemon and stays there", "project", project)
	} else {
		ids, err := output(ctx, r.docker, "volume", "ls", "--quiet", "--filter", "label="+labelProject+"="+project, "--filter", "label="+labelPrefix+"="+r.opts.Prefix)
		if err != nil {
			return core.Wrap(core.ReasonApplyFailed, err, "list volumes")
		}
		if err := r.removeObjects(ctx, project, "volume", strings.Fields(ids)); err != nil {
			return err
		}
	}
	if err := r.projects.remove(project); err != nil {
		return err
	}
	slog.Info("project removed", "project", project, "containers", len(p.mine))
	return nil
}

// takeOver ends the copy that another runner on the same daemon applied before
// the environment was placed here. The names of its containers are the same, and
// only one copy may run. Volumes stay. It returns this runner's own containers
// of the project, without job runs.
func (r *runner) takeOver(ctx context.Context, project string) ([]container, error) {
	p, err := r.parts(ctx, project)
	if err != nil {
		return nil, err
	}
	mine := slices.DeleteFunc(p.mine, func(c container) bool { return c.label(labelOneoff) == "True" })
	if len(p.others)+len(p.othersNetworks) == 0 {
		return mine, nil
	}
	slog.Warn("the project ran under another runner on this daemon and is replaced", "project", project, "containers", len(p.others))
	if len(p.others) > 0 {
		args := []string{"rm", "--force", "--volumes"}
		for _, c := range p.others {
			args = append(args, c.ID)
		}
		if _, err := output(ctx, r.docker, args...); err != nil && !missing(err) {
			return nil, core.Wrap(core.ReasonApplyFailed, err, "remove the previous containers")
		}
	}
	return mine, r.removeObjects(ctx, project, "network", p.othersNetworks)
}
