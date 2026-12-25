package control

import (
	"context"
	"errors"
	"time"

	"bento/internal/core"
)

// Arrange makes an environment consist of exactly these layers: it creates it
// or replaces what it had. again runs the plan also when nothing differs. Local
// mode uses it, where one person decides about everything at once.
func (s *Service) Arrange(ctx context.Context, actor core.Identity, name string, l core.Layers, again bool) (core.ChangeResult, error) {
	set := func(e *core.Environment) {
		e.Layers.Baseline, e.Layers.Overrides, e.Layers.Dependencies = l.Baseline, l.Overrides, l.Dependencies
	}
	for range attempts {
		e, err := s.holder(ctx, name)
		if err != nil {
			return core.ChangeResult{}, err
		}
		if e != nil {
			_, res, err := s.change(ctx, e.ID, change{
				actor: actor, cause: core.Cause{Actor: actor.String(), Intent: "up"}, say: "Brought up", again: again,
				prepare: always(func(e *core.Environment) {
					set(e)
					if again {
						e.Goal = core.GoalRunning
					}
				}),
			})
			return res, err
		}
		res, err := s.create(ctx, newborn{
			name: name, creator: actor, cause: core.Cause{Actor: actor.String(), Intent: "create"}, say: "Created",
			layers: func(_ context.Context, empty core.Environment) (core.Layers, error) {
				set(&empty)
				return empty.Layers, nil
			},
			expires: func(time.Time) (*time.Time, error) { return nil, nil },
		})
		if !errors.Is(err, errTaken) {
			return res, err
		}
	}
	return core.ChangeResult{}, core.Errorf(core.ReasonConflict, "the environment changes too often; repeat the request")
}
