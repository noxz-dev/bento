package intake

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"bento/internal/core"
)

// memory is what the intake keeps about one pull request beside its PRRecord.
// Commands are kept as they were first read, so that editing or deleting an old
// comment changes nothing. Without a memory, for example on a new store, all
// comments are read again from the start.
type memory struct {
	Seen     []string   `json:"seen"` // comment IDs
	Commands []recorded `json:"commands,omitempty"`
	LastEnv  core.EnvID `json:"last_env,omitempty"` // survives closing and reopening the pull request
}

// recorded is an accepted membership command.
type recorded struct {
	At   string `json:"at"` // see stamp
	Verb Verb   `json:"verb"`
	Name string `json:"name,omitempty"`
}

// stamp orders comments: by time, then by ID. It compares as a string.
func stamp(c core.PRComment) string {
	return c.CreatedAt.UTC().Format("2006-01-02T15:04:05.000000000Z") + " " + c.ID
}

// last returns the newest membership command after a stamp.
func (m memory) last(after string) (recorded, bool) {
	for _, c := range slices.Backward(m.Commands) {
		if c.At > after {
			return c, true
		}
	}
	return recorded{}, false
}

func memoryKey(k core.PRKey) string { return "intake-pr:" + k.String() }

func (in *Intake) loadMemory(ctx context.Context, k core.PRKey) (m memory, known bool, err error) {
	raw, ok, err := in.Store.KV(ctx, memoryKey(k))
	if err != nil || !ok || len(raw) == 0 {
		return memory{}, false, err
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return memory{}, false, fmt.Errorf("read %s: %w", memoryKey(k), err)
	}
	return m, true, nil
}

func (in *Intake) saveMemory(ctx context.Context, k core.PRKey, m memory) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return in.Store.SetKV(ctx, memoryKey(k), raw)
}

// change edits the pull request's record. The control service writes the same
// record, so the edits are applied again to a fresh copy when they are saved.
func (pl *pull) change(fn func(*core.PRRecord)) {
	fn(&pl.rec)
	pl.edits = append(pl.edits, fn)
}

func (in *Intake) saveRecord(ctx context.Context, pl *pull) error {
	if len(pl.edits) == 0 {
		return nil
	}
	rec, err := in.Store.PRRecord(ctx, pl.PRKey)
	if err != nil {
		return err
	}
	rec.PRKey = pl.PRKey
	before := rec
	for _, fn := range pl.edits {
		fn(&rec)
	}
	pl.edits = nil
	if rec == before {
		return nil
	}
	return in.Store.SavePRRecord(ctx, rec)
}

// oneTimeLimit is the age after which redeploy and status are ignored, so a
// restored store does not repeat them. Replies follow the same rule.
const oneTimeLimit = time.Hour
