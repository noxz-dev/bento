package control

import (
	"context"
	"slices"
	"time"

	"bento/internal/core"
	"bento/internal/reconciler/plan"
)

// maxSaved bounds how much saved data one person or agent keeps on the shared
// servers. Nothing deletes it by itself.
const maxSaved = 20

// SaveData copies the databases of an environment under a name.
func (s *Service) SaveData(ctx context.Context, actor core.Identity, env string, req core.SaveDataRequest) (core.ChangeResult, error) {
	if err := s.changing(actor, req.DryRun); err != nil {
		return core.ChangeResult{}, err
	}
	if err := core.ValidateDataName(req.Name); err != nil {
		return core.ChangeResult{}, err
	}
	e, err := s.find(ctx, actor, env)
	if err != nil {
		return core.ChangeResult{}, err
	}
	id, err := core.NewEnvID(s.Rand)
	if err != nil {
		return core.ChangeResult{}, core.Wrap(core.ReasonInternal, err, "the saved data has no ID")
	}
	c := change{
		actor: actor, cause: core.Cause{Actor: actor.String(), Intent: "save-data"}, say: "Asked to save the data as " + req.Name, dryRun: true, noPlan: !req.DryRun,
		prepare: func(_ context.Context, e core.Environment, rev core.Revision) (edit, error) {
			if err := s.savable(e, rev); err != nil {
				return nil, err
			}
			return func(e *core.Environment) { e.Saving = id }, nil
		},
	}
	release, err := core.Hold(ctx, s.naming)
	if err != nil {
		return core.ChangeResult{}, err
	}
	defer release()
	old, err := s.vacant(ctx, actor, req.Name)
	if err != nil {
		return core.ChangeResult{}, err
	}
	preview, err := s.change(ctx, e.ID, c)
	if err != nil || req.DryRun {
		return preview, err
	}
	if old != nil {
		if err := s.dropSaved(ctx, *old); err != nil {
			return core.ChangeResult{}, err
		}
	}
	// The record comes first: the sweep would take databases without one for
	// left over, and the reconciler reads the name from it.
	actor.Admin = false
	if err := s.Store.SaveSavedData(ctx, core.SavedData{ID: id, Name: req.Name, From: e.Name, CreatedBy: actor, CreatedAt: time.Now()}); err != nil {
		return core.ChangeResult{}, err
	}
	c.dryRun, c.noPlan = false, false
	res, err := s.change(ctx, e.ID, c)
	if err != nil {
		// Also when the caller is gone, or a name would be left that nobody saves.
		if undo := s.Store.DeleteSavedData(context.WithoutCancel(ctx), id); undo != nil {
			s.Log.Warn("take back the record of saved data", "name", req.Name, "error", undo)
		}
	}
	return res, err
}

func (s *Service) savable(e core.Environment, rev core.Revision) error {
	switch {
	case e.Saving != "":
		return core.Errorf(core.ReasonConflict, "the data of %s is being saved already", e.Name)
	case e.Goal != core.GoalRunning || e.State != core.StateReady:
		return core.Errorf(core.ReasonConflict, "%s is %s; its data can be saved when it is ready", e.Name, e.State)
	}
	deps := s.Central().Dependencies
	for name, mode := range rev.Dependencies {
		if mode == core.ModeDedicated && deps[name].Engine != "" || mode == core.ModeShared && deps[name].Engine.Copies() {
			return nil
		}
	}
	return invalid("%s has no data that can be saved; only PostgreSQL and servers in dedicated mode can", e.Name)
}

// vacant checks that a name can be given. A copy that failed gives it back; it is
// returned to be removed first. Call it with naming held.
func (s *Service) vacant(ctx context.Context, actor core.Identity, name string) (old *core.SavedData, err error) {
	all, err := s.Store.AllSavedData(ctx)
	if err != nil {
		return nil, err
	}
	used, err := s.usersOfData(ctx)
	if err != nil {
		return nil, err
	}
	kept := 0
	for _, d := range all {
		if d.Name != name {
			if d.CreatedBy.Same(actor) {
				kept++
			}
			continue
		}
		if d.Ready || used[d.ID].saving || mayDelete(d, actor) != nil {
			return nil, core.Errorf(core.ReasonConflict, "there is saved data named %s already; choose another name, or delete it first", name)
		}
		old = &d
	}
	if kept >= maxSaved && actor.Kind != core.IdentitySystem {
		return nil, core.Errorf(core.ReasonQuotaExceeded, "you keep %d saved copies already; delete one first", kept)
	}
	return old, nil
}

