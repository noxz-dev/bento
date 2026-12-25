package runner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"sync"
	"time"

	"bento/internal/core"
	"bento/internal/gate"
)

// A service that can sleep is two containers: its door, which has its name, and
// the one that sleeps. The runner alone starts and stops the second. See
// gate/door.go for the other half, which decides who gets in.
//
// One mark in the project's record says which run of the container was ended for
// sleep. With what Docker says, it gives every state there is:
//
//	mark        container   the service
//	none        any         is as Docker says
//	this run    runs        is being stopped, and nobody can reach it
//	any         is down     sleeps
//	a past run  runs        wakes up: reported as asleep until its health is known
//
// The mark is stored before the container is stopped, so a runner that starts
// again in between finishes the work.

const keeperRetry = time.Second

// runID is one start of a container.
func (c container) runID() string {
	return c.short() + "@" + c.State.StartedAt.UTC().Format(time.RFC3339Nano)
}

func (c container) up() bool { return c.State.Running && !c.State.Restarting }

// door reports whether the container holds the requests of a service that
// sleeps. The labels are Bento's own; an image cannot bring them.
func (c container) door() bool {
	return !c.job() && c.label(labelComponent) == core.Door(c.label(labelService))
}

// sleeper reports whether the container stands behind a door.
func (c container) sleeper() bool {
	return !c.job() && c.label(labelComponent) != "" && c.label(labelService) == core.Sleeper(c.label(labelComponent))
}

func doorOf(list []container, c container) (container, bool) {
	i := slices.IndexFunc(list, func(d container) bool {
		return d.door() && d.label(labelProject) == c.label(labelProject) && d.label(labelService) == c.label(labelComponent)
	})
	if i < 0 {
		return container{}, false
	}
	return list[i], true
}

// scene is all that a keeper acts on. When it changes, another keeper takes over.
type scene struct {
	project, service string // the one that sleeps
	door, doorRun    string
	gate             string // address
	id, run          string // of the container that sleeps
	up               bool
	ending           bool // up, but marked
	asleep           bool // down, and marked
}

// keepers holds one goroutine for each service that can sleep and has its door
// and its gate.
type keepers struct {
	keep    func(ctx context.Context, s scene)
	running map[scene]context.CancelFunc
}

// sync follows the containers. refresh calls it one at a time.
func (k *keepers) sync(ctx context.Context, wg *sync.WaitGroup, list []container, marked func(project, service string) string) {
	here := map[scene]bool{}
	for _, c := range list {
		if !c.sleeper() {
			continue
		}
		project, service := c.label(labelProject), c.label(labelService)
		g := slices.IndexFunc(list, func(g container) bool {
			return g.label(labelProject) == project && g.label(labelService) == core.GateService && g.up()
		})
		door, ok := doorOf(list, c)
		if g < 0 || !ok || !door.up() {
			continue
		}
		mark := marked(project, service)
		s := scene{
			project: project, service: service, door: door.label(labelService), doorRun: door.runID(), gate: list[g].published(gate.IngressPort),
			id: c.ID, run: c.runID(), up: c.up(), ending: c.up() && mark == c.runID(), asleep: !c.active() && mark != "",
		}
		if s.gate == "" {
			continue
		}
		here[s] = true
		if k.running[s] == nil {
			ctx, cancel := context.WithCancel(ctx)
			k.running[s] = cancel
			wg.Go(func() { k.keep(ctx, s) })
		}
	}
	for s, cancel := range k.running {
		if !here[s] {
			cancel()
			delete(k.running, s)
		}
	}
}

// keep brings what a door wants and what the container does together, until ctx
// ends because one of them has changed.
func (r *runner) keep(ctx context.Context, s scene) {
	for ctx.Err() == nil {
		if err := r.converge(ctx, s); err != nil && ctx.Err() == nil {
			slog.Warn("a service that can sleep is not as its door wants it", "project", s.project, "service", s.door, "error", err)
		}
		pause(ctx, keeperRetry)
	}
}

// converge listens to the door until there is something to do, and does it once.
func (r *runner) converge(ctx context.Context, s scene) error {
	if s.ending {
		return r.endRun(s, func(context.Context) (bool, error) { return true, nil })
	}
	tell := gate.Tell{}
	if s.up {
		tell.Run = s.run
	}
	for ctx.Err() == nil {
		wish, err := tellDoor(ctx, s, tell)
		switch {
		case err != nil: // it starts, or the environment stops
			slog.Debug("a door does not answer", "project", s.project, "service", s.door, "error", err)
			return nil
		case wish == gate.WishSleep:
			return r.endRun(s, func(ctx context.Context) (bool, error) { return r.closeDoor(ctx, s) })
		case wish == gate.WishWake && s.asleep:
			return r.startRun(s)
		case wish == gate.WishWake:
			return nil // Docker starts it again, or it needs a repair
		}
	}
	return nil
}

