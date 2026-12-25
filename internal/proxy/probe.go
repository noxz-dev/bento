package proxy

import (
	"context"
	"errors"
	"net/http"
	"time"

	"bento/internal/core"
	"bento/internal/reconciler"
	"bento/internal/urls"
)

const probeTimeout = 15 * time.Second

var _ reconciler.Prober = (*Proxy)(nil)

// Probe sends one request to a component the way a visitor's request travels: by
// the route table and the proxy's own transport. Any answer of the component
// counts. The proxy's pages cannot be mistaken for one, because they are written
// where the transport fails.
func (p *Proxy) Probe(ctx context.Context, e core.Environment, component string, expose core.Expose) error {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	failed := func(cause error, format string, a ...any) error {
		err := core.Wrap(core.ReasonRouteFailed, cause, format, a...)
		err.Component = component
		return err
	}
	// Reading the store also puts the newest routes into the table, before
	// anybody hears that the environment is ready.
	s, err := p.table.fresh(ctx, e.Name)
	if err != nil {
		return err
	}
	rt, ok := s.routes[expose.Name]
	if !ok || s.env.ID != e.ID || rt.component != component || !s.forwards() {
		return failed(nil, "the edge proxy has no route from %q to %s", expose.Name, component)
	}
	public := urls.Environment(p.Config, expose.Name, e.Name)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, public+"/", nil)
	if err != nil {
		return failed(err, "the address %s is not valid", public)
	}
	req.Host = req.URL.Host
	req.URL.Scheme, req.URL.Host = "http", target{s, rt, nil}.address()
	req.Header.Set("User-Agent", "bento-probe")
	req.Header.Set("X-Forwarded-Host", req.Host)
	req.Header.Set("X-Forwarded-Proto", p.sites.Scheme)
	res, err := p.reverse.Transport.RoundTrip(req)
	if err != nil {
		if e, ok := errors.AsType[*core.Error](err); ok && e.Reason == core.ReasonRunnerUnavailable {
			return e
		}
		return failed(err, "%s does not answer at %s", component, public)
	}
	return res.Body.Close()
}
