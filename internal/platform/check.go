package platform

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"bento/internal/config"
	"bento/internal/core"
)

type target struct {
	name    string
	managed bool // may still be starting after an apply
	check   func(ctx context.Context) error
}

func (p *Platform) targets() []target {
	cat, cfg := p.Central(), p.Config()
	var out []target
	for _, name := range slices.Sorted(maps.Keys(cat.Dependencies)) {
		dep := cat.Dependencies[name]
		if !slices.Contains(dep.Modes, core.ModeShared) {
			continue
		}
		out = append(out, target{name, managedServer(dep), func(ctx context.Context) error {
			d, err := p.Drivers.Shared(ctx, dep)
			if err != nil {
				return err
			}
			defer d.Close()
			return d.Check(ctx)
		}})
	}
	shared := cat.Shared()
	for _, name := range slices.Sorted(maps.Keys(shared)) {
		if d := shared[name]; d.Shared != nil {
			out = append(out, target{name, managedService(d), func(ctx context.Context) error { return p.Probe(ctx, d, address(cfg, name, d)) }})
		}
	}
	return out
}

// address is where the control process reaches a shared service. The platform
// project publishes its own on the bind address of this host.
func address(cfg *config.Config, name string, d core.Descriptor) string {
	if d.Shared.URL != "" {
		return strings.TrimSuffix(d.Shared.URL, "/")
	}
	bind := cfg.Shared.Bind
	if bind == "" {
		bind = "172.17.0.1"
		if runtime.GOOS == "darwin" {
			bind = "127.0.0.1"
		}
	}
	port := d.Shared.Port
	if published := cfg.Shared.Ports[name][port]; published != 0 {
		port = published
	}
	return "http://" + net.JoinHostPort(bind, strconv.Itoa(port))
}

// check asks everything shared once, all at the same time. After an apply it
// repeats that for what bento manages until it answers or the time is over.
func (p *Platform) check(ctx context.Context, started bool) error {
	deadline := time.Now().Add(startTimeout)
	targets := p.targets()
	results := map[string]error{}
	pending := targets
	for {
		errs := make([]error, len(pending))
		var g errgroup.Group
		for i, t := range pending {
			g.Go(func() error {
				ctx, cancel := context.WithTimeout(ctx, checkTimeout)
				defer cancel()
				errs[i] = t.check(ctx)
				return nil
			})
		}
		_ = g.Wait()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var again []target
		for i, t := range pending {
			results[t.name] = errs[i]
			if errs[i] != nil && t.managed && p.runs[t.name] { // one without an image waits for the next pass
				again = append(again, t)
			}
		}
		if !started || len(again) == 0 || time.Now().After(deadline) {
			break
		}
		p.answered(targets, results)
		pending = again
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(startPoll):
		}
	}

	now, health := time.Now(), map[string]core.SharedHealth{}
	var errs []error
	for _, t := range targets {
		h := core.SharedHealth{OK: true, At: now}
		if err := results[t.name]; err != nil {
			h.OK, h.Message = false, err.Error()
			errs = append(errs, fmt.Errorf("%s: %w", t.name, err))
		}
		health[t.name] = h
	}
	p.mu.Lock()
	p.health = health
	p.mu.Unlock()
	return errors.Join(errs...)
}

// answered publishes the servers that answer while others still start. A failure
// is news only once the wait is over.
func (p *Platform) answered(targets []target, results map[string]error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	health := maps.Clone(p.health)
	if health == nil {
		health = map[string]core.SharedHealth{}
	}
	for _, t := range targets {
		if err, checked := results[t.name]; checked && err == nil {
			health[t.name] = core.SharedHealth{OK: true, At: time.Now()}
		}
	}
	p.health = health
}

var probeClient = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// probeHTTP asks the health path of a service, which has to succeed. Without
// one, every answer except a server error counts.
func probeHTTP(ctx context.Context, d core.Descriptor, address string) error {
	path, limit := "/", http.StatusInternalServerError
	if d.Health != nil && d.Health.HTTP != "" {
		path, limit = d.Health.HTTP, http.StatusBadRequest
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address+path, nil)
	if err != nil {
		return err
	}
	res, err := probeClient.Do(req)
	if err != nil {
		return core.Wrap(core.ReasonSharedServerDown, err, "%s does not answer", d.Component)
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10)) // lets the connection be used again
	if res.StatusCode >= limit {
		return core.Errorf(core.ReasonSharedServerDown, "%s answers %s with %s", d.Component, path, res.Status)
	}
	return nil
}
