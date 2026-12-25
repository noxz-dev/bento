package resolver

import (
	"cmp"
	"context"
	"slices"

	"bento/internal/core"
)

// CheckSchema compares the migrations of a revision with those applied to the
// environment's databases and with those of the baseline. It returns the set
// the revision will have applied, for Environment.Applied.Migrations.
func (r *Resolver) CheckSchema(ctx context.Context, e core.Environment, rev core.Revision) ([]core.FileHash, error) {
	var all []core.FileHash
	var migrators []string
	for _, name := range sortedKeys(rev.Components) {
		if d := rev.Descriptors[name]; d.Kind == core.KindJob && d.Stage == core.StageMigrate {
			files, err := r.migrations(ctx, d.Repository, rev.Components[name].Commit, d.Migrations)
			if err != nil {
				return nil, err
			}
			all = append(all, files...)
			migrators = append(migrators, name)
		}
	}
	all = sorted(all)
	// A pending reset empties the databases before the migrator runs.
	if e.Applied.DataEpoch >= e.ResetWanted {
		if err := r.checkApplied(ctx, e.Applied, rev, migrators, all); err != nil {
			return nil, err
		}
	}
	for _, name := range migrators {
		if rev.Components[name].Override {
			if err := r.checkBaseline(ctx, rev, name); err != nil {
				return nil, err
			}
		}
	}
	return all, nil
}

func (r *Resolver) checkApplied(ctx context.Context, applied core.Applied, rev core.Revision, migrators []string, next []core.FileHash) error {
	for _, name := range migrators {
		d, pin := rev.Descriptors[name], rev.Components[name]
		if len(d.Migrations) > 0 {
			done := applied.Migrations
			if len(done) == 0 && applied.MigratorPin != "" {
				// The version that ran may not have named its folders. Look into it with today's names.
				var err error
				if done, err = r.migrations(ctx, d.Repository, applied.MigratorPin, d.Migrations); err != nil && !core.IsReason(err, core.ReasonRefNotFound) {
					return err
				}
			}
			if missing := subtract(done, next); len(missing) > 0 {
				return schemaError(core.ReasonDataResetRequired, name, missing, "the databases hold %d migrations that this version does not have", len(missing))
			}
			continue
		}
		if applied.MigratorPin == "" {
			continue
		}
		c, err := r.compare(ctx, d.Repository, applied.MigratorPin, pin.Commit)
		if core.IsReason(err, core.ReasonRefNotFound) {
			continue // the pin belongs to the migrator of another repository
		}
		if err != nil {
			return err
		}
		if !c.Contains {
			return schemaError(core.ReasonDataResetRequired, name, nil,
				"the databases were migrated by commit %s, which commit %s does not contain", applied.MigratorPin.Short(), pin.Commit.Short())
		}
	}
	return nil
}

func (r *Resolver) checkBaseline(ctx context.Context, rev core.Revision, name string) error {
	d, pin, base := rev.Descriptors[name], rev.Components[name], rev.Baseline.Commits[name]
	if base == "" || base == pin.Commit {
		return nil
	}
	main, err := r.Loader.Load(ctx, d.Repository, base, base)
	if core.IsReason(err, core.ReasonRefNotFound) {
		return nil // the baseline has the migrator from its former repository
	}
	if err != nil {
		return err
	}
	folders := main[name].Migrations
	if len(folders) == 0 {
		folders = d.Migrations
	}
	if len(folders) == 0 || len(d.Migrations) == 0 {
		c, err := r.compare(ctx, d.Repository, base, pin.Commit)
		if err != nil {
			return err
		}
		if !c.Contains {
			return schemaError(core.ReasonOverrideBehindBaseline, name, nil, "%s is %d commits behind the baseline", refOf(pin), c.Behind)
		}
		return nil
	}
	want, err := r.migrations(ctx, d.Repository, base, folders)
	if err != nil {
		return err
	}
	have, err := r.migrations(ctx, d.Repository, pin.Commit, d.Migrations)
	if err != nil {
		return err
	}
	if missing := subtract(want, have); len(missing) > 0 {
		return schemaError(core.ReasonOverrideBehindBaseline, name, missing, "%s lacks %d migrations of the baseline", refOf(pin), len(missing))
	}
	return nil
}

func refOf(p core.Pin) string {
	if p.Ref != "" {
		return "branch " + p.Ref
	}
	return "commit " + p.Commit.Short()
}

// migrations lists the files in the folders with their content hashes.
func (r *Resolver) migrations(ctx context.Context, repo core.RepoName, at core.Commit, folders []string) ([]core.FileHash, error) {
	var out []core.FileHash
	for _, dir := range folders {
		files, err := core.Cached(ctx, r.Store, repo, at, "hashes:"+dir, func() ([]core.FileHash, error) {
			return r.Provider.ListHashes(ctx, repo, at, dir)
		})
		if err != nil {
			return nil, err
		}
		out = append(out, files...)
	}
	return sorted(out), nil
}

func sorted(files []core.FileHash) []core.FileHash {
	slices.SortFunc(files, func(a, b core.FileHash) int {
		return cmp.Or(cmp.Compare(a.Path, b.Path), cmp.Compare(a.Hash, b.Hash))
	})
	return slices.Compact(files) // two folders may overlap
}

// subtract returns the paths of a whose path and content b does not have.
func subtract(a, b []core.FileHash) []string {
	has := map[core.FileHash]bool{}
	for _, f := range b {
		has[f] = true
	}
	var out []string
	for _, f := range a {
		if !has[f] {
			out = append(out, f.Path)
		}
	}
	return out
}

func schemaError(reason core.Reason, component string, missing []string, format string, a ...any) error {
	err := componentError(reason, component, format, a...)
	err.Missing = missing
	return err
}
