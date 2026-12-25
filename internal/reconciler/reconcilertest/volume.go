package reconcilertest

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"strings"

	"bento/internal/core"
	"bento/internal/driver/fake"
)

// archive is what a volume looks like on its way to another host or the bucket.
type archive struct {
	Server fake.Image
	Marks  map[string]map[string]string // by database incarnation, without the server
}

// Prepare notes the project, which the host then reports.
func (h *Host) Prepare(ctx context.Context, p core.Project) error {
	return h.volume(ctx, "prepare", p.Name, "", func(*project, string) error { return nil })
}

func (h *Host) ReadVolume(ctx context.Context, name, volume string, w io.Writer) error {
	return h.volume(ctx, "read volume", name, volume, func(p *project, server string) error {
		dep := strings.TrimSuffix(volume, "-data")
		if !h.w.Servers.Has(server) {
			return core.Errorf(core.ReasonNotFound, "there is no volume %s", volume)
		}
		if c := p.containers[dep]; c != nil && !c.stopped {
			return core.Errorf(core.ReasonConflict, "volume %s is in use", volume)
		}
		out := archive{Server: h.w.Servers.Server(server).Image(), Marks: map[string]map[string]string{}}
		h.w.mu.Lock()
		for key, marks := range h.w.marks {
			if rest, ok := strings.CutPrefix(key, server+"|"); ok {
				out.Marks[rest] = maps.Clone(marks)
			}
		}
		h.w.mu.Unlock()
		raw, err := json.Marshal(out)
		if err != nil {
			return err
		}
		for len(raw) > 0 { // in pieces, so that a copy can break in the middle
			n := min(len(raw), 64)
			if _, err := w.Write(raw[:n]); err != nil {
				return err
			}
			raw = raw[n:]
		}
		return nil
	})
}

func (h *Host) WriteVolume(ctx context.Context, name, volume string, r io.Reader) error {
	return h.volume(ctx, "write volume", name, volume, func(p *project, server string) error {
		delete(p.containers, strings.TrimSuffix(volume, "-data"))
		h.w.forgetServer(server)
		if h.w.breaks() {
			io.CopyN(io.Discard, r, 10)
			return core.Errorf(core.ReasonRunnerUnavailable, "the connection was lost during a transfer")
		}
		raw, err := io.ReadAll(r)
		if err != nil {
			return err
		}
		var in archive
		if err := json.Unmarshal(raw, &in); err != nil {
			return err
		}
		h.w.Servers.Load(server, in.Server)
		h.w.mu.Lock()
		defer h.w.mu.Unlock()
		for rest, marks := range in.Marks {
			h.w.marks[server+"|"+rest] = maps.Clone(marks)
		}
		return nil
	})
}

func (h *Host) RemoveVolume(ctx context.Context, name, volume string) error {
	return h.volume(ctx, "remove volume", name, volume, func(p *project, server string) error {
		delete(p.containers, strings.TrimSuffix(volume, "-data"))
		h.w.forgetServer(server)
		return nil
	})
}

// volume runs a call. do does not hold h.mu while it copies, because the other
// end of the copy may be this host.
func (h *Host) volume(ctx context.Context, op, name, volume string, do func(p *project, server string) error) error {
	done, err := h.w.call(ctx, op)
	if err != nil {
		return err
	}
	if err := h.available(ctx); err != nil {
		return err
	}
	env, _ := h.w.Config.Naming().ParseID(name)
	h.mu.Lock()
	p := h.projects[name]
	if p == nil {
		p = h.newProject(name, env)
	}
	h.mu.Unlock()
	seen := Call{Op: op, Env: env, Host: h.Info.ID, Name: name}
	if h.w.before(&seen) {
		return done()
	}
	if seen.Err = do(p, dedicatedServer(env, strings.TrimSuffix(volume, "-data"), h.Info.ID)); seen.Err == nil && ctx.Err() != nil {
		seen.Err = ctx.Err()
	}
	h.w.note(op, env, volume)
	h.w.after(seen)
	if seen.Err != nil {
		return seen.Err
	}
	return done()
}

// FailVolumes makes the next writes of a volume break in the middle.
func (w *World) FailVolumes(n int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.breakVolumes = n
}

func (w *World) breaks() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.breakVolumes == 0 {
		return false
	}
	w.breakVolumes--
	return true
}