// dataUse is what living environments do with saved data.
type dataUse struct {
	envs    []core.Environment // that start from it
	saving  bool
	loading string // name of one that is about to load it
}

func (s *Service) usersOfData(ctx context.Context) (map[core.EnvID]dataUse, error) {
	envs, err := s.Store.Environments(ctx, false)
	if err != nil {
		return nil, err
	}
	out := map[core.EnvID]dataUse{}
	for _, e := range envs {
		if !e.Alive() {
			continue
		}
		if e.Saving != "" {
			u := out[e.Saving]
			u.saving = true
			out[e.Saving] = u
		}
		if e.Data != "" {
			u := out[e.Data]
			u.envs = append(u.envs, e)
			if e.ResetWanted > e.Applied.DataEpoch {
				u.loading = e.Name
			}
			out[e.Data] = u
		}
	}
	return out, nil
}

func (s *Service) SavedData(ctx context.Context, actor core.Identity) ([]core.SavedDataView, error) {
	if err := caller(actor); err != nil {
		return nil, err
	}
	// The environments come first: a copy that ends in between then shows as
	// saved, while the other order would show it as failed.
	used, err := s.usersOfData(ctx)
	if err != nil {
		return nil, err
	}
	all, err := s.Store.AllSavedData(ctx)
	if err != nil {
		return nil, err
	}
	out := []core.SavedDataView{}
	for _, d := range all {
		v := core.SavedDataView{
			Name: d.Name, State: core.SavedFailed, Problem: d.Problem, From: d.From, CreatedBy: d.CreatedBy, CreatedAt: d.CreatedAt, SizeBytes: d.SizeBytes,
			Dependencies: d.Dependencies(), LeftOut: d.Left, Environments: []string{}, Role: core.RoleReader,
		}
		if v.Dependencies == nil {
			v.Dependencies = []string{}
		}
		switch {
		case d.Ready:
			v.State = core.SavedReady
		case used[d.ID].saving, d.Problem == "" && time.Since(d.CreatedAt) < time.Minute: // the environment learns of it next
			v.State = core.SavedSaving
		}
		for _, e := range used[d.ID].envs {
			v.Environments = append(v.Environments, e.Name)
		}
		slices.Sort(v.Environments)
		if mayDelete(d, actor) == nil {
			v.Role = core.RoleEditor
		}
		out = append(out, v)
	}
	return out, nil
}

// mayDelete follows the rule for environments: people share them, and an agent
// changes only what is its own.
func mayDelete(d core.SavedData, actor core.Identity) error {
	if actor.Kind == core.IdentityAgent && !d.CreatedBy.Same(actor) {
		return core.Errorf(core.ReasonForbidden, "an agent deletes only data that it saved")
	}
	return nil
}

func (s *Service) DeleteSavedData(ctx context.Context, actor core.Identity, name string) error {
	if err := s.changing(actor, false); err != nil {
		return err
	}
	release, err := core.Hold(ctx, s.naming)
	if err != nil {
		return err
	}
	defer release()
	d, err := s.savedNamed(ctx, name)
	if err != nil {
		return err
	}
	if err := mayDelete(d, actor); err != nil {
		return err
	}
	if err := s.dropSaved(ctx, d); err != nil {
		return err
	}
	return s.note(ctx, actor, "Deleted the saved data %s", name)
}

