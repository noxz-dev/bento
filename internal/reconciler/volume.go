package reconciler

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"

	"bento/internal/core"
	"bento/internal/reconciler/plan"
	"bento/internal/secret"
)

// The data of a dedicated server is a volume on the environment's host. This
// file copies it to the bucket and back, and to another host. Every copy is
// made while the server does not run, and counts only when it is complete.

// limited fails once more than n bytes went through, so that a host in the
// wrong hands cannot fill the disk of anybody else.
type limited struct {
	w    io.Writer
	n    int64
	most int64
}

func (l *limited) Write(p []byte) (int, error) {
	if l.n+int64(len(p)) > l.most {
		return 0, core.Errorf(core.ReasonProvisionFailed, "the data is larger than %s, which capacity.max_volume allows", fmt.Sprintf("%d MiB", l.most>>20))
	}
	n, err := l.w.Write(p)
	l.n += int64(n)
	return n, err
}

func (m *Manager) limit(w io.Writer) *limited {
	return &limited{w: w, most: int64(m.Config().Capacity.MaxVolume)}
}

// pipe runs two halves of a copy at once. Each one learns why the other ended,
// and both have ended when it returns.
func pipe(write func(io.Writer) error, read func(io.Reader) error) error {
	r, w := io.Pipe()
	written := make(chan error, 1)
	go func() {
		err := write(w)
		w.CloseWithError(err)
		written <- err
	}()
	err := read(r)
	if err != nil {
		r.CloseWithError(err)
	} else {
		r.Close()
	}
	if first := <-written; first != nil && (err == nil || !errors.Is(first, err)) {
		// A writer that failed by itself is the cause, else it only repeats err.
		return first
	}
	return err
}

// purpose ties a saved volume to its place, so that one cannot stand in for another.
func purpose(saved core.EnvID, dep string) string { return "volume " + string(saved) + "/" + dep }

func tooOld(err error, host core.HostID) error {
	if !core.Unsupported(err) {
		return err
	}
	return core.Errorf(core.ReasonProvisionFailed, "the runner of host %s is too old to copy volumes; update it", host)
}

func (r *run) saveVolume(ctx context.Context, saved *core.SavedData, t plan.Tenant) error {
	runner, err := r.m.runner(r.e.Host)
	if err != nil {
		return err
	}
	key, err := r.m.credentials.VolumeKey(ctx, saved.ID, t.Name)
	if err != nil {
		return err
	}
	var size int64
	err = pipe(func(w io.Writer) error {
		sealed, err := secret.Seal(w, key, purpose(saved.ID, t.Name))
		if err != nil {
			return err
		}
		packed, err := gzip.NewWriterLevel(sealed, gzip.BestSpeed)
		if err != nil {
			return err
		}
		plain := r.m.limit(packed)
		if err := runner.ReadVolume(ctx, r.m.project(r.e), core.DataVolume(t.Name), plain); err != nil {
			return err
		}
		size = plain.n
		return errors.Join(packed.Close(), sealed.Close())
	}, func(in io.Reader) error { return r.m.Blobs.Put(ctx, core.VolumeKey(saved.ID, t.Name), in, -1) })
	if err != nil {
		return tooOld(err, r.e.Host)
	}
	if err := r.m.credentials.CarryAdmin(ctx, r.e.ID, saved.ID, t.Name); err != nil {
		return err
	}
	if saved.Volumes == nil {
		saved.Volumes = map[string]core.SavedVolume{}
	}
	saved.Volumes[t.Name] = core.SavedVolume{Databases: t.Databases, Names: t.Names(r.e), Image: t.Dependency.Image}
	saved.SizeBytes += size
	return nil
}

// loadVolume puts a saved volume in place of the one the environment has. The
// containers are stopped.
func (r *run) loadVolume(ctx context.Context, saved *core.SavedData, t plan.Tenant) error {
	runner, err := r.m.runner(r.e.Host)
	if err != nil {
		return err
	}
	key, err := r.m.credentials.VolumeKey(ctx, saved.ID, t.Name)
	if err != nil {
		return err
	}
	blob, err := r.m.Blobs.Get(ctx, core.VolumeKey(saved.ID, t.Name))
	if err != nil {
		return core.Wrap(core.ReasonProvisionFailed, err, "read the saved data %s", saved.Name)
	}
	defer blob.Close()
	sealed, err := secret.Unseal(blob, key, purpose(saved.ID, t.Name))
	if err != nil {
		return core.Wrap(core.ReasonProvisionFailed, err, "read the saved data %s", saved.Name)
	}
	plain, err := gzip.NewReader(sealed)
	if err != nil {
		return core.Wrap(core.ReasonProvisionFailed, err, "read the saved data %s", saved.Name)
	}
	// Only now, when there is something to put in its place.
	project, volume := r.m.project(r.e), core.DataVolume(t.Name)
	if err := runner.RemoveVolume(ctx, project, volume); err != nil {
		return tooOld(err, r.e.Host)
	}
	if err := r.m.credentials.CarryAdmin(ctx, saved.ID, r.e.ID, t.Name); err != nil {
		return err
	}
	return pipe(
		func(w io.Writer) error { _, err := io.Copy(r.m.limit(w), plain); return err },
		func(in io.Reader) error { return runner.WriteVolume(ctx, project, volume, in) },
	)
}

// dropVolume removes a volume, so that the server starts like a new one. A runner
// that is too old cannot, and then the databases on the server are dropped
// instead. That is not enough for a volume with the names of another environment.
func (r *run) dropVolume(ctx context.Context, t plan.Tenant) error {
	runner, err := r.m.runner(r.e.Host)
	if err != nil {
		return err
	}
	err = runner.RemoveVolume(ctx, r.m.project(r.e), core.DataVolume(t.Name))
	if core.Unsupported(err) && t.Names(r.e) == r.e.ID {
		return nil
	}
	return tooOld(err, r.e.Host)
}