// closeDoor asks the door to give the run back, and notes that it did.
func (r *runner) closeDoor(ctx context.Context, s scene) (closed bool, err error) {
	answer, err := tellDoor(ctx, s, gate.Tell{Run: s.run, Close: true})
	if err != nil || answer != gate.WishClosed {
		return false, err
	}
	if err := r.projects.markAsleep(s.project, s.service, s.run); err != nil {
		// The door has closed. It lets callers in again when it is told anew.
		_, _ = tellDoor(ctx, s, gate.Tell{})
		return false, err
	}
	return true, nil
}

func tellDoor(ctx context.Context, s scene, t gate.Tell) (gate.Wish, error) {
	c, err := (&net.Dialer{Timeout: gateDialTimeout}).DialContext(ctx, "tcp", s.gate)
	if err != nil {
		return gate.WishNone, err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(gateDialTimeout))
	if err := gate.Connect(c, s.door, gate.DoorPort); err != nil {
		return gate.WishNone, err
	}
	c.SetDeadline(time.Time{})
	return gate.TellDoor(ctx, c, t)
}

// act changes the container of a scene, if the scene still is what Docker shows.
// What was begun is finished, also when ctx of the keeper ends meanwhile.
func (r *runner) act(s scene, work func(ctx context.Context) error) error {
	ctx, cancel := context.WithTimeout(r.ctx, workLimit)
	defer cancel()
	release, err := r.locks.acquire(ctx, sleepLock(s.project, s.service))
	if err != nil {
		return err
	}
	defer release()
	defer func() {
		if err := r.refresh(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("containers could not be listed", "error", err)
		}
	}()
	list, err := r.projectContainers(ctx, s.project)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(list, func(c container) bool { return c.ID == s.id && c.runID() == s.run && c.up() == s.up })
	if i < 0 {
		return nil
	}
	if door, ok := doorOf(list, list[i]); !ok || door.runID() != s.doorRun || !door.up() {
		return nil // being stopped, or replaced
	}
	return work(ctx)
}

func sleepLock(project, service string) string { return "sleep/" + project + "/" + service }

func (r *runner) startRun(s scene) error {
	return r.act(s, func(ctx context.Context) error {
		began := time.Now()
		_, err := output(ctx, r.docker, "start", s.id)
		switch {
		case err == nil:
			slog.Info("woke a service", "project", s.project, "service", s.door, "took", time.Since(began).Round(time.Millisecond))
			return nil
		case ctx.Err() != nil || r.dockerDown():
			return err
		}
		// Without the mark it is shown as what it is, a service that does not run.
		return fmt.Errorf("start: %w", errors.Join(err, r.projects.markAwake(s.project, s.service, r.projects.mark(s.project, s.service))))
	})
}

// endRun stops the container when ready says that nobody can reach it any more.
func (r *runner) endRun(s scene, ready func(ctx context.Context) (bool, error)) error {
	return r.act(s, func(ctx context.Context) error {
		if ok, err := ready(ctx); err != nil || !ok {
			return err
		}
		if _, err := output(ctx, r.docker, "stop", s.id); err != nil && !missing(err) {
			return fmt.Errorf("stop: %w", err)
		}
		slog.Info("a service that nobody uses sleeps", "project", s.project, "service", s.door)
		return nil
	})
}

// settle takes the mark away once it is known how the new run went. From then
// on the service is as Docker says, a problem included.
func (r *runner) settle(list []container) {
	o := r.observer
	for _, c := range list {
		if !c.sleeper() || !c.active() {
			continue
		}
		project, service := c.label(labelProject), c.label(labelService)
		mark := r.projects.mark(project, service)
		o.mu.Lock()
		known := o.healthOf(c) != core.HealthStarting || c.RestartCount > 0
		o.mu.Unlock()
		if mark == "" || mark == c.runID() || !known {
			continue
		}
		if err := r.projects.markAwake(project, service, mark); err != nil {
			slog.Error("the record of a project cannot be stored", "project", project, "error", err)
		}
	}
}

// still keeps the services of a group that can sleep as they are until release.
func (r *runner) still(ctx context.Context, project string, group []string) (release func(), err error) {
	var held []func()
	release = func() {
		for _, f := range held {
			f()
		}
	}
	for _, s := range slices.Sorted(slices.Values(group)) {
		f, err := r.locks.acquire(ctx, sleepLock(project, s))
		if err != nil {
			release()
			return nil, err
		}
		held = append(held, f)
	}
	return release, nil
}