// dropSaved removes saved data from the servers and the store. Call it with
// naming held, so that no environment starts to use it meanwhile. When it fails
// in between, the data stays listed as failed and can be deleted again.
func (s *Service) dropSaved(ctx context.Context, d core.SavedData) error {
	used, err := s.usersOfData(ctx)
	if err != nil {
		return err
	}
	switch u := used[d.ID]; {
	case u.saving:
		return core.Errorf(core.ReasonConflict, "%s is still being saved", d.Name)
	case u.loading != "":
		return core.Errorf(core.ReasonConflict, "the environment %s is about to load %s", u.loading, d.Name)
	}
	if d.Ready {
		d.Ready, d.Problem = false, "It was being deleted"
		if err := s.Store.SaveSavedData(ctx, d); err != nil {
			return err
		}
	}
	for _, e := range used[d.ID].envs {
		_, err := s.Store.UpdateEnvironment(ctx, e.ID, func(e *core.Environment) (*core.Revision, []core.Event, error) {
			if e.Data != d.ID {
				return nil, nil, core.ErrNoChange
			}
			e.Data = ""
			return nil, []core.Event{{Type: "action", Actor: core.SystemIdentity.String(), State: e.State, Message: "The saved data " + d.Name + " is deleted; the next data reset starts empty"}}, nil
		})
		if err != nil {
			return err
		}
	}
	if err := s.Manager.DropSaved(ctx, d.ID); err != nil {
		return err
	}
	return s.Store.DeleteSavedData(ctx, d.ID)
}

func (s *Service) savedNamed(ctx context.Context, name string) (core.SavedData, error) {
	all, err := s.Store.AllSavedData(ctx)
	if err != nil {
		return core.SavedData{}, err
	}
	for _, d := range all {
		if d.Name == name {
			return d, nil
		}
	}
	return core.SavedData{}, core.Errorf(core.ReasonNotFound, "there is no saved data named %s", name)
}

// usable finds saved data that an environment can load; nil for no name.
func (s *Service) usable(ctx context.Context, name string) (*core.SavedData, error) {
	if name == "" {
		return nil, nil
	}
	d, err := s.savedNamed(ctx, name)
	if err != nil {
		return nil, err
	}
	if !d.Ready {
		return nil, core.Errorf(core.ReasonConflict, "the saved data %s is not complete", name)
	}
	return &d, nil
}

// load makes an environment load saved data. It refuses data whose migrations
// the revision lacks, because the services could not work with it.
func (s *Service) load(ctx context.Context, e *core.Environment, rev core.Revision, d *core.SavedData) error {
	e.Data, e.ResetWanted = d.ID, e.Applied.DataEpoch+1
	then := *e
	then.Applied.Migrations, then.Applied.MigratorPin, then.Applied.DataEpoch = d.Migrations, d.MigratorPin, e.ResetWanted
	_, err := s.Resolver.CheckSchema(ctx, then, rev)
	if core.IsReason(err, core.ReasonDataResetRequired) {
		return plan.Newer(d.Name, err)
	}
	return nil // anything else is not about this data; the plan tells it
}

func (s *Service) ResetData(ctx context.Context, actor core.Identity, env string, req core.ResetRequest) (core.ChangeResult, error) {
	if req.Empty && req.Data != "" {
		return core.ChangeResult{}, invalid("choose either saved data or an empty start")
	}
	if req.Data != "" && !req.DryRun {
		release, err := core.Hold(ctx, s.naming) // so that the data is not deleted meanwhile
		if err != nil {
			return core.ChangeResult{}, err
		}
		defer release()
	}
	say := "Asked for a data reset"
	switch {
	case req.Data != "":
		say += " to " + req.Data
	case req.Empty:
		say += " to empty databases"
	}
	return s.on(ctx, env, change{
		actor: actor, cause: core.Cause{Intent: "reset-data"}, say: say, dryRun: req.DryRun, again: true,
		prepare: func(ctx context.Context, e core.Environment, rev core.Revision) (edit, error) {
			if !req.Confirm && !req.DryRun {
				return nil, core.Errorf(core.ReasonConfirmNeeded, "a reset deletes all data of %s%s", e.Name, hits(e, actor))
			}
			data := e.Data
			if req.Empty {
				data = ""
			} else if req.Data != "" {
				d, err := s.usable(ctx, req.Data)
				if err != nil {
					return nil, err
				}
				then := e
				if err := s.load(ctx, &then, rev, d); err != nil {
					return nil, err
				}
				data = d.ID
			}
			return func(e *core.Environment) {
				e.Data, e.ResetWanted, e.Goal = data, e.Applied.DataEpoch+1, core.GoalRunning
			}, nil
		},
	})
}
