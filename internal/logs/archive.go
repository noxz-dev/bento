// Package logs keeps the output of containers in blob storage, so that it can
// still be read when the container's host does not have it any more.
//
// One chunk is one blob: logs/<name>-<id>/<instance>/<time of its first line>-<hash>.jsonl.gz.
// The key depends only on the content, so a chunk that arrives twice is stored once.
package logs

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"sync"

	"bento/internal/core"
)

// Root is the blob directory below which everything of this package lies.
const Root = "logs/"

// Prefix is the blob directory of an environment, for its logs and job reports.
// With an empty ID it is that of the platform project.
func Prefix(name string, id core.EnvID) string {
	if id == "" {
		return Root + core.PlatformProject + "/"
	}
	return Root + core.LogPrefix(name, id) + "/"
}

// ReportKey is where the report file of a job run is kept.
func ReportKey(name string, id core.EnvID, run, file string) string {
	return Prefix(name, id) + "reports/" + run + "/" + file
}

// instanceRE keeps an instance ID that a host sends from leaving its directory.
var instanceRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

// Archive stores what the runners captured. Its method LogChunk completes
// core.RunnerEvents beside reconciler.Manager.
type Archive struct {
	Store   core.Store
	Blobs   core.BlobStore
	Refused *Refused // may be nil

	mu    sync.Mutex
	known map[string]entry // running instances; an ended one is forgotten
}

type entry struct {
	name string // of the environment
	env  core.EnvID
}

// LogChunk archives lines of one container start. A call without lines
// announces the instance or its end.
func (a *Archive) LogChunk(ctx context.Context, host core.HostID, inst core.LogInstance, lines []core.LogLine) error {
	if !instanceRE.MatchString(inst.ID) || inst.ID == "reports" {
		return core.Errorf(core.ReasonInvalidRequest, "the log instance %q is not valid", inst.ID)
	}
	inst.Host = host
	a.mu.Lock()
	seen, known := a.known[inst.ID]
	a.mu.Unlock()
	if known && seen.env != inst.Env {
		return core.Errorf(core.ReasonInvalidRequest, "the log instance %s belongs to another environment", inst.ID)
	}
	if !known && inst.Env != "" {
		e, err := a.Store.Environment(ctx, inst.Env)
		if core.IsReason(err, core.ReasonNotFound) {
			return nil // its history was pruned; the runner must not repeat this for ever
		}
		if err != nil {
			return err
		}
		seen = entry{e.Name, e.ID}
	}
	if !known || inst.EndedAt != nil {
		if err := a.Store.SaveLogInstance(ctx, inst); err != nil {
			return err
		}
		a.remember(inst, seen)
	}
	if len(lines) == 0 {
		return nil
	}
	if a.Refused != nil && inst.Component == core.GateService && inst.Env != "" {
		a.Refused.scan(seen.name, lines)
	}
	raw, err := encode(lines)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(raw)
	key := fmt.Sprintf("%s%s/%020d-%s.jsonl.gz", Prefix(seen.name, inst.Env), inst.ID, max(lines[0].At.UnixNano(), 0), hex.EncodeToString(sum[:4]))
	return a.Blobs.Put(ctx, key, bytes.NewReader(raw), int64(len(raw)))
}

func (a *Archive) remember(inst core.LogInstance, e entry) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if inst.EndedAt != nil {
		delete(a.known, inst.ID)
		return
	}
	if a.known == nil {
		a.known = map[string]entry{}
	}
	a.known[inst.ID] = e
}

func encode(lines []core.LogLine) ([]byte, error) {
	var buf bytes.Buffer
	z := gzip.NewWriter(&buf)
	enc := json.NewEncoder(z)
	for _, l := range lines {
		if err := enc.Encode(l); err != nil {
			return nil, err
		}
	}
	err := z.Close()
	return buf.Bytes(), err
}
