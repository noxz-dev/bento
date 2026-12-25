package reconciler

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"bento/internal/core"
	"bento/internal/reconciler/plan"
)

// DropSaved removes the databases, the volumes and the credentials of saved data. The caller
// makes sure that no environment can load it any more. It may be repeated.
func (m *Manager) DropSaved(ctx context.Context, id core.EnvID) error {
	if err := m.Blobs.Put(ctx, plan.DroppedKey(id), strings.NewReader("1"), 1); err != nil {
		return core.Wrap(core.ReasonInternal, err, "note that the saved data is deleted")
	}
	deps := m.Central().Dependencies
	for _, name := range slices.Sorted(maps.Keys(deps)) {
		dep := deps[name]
		if !dep.Engine.Copies() || !slices.Contains(dep.Modes, core.ModeShared) {
			continue
		}
		if err := m.dropOn(ctx, dep, id); err != nil {
			return core.Wrap(core.ReasonProvisionFailed, err, "remove the databases on the server %s", name)
		}
	}
	// With the record gone nobody finds the volumes, so they go first.
	volumes, err := m.Blobs.List(ctx, core.VolumeKey(id, ""))
	if err != nil {
		return core.Wrap(core.ReasonInternal, err, "look for the saved volumes")
	}
	for _, v := range volumes {
		if err := m.Blobs.Delete(ctx, v.Key); err != nil && !errors.Is(err, core.ErrBlobNotFound) {
			return core.Wrap(core.ReasonInternal, err, "delete a saved volume")
		}
	}
	return m.credentials.Delete(ctx, id)
}

func (m *Manager) dropOn(ctx context.Context, dep core.Dependency, id core.EnvID) error {
	d, err := m.Drivers.Shared(ctx, dep)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Remove(ctx, id)
}
