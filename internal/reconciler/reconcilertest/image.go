package reconcilertest

import (
	"context"
	"slices"
	"time"

	"golang.org/x/sync/errgroup"

	"bento/internal/core"
)

// PullTakes sets how long a host pulls the image of a component. Without it the
// image is there at once.
func (w *World) PullTakes(component string, d time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.pulling[w.Central().Components[component].Image] = d
}

func (h *Host) Fetch(ctx context.Context, req core.FetchRequest) error {
	if err := h.available(ctx); err != nil {
		return err
	}
	h.mu.Lock()
	old := h.old
	if req.Keep && !old {
		h.kept = req.Images
	}
	h.mu.Unlock()
	if old {
		return core.Errorf(core.ReasonInvalidRequest, "unknown method %q", "fetch")
	}
	var g errgroup.Group
	g.SetLimit(3)
	for _, image := range req.Images {
		g.Go(func() error { return h.pull(ctx, image) })
	}
	return g.Wait()
}

// pull waits until an image is on the host. Whoever needs it first starts the
// pull, and the others share it.
func (h *Host) pull(ctx context.Context, image any) error {
	ref, _ := image.(string)
	h.w.mu.Lock()
	d := h.w.pulling[core.ImageRepository(ref)]
	h.w.mu.Unlock()
	h.mu.Lock()
	there := h.images[ref]
	if there == nil {
		there = make(chan struct{})
		if h.images == nil {
			h.images = map[string]chan struct{}{}
		}
		h.images[ref] = there
		h.pulls = append(h.pulls, ref)
		if d == 0 {
			close(there)
		} else {
			h.w.life.Go(func() {
				defer close(there)
				select {
				case <-time.After(d):
				case <-h.w.end:
				}
			})
		}
	}
	h.mu.Unlock()
	select {
	case <-there:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Kept lists the images that the host was asked to keep.
func (h *Host) Kept() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.kept)
}

// Pulls lists the images that the host pulled, in their order.
func (h *Host) Pulls() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.pulls)
}

// Outdated makes the runner one that does not know Fetch.
func (h *Host) Outdated() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.old = true
}
