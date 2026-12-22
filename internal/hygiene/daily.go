package hygiene

import (
	"context"
	"errors"
	"fmt"
	"time"

	"bento/internal/core"
	"bento/internal/reconciler/plan"
)

func (h *Hygiene) lastDaily(ctx context.Context) (time.Time, error) {
	sizes, _, err := load[dataSizes](ctx, h.Store, DataSizesKey)
	return sizes.At, err
}

// Daily is the work of once a day.
func (h *Hygiene) Daily(ctx context.Context) error {
	return errors.Join(h.MeasureData(ctx), h.Prune(ctx))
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
	dir := core.LogPrefix(e.Name, e.ID) + "/"
	for _, prefix := range []string{dir, "logs/" + dir, "jobs/" + dir} {
		blobs, err := h.Blobs.List(ctx, prefix)
		if err != nil {
			return err
		}
		for _, b := range blobs {
			if err := h.Blobs.Delete(ctx, b.Key); err != nil && !errors.Is(err, core.ErrBlobNotFound) {
				return err
			}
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
				if e.Goal == core.GoalRunning { // a stopped one cannot be asked
					errs = append(errs, fmt.Errorf("measure %s of %s: %w", name, e.Name, err))
				}
				keep(e.ID, name)
				continue
			}
			add(name, tenants)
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
