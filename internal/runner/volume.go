package runner

import (
	"cmp"
	"context"
	"errors"
	"io"
	"log/slog"
	"regexp"
	"slices"
	"syscall"
	"time"

	"bento/internal/core"
)

// Volumes are read and written with docker cp through a container that never
// starts. That works for every image, needs no program and no rights on the
// host, and keeps owners and modes.

const (
	volumeParent = "/copy"
	volumeName   = "volume" // the name of the directory inside an archive
	// A copy stops before it fills the disk that every environment of the host uses.
	diskSpare = 0.05
)

var volumeRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,100}$`)

// Prepare saves the project like a job does: the revision stays, because
// nothing of it runs yet.
func (r *runner) Prepare(ctx context.Context, p core.Project) error {
	_, err := locked(ctx, r, p.Name, func(ctx context.Context) (struct{}, error) {
		file, err := parseCompose(p.Compose)
		if err != nil {
			return struct{}{}, err
		}
		if _, err := r.projects.save(p, file, composeName, nil, nil, false); err != nil {
			return struct{}{}, err
		}
		r.notice()
		release, err := r.images.ensure(ctx, file, file.running())
		if err != nil {
			return struct{}{}, err
		}
		release()
		return struct{}{}, nil
	})
	return err
}

func (r *runner) lockVolume(ctx context.Context, project, volume string) (name string, release func(), err error) {
	if !volumeRE.MatchString(volume) {
		return "", nil, core.Errorf(core.ReasonInvalidRequest, "%q is not the name of a volume", volume)
	}
	release, err = r.lockProject(ctx, project)
	return project + "_" + volume, release, err
}

// users are the containers that use a volume. A volume that has another owner
// than this installation is refused.
func (r *runner) users(ctx context.Context, project, name string) (mine, others []container, exists bool, err error) {
	labels, err := output(ctx, r.docker, "volume", "inspect", "--format", `{{index .Labels "`+labelProject+`"}} {{index .Labels "`+labelPrefix+`"}}`, name)
	if err != nil && !missing(err) {
		return nil, nil, false, core.Wrap(core.ReasonApplyFailed, err, "look for volume %s", name)
	}
	if exists = err == nil; exists && labels != project+" "+r.opts.Prefix {
		return nil, nil, true, core.Errorf(core.ReasonConflict, "volume %s does not belong to this installation; nothing was changed", name)
	}
	p, err := r.parts(ctx, project)
	if err != nil {
		return nil, nil, exists, err
	}
	without := func(c container) bool {
		return !slices.ContainsFunc(c.Mounts, func(m struct{ Type, Name, Destination string }) bool { return m.Type == "volume" && m.Name == name })
	}
	return slices.DeleteFunc(p.mine, without), slices.DeleteFunc(p.others, without), exists, nil
}

func (r *runner) ReadVolume(ctx context.Context, project, volume string, w io.Writer) error {
	name, release, err := r.lockVolume(ctx, project, volume)
	if err != nil {
		return err
	}
	defer release()
	mine, others, exists, err := r.users(ctx, project, name)
	if err != nil {
		return err
	}
	if !exists {
		return core.Errorf(core.ReasonNotFound, "there is no volume %s", name)
	}
	if slices.ContainsFunc(append(mine, others...), container.active) {
		return core.Errorf(core.ReasonConflict, "volume %s is in use; a copy of it would not be complete", name)
	}
	return r.withVolume(ctx, project, name, func(helper string) error {
		start, out := time.Now(), &counter{w: w}
		err := r.docker.Run(ctx, Command{Args: []string{"cp", helper + ":" + volumeParent + "/" + volumeName, "-"}, Stdout: out})
		if err := copyError(err, out.err, "read", name); err != nil {
			return err
		}
		slog.Info("volume read", "volume", name, "bytes", out.n, "took", time.Since(start).Round(time.Millisecond))
		return nil
	})
}

func (r *runner) WriteVolume(ctx context.Context, project, volume string, archive io.Reader) (err error) {
	name, release, err := r.lockVolume(ctx, project, volume)
	if err != nil {
		return err
	}
	defer release()
	mine, others, exists, err := r.users(ctx, project, name)
	if err != nil {
		return err
	}
	if len(others) > 0 {
		// The volume to write is the one that is being read.
		return core.Errorf(core.ReasonConflict, "another runner on the same Docker uses volume %s", name)
	}
	if err := r.dropVolume(ctx, project, name, mine, exists); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			// Half a volume must never look like one.
			if left := r.dropVolume(context.WithoutCancel(ctx), project, name, nil, true); left != nil {
				slog.Error("an incomplete volume is left", "volume", name, "error", left)
			}
		}
	}()
	args := []string{"volume", "create", "--label", labelVolume + "=" + volume, "--label", labelProject + "=" + project, "--label", labelPrefix + "=" + r.opts.Prefix, name}
	if _, err := output(ctx, r.docker, args...); err != nil {
		return core.Wrap(core.ReasonApplyFailed, err, "create volume %s", name)
	}
	return r.withVolume(ctx, project, name, func(helper string) error {
		start, in := time.Now(), &source{r: archive, room: r.diskRoom}
		clean, w := io.Pipe()
		sifted := make(chan error, 1)
		go func() {
			err := sift(w, in)
			if err == nil {
				// The end of an archive says nothing about whether the sender got to its own.
				_, err = io.Copy(io.Discard, in)
			}
			w.CloseWithError(err)
			sifted <- err
		}()
		err := r.docker.Run(ctx, Command{Args: []string{"cp", "-", helper + ":" + volumeParent}, Stdin: clean})
		clean.Close()
		if other := <-sifted; !errors.Is(other, io.ErrClosedPipe) {
			in.err = cmp.Or(in.err, other)
		}
		if err := copyError(err, in.err, "write", name); err != nil {
			return err
		}
		slog.Info("volume written", "volume", name, "bytes", in.n, "took", time.Since(start).Round(time.Millisecond))
		return nil
	})
}

// copyError prefers what the other end of a copy said: docker only knows that
// its pipe broke.
func copyError(docker, other error, verb, name string) error {
	switch {
	case other != nil:
		return core.Wrap(core.ReasonOf(other), other, "%s volume %s", verb, name)
	case docker != nil:
		return core.Wrap(core.ReasonApplyFailed, docker, "%s volume %s", verb, name)
	}
	return nil
}

func (r *runner) RemoveVolume(ctx context.Context, project, volume string) error {
	if !volumeRE.MatchString(volume) {
		return core.Errorf(core.ReasonInvalidRequest, "%q is not the name of a volume", volume)
	}
	_, err := locked(ctx, r, project, func(ctx context.Context) (struct{}, error) {
		name := project + "_" + volume
		mine, others, exists, err := r.users(ctx, project, name)
		if err != nil {
			return struct{}{}, err
		}
		return struct{}{}, r.dropVolume(ctx, project, name, append(mine, others...), exists)
	})
	return err
}

func (r *runner) dropVolume(ctx context.Context, project, name string, users []container, exists bool) error {
	if len(users) > 0 {
		if err := r.discard(ctx, users, "-t", "5"); err != nil {
			return err
		}
		if err := r.refresh(ctx); err != nil {
			return err
		}
	}
	if !exists {
		return nil
	}
	return r.removeObjects(ctx, project, "volume", []string{name})
}

// withVolume makes a container that has the volume mounted and never runs.
func (r *runner) withVolume(ctx context.Context, project, name string, do func(helper string) error) error {
	image, err := r.images.neutral(ctx)
	if err != nil {
		return err
	}
	helper := name + "-copy"
	remove := func(ctx context.Context) error {
		if _, err := output(ctx, r.docker, "rm", "--force", helper); err != nil && !missing(err) {
			return core.Wrap(core.ReasonApplyFailed, err, "remove the container %s", helper)
		}
		return nil
	}
	if err := remove(ctx); err != nil { // left by a crash
		return err
	}
	args := []string{"create", "--name", helper, "--pull", "never", "--network", "none", "--volume", name + ":" + volumeParent + "/" + volumeName + ":nocopy"}
	for _, l := range []string{labelProject + "=" + project, labelPrefix + "=" + r.opts.Prefix, labelHost + "=" + string(r.opts.HostID), labelOneoff + "=True", labelHelper + "=true", labelRun + "="} {
		args = append(args, "--label", l)
	}
	if _, err := output(ctx, r.docker, append(args, image, "none")...); err != nil {
		return core.Wrap(core.ReasonApplyFailed, err, "prepare the copy of volume %s", name)
	}
	return errors.Join(do(helper), remove(context.WithoutCancel(ctx)))
}

// diskRoom fails when the disk is about to be full.
func (r *runner) diskRoom() error {
	r.observer.mu.Lock()
	root := r.observer.dockerRoot
	r.observer.mu.Unlock()
	var disk syscall.Statfs_t
	if root == "" || syscall.Statfs(root, &disk) != nil { // docker may run in a virtual machine
		return nil
	}
	if float64(disk.Bavail) < diskSpare*float64(disk.Blocks) {
		return core.Errorf(core.ReasonNoCapacity, "the disk of host %s is almost full", r.opts.HostID)
	}
	return nil
}

type counter struct {
	w   io.Writer
	n   int64
	err error
}

func (c *counter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	if err != nil {
		c.err = err
	}
	return n, err
}

// source is what docker reads. It remembers why it ended, which docker does not tell.
type source struct {
	r       io.Reader
	n       int64
	checked int64
	room    func() error
	err     error
}

func (s *source) Read(p []byte) (int, error) {
	if s.n >= s.checked {
		if s.err = s.room(); s.err != nil {
			return 0, s.err
		}
		s.checked = s.n + 64<<20
	}
	n, err := s.r.Read(p)
	s.n += int64(n)
	if err != nil && err != io.EOF {
		s.err = err
	}
	return n, err
}
