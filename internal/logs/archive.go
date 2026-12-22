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
	"log/slog"
	"regexp"
	"slices"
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
	inst core.LogInstance
}

// LogChunk archives lines of one container start. A call without lines
// announces the instance or its end. A known instance is taken from the host
// that announced it, also after its environment moved away; a new one only from
// the host the environment is on. The rest is dropped without an error, because
// a runner repeats what fails.
func (a *Archive) LogChunk(ctx context.Context, host core.HostID, inst core.LogInstance, lines []core.LogLine) error {
	if !instanceRE.MatchString(inst.ID) || inst.ID == "reports" {
		return core.Errorf(core.ReasonInvalidRequest, "the log instance %q is not valid", inst.ID)
	}
	inst.Host = host
	a.mu.Lock()
	seen, known := a.known[inst.ID]
	a.mu.Unlock()
	if known && (seen.inst.Env != inst.Env || seen.inst.Host != host || seen.inst.Component != inst.Component) {
		return core.Errorf(core.ReasonInvalidRequest, "the log instance %s belongs to another container", inst.ID)
	}
	if !known {
		var err error
		if seen, err = a.admit(ctx, inst); err != nil || seen.inst.ID == "" {
			return err
		}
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

// admit decides about an instance that this process has not seen yet. The entry
// is empty when its lines are to be dropped.
func (a *Archive) admit(ctx context.Context, inst core.LogInstance) (entry, error) {
	drop := func(why string) (entry, error) {
		slog.Warn("log lines dropped", "host", inst.Host, "environment", inst.Env, "component", inst.Component, "instance", inst.ID, "reason", why)
		return entry{}, nil
	}
	if inst.Env == "" {
		hosts, err := a.Store.Hosts(ctx)
		if err != nil {
			return entry{}, err
		}
		i := slices.IndexFunc(hosts, func(h core.Host) bool { return h.ID == inst.Host })
		if i < 0 {
			return entry{}, core.Errorf(core.ReasonNotFound, "host %s is not known yet", inst.Host)
		}
		if !hosts[i].Platform {
			return drop("the host does not run the platform project")
		}
		return entry{inst: inst}, nil
	}
	e, err := a.Store.Environment(ctx, inst.Env)
	if core.IsReason(err, core.ReasonNotFound) {
		return entry{}, nil // its history was pruned
	}
	if err != nil {
		return entry{}, err
	}
	if e.Host != inst.Host {
		old, err := a.Store.LogInstances(ctx, inst.Env, inst.Component)
		if err != nil {
			return entry{}, err
		}
		if !slices.ContainsFunc(old, func(l core.LogInstance) bool { return l.ID == inst.ID && l.Host == inst.Host }) {
			return drop("the environment is on another host")
		}
	}
	return entry{e.Name, inst}, nil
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
