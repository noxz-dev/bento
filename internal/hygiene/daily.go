package hygiene

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"bento/internal/blob"
	"bento/internal/core"
	"bento/internal/logs"
	"bento/internal/reconciler/plan"
)

func (h *Hygiene) lastDaily(ctx context.Context) (time.Time, error) {
	sizes, _, err := load[dataSizes](ctx, h.Store, DataSizesKey)
	return sizes.At, err
}

// Daily is the work of once a day.
func (h *Hygiene) Daily(ctx context.Context) error {
	return errors.Join(h.MeasureData(ctx), h.Prune(ctx), h.pruneVolumes(ctx), h.pruneNotes(ctx))
}

// pruneVolumes deletes saved volumes that no record names. A deletion that was
// cut off or a store that was restored leaves them. Without the key that went
// with the record nobody can read them.
func (h *Hygiene) pruneVolumes(ctx context.Context) error {
	// The volumes come first: the record of a new one is written before it.
	volumes, err := h.Blobs.List(ctx, core.VolumePrefix)
	if err != nil || len(volumes) == 0 {
		return err
	}
	saved, err := h.Store.AllSavedData(ctx)
	if err != nil {
		return err
	}
	for _, v := range volumes {
		id, _, _ := strings.Cut(strings.TrimPrefix(v.Key, core.VolumePrefix), "/")
		if slices.ContainsFunc(saved, func(d core.SavedData) bool { return string(d.ID) == id }) {
			continue
		}
		if err := h.Blobs.Delete(ctx, v.Key); err != nil && !errors.Is(err, core.ErrBlobNotFound) {
			return fmt.Errorf("delete a saved volume without a record: %w", err)
		}
	}
	return nil
}

// pruneNotes deletes what was noted about deleted saved data once no snapshot
// is old enough to list it.
func (h *Hygiene) pruneNotes(ctx context.Context) error {
	notes, err := h.Blobs.List(ctx, plan.DroppedPrefix)
	if err != nil {
		return err
	}
	for _, n := range notes {
		if time.Since(n.ModTime) < blob.KeepDaily+24*time.Hour {
			continue
		}
		if err := h.Blobs.Delete(ctx, n.Key); err != nil && !errors.Is(err, core.ErrBlobNotFound) {
			return fmt.Errorf("delete the note about deleted data: %w", err)
		}
	}
	return nil
}

// Prune deletes the logs and reports of environments that were destroyed long
// enough ago, and then the history of that time. The records go last, because
// only they say which logs belong to a destroyed environment.
func (h *Hygiene) Prune(ctx context.Context) error {
	envs, err := h.Store.Environments(ctx, true)
	if err != nil {
		return err
	}
	before := time.Now().Add(-h.Config().Lifetime.History.D())
	for _, e := range envs {
		if e.State != core.StateDestroyed || e.DestroyedAt == nil || !e.DestroyedAt.Before(before) {
			continue
		}
		if err := h.deleteBlobs(ctx, e); err != nil {
			return fmt.Errorf("delete the logs of %s: %w", e.Name, err)
		}
	}
	return h.Store.PruneHistory(ctx, before)
}

func (h *Hygiene) deleteBlobs(ctx context.Context, e core.Environment) error {
	blobs, err := h.Blobs.List(ctx, logs.Prefix(e.Name, e.ID))
	if err != nil {
		return err
	}
	for _, b := range append(blobs, core.BlobInfo{Key: plan.ResetKey(e.ID)}) {
		if err := h.Blobs.Delete(ctx, b.Key); err != nil && !errors.Is(err, core.ErrBlobNotFound) {
			return err
		}
	}
	return nil
}

// ---- sizes --------------------------------------------------------------------

// DataSizesKey is the store's entry with the size of every environment's
// databases. DataBytes reads it.
const DataSizesKey = "data-sizes"

type dataSizes struct {
	At           time.Time                       `json:"at"`
	Environments map[core.EnvID]map[string]int64 `json:"environments"` // by dependency
}

// DataBytes is the size of an environment's data by dependency, as last
// measured, for core.Status. It is nil before the first measurement.
func DataBytes(ctx context.Context, s keyValue, id core.EnvID) (map[string]int64, error) {
	sizes, _, err := load[dataSizes](ctx, s, DataSizesKey)
	return sizes.Environments[id], err
}

// MeasureData measures the databases of every environment. What cannot be read
// keeps its last size.
func (h *Hygiene) MeasureData(ctx context.Context) error {
	envs, err := h.Store.Environments(ctx, false)
	if err != nil {
		return err
	}
	old, _, err := load[dataSizes](ctx, h.Store, DataSizesKey)
	if err != nil {
		return err
	}
	now := dataSizes{At: time.Now(), Environments: map[core.EnvID]map[string]int64{}}
	for _, e := range envs {
		now.Environments[e.ID] = map[string]int64{}
	}
	var errs []error
	keep := func(id core.EnvID, dep string) {
		if size, ok := old.Environments[id][dep]; ok {
			now.Environments[id][dep] = size
		}
	}
	add := func(dep string, tenants []core.Tenancy) {
		for _, t := range tenants {
			if sizes := now.Environments[t.Env]; sizes != nil {
				sizes[dep] += t.SizeBytes
			}
		}
	}
	for _, dep := range h.sharedServers() {
		tenants, err := h.tenants(ctx, dep)
		if err != nil {
			errs = append(errs, fmt.Errorf("measure %s: %w", dep.Name, err))
			for _, e := range envs {
				keep(e.ID, dep.Name)
			}
			continue
		}
		add(dep.Name, tenants)
	}
	for _, e := range envs {
		for name, fingerprint := range e.Applied.Provisioned {
			dep, ok := h.Central().Dependencies[name]
			if !ok || plan.ModeOf(fingerprint) != core.ModeDedicated {
				continue
			}
			tenants, err := h.dedicated(ctx, e, dep)
			if err != nil {
				if e.State == core.StateReady { // another one cannot be asked, or shows its problem itself
					errs = append(errs, fmt.Errorf("measure %s of %s: %w", name, e.Name, err))
				}
				keep(e.ID, name)
				continue
			}
			// Everything on its own server is its own, also under the names of the
			// environment that the data was saved from.
			for _, t := range tenants {
				now.Environments[e.ID][name] += t.SizeBytes
			}
		}
	}
	return errors.Join(append(errs, save(ctx, h.Store, DataSizesKey, now))...)
}

func (h *Hygiene) dedicated(ctx context.Context, e core.Environment, dep core.Dependency) ([]core.Tenancy, error) {
	r, ok := h.Pool.Runner(e.Host)
	if !ok || e.Goal != core.GoalRunning {
		return nil, core.Errorf(core.ReasonRunnerUnavailable, "the environment does not run")
	}
	d, err := h.Drivers.Dedicated(ctx, e.ID, dep, r)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	return d.List(ctx)
}
