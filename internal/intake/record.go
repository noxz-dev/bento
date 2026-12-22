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
	Open     []open     `json:"open,omitempty"`     // commands of every kind without an answer yet, oldest first
	LastEnv  core.EnvID `json:"last_env,omitempty"` // survives closing and reopening the pull request
}

// open is a command that has to be carried out and answered. It is stored
// together with its place in Seen, so a crash neither loses nor repeats it. Only
// one that ends the process between the deed and its record makes bento do it twice.
type open struct {
	Command
	Refusal string       `json:"refusal,omitempty"`
	Thread  string       `json:"thread"`
	By      core.GitUser `json:"by"`
	At      time.Time    `json:"at"`
	Answer  string       `json:"answer,omitempty"` // set when it is carried out and only the reply is missing
}

// recorded is an accepted membership command.
type recorded struct {
	At   string `json:"at"` // see stamp
	Verb Verb   `json:"verb"`
	Name string `json:"name,omitempty"`
}

const stampTime = "2006-01-02T15:04:05.000000000Z"

// stamp orders comments: by time, then by ID. It compares as a string.
func stamp(c core.PRComment) string {
	return c.CreatedAt.UTC().Format(stampTime) + " " + c.ID
}

// Until is the stamp of a moment: every comment written up to then is below it,
// and every later one above. A dismissal keeps it, because the comments that
// were there count no longer, also those that no pass had read yet.
func Until(t time.Time) string { return t.UTC().Format(stampTime) + "~" }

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
	edits := pl.edits
	pl.edits = nil
	_, err := in.Store.UpdatePRRecord(ctx, pl.PRKey, func(rec *core.PRRecord) {
		for _, fn := range edits {
			fn(rec)
		}
	})
	return err
}

// oneTimeLimit is the age after which redeploy and status are ignored, so a
// restored store does not repeat them. Replies follow the same rule.
const oneTimeLimit = time.Hour
