package local

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"bento/internal/client"
	"bento/internal/core"
	"bento/internal/local/bundle"
	"bento/internal/provider/checkout"
)

// operations are those of the background process, and what only the side of the
// commands can answer: it has the login at the Bento server.
type operations struct {
	*client.Client
	m *machine

	mu     sync.Mutex
	tokens map[string]core.Login // by server
}

func (m *machine) operations() *operations {
	return &operations{Client: m.client(), m: m, tokens: map[string]core.Login{}}
}

func (o *operations) List(ctx context.Context, id core.Identity) ([]core.Summary, error) {
	if names, err := o.m.home.names(); err != nil || len(names) == 0 {
		return []core.Summary{}, err // no reason to start anything
	}
	return o.Client.List(ctx, id)
}

func (o *operations) Describe(ctx context.Context, id core.Identity, env string) (core.Status, error) {
	st, err := o.Client.Describe(ctx, id, env)
	if err == nil {
		o.signIn(ctx, &st)
	}
	return st, err
}

func (o *operations) Wait(ctx context.Context, id core.Identity, env string, req core.WaitRequest) (core.WaitResult, error) {
	res, err := o.Client.Wait(ctx, id, env, req)
	if err == nil && res.Done {
		o.signIn(ctx, &res.Status)
	}
	return res, err
}

// tokenWait: a server that does not answer must not hold up the status.
const tokenWait = 5 * time.Second

// signIn adds the token for the test identity, when the environment uses a
// shared service and the server can be reached.
func (o *operations) signIn(ctx context.Context, st *core.Status) {
	s, err := o.m.home.spec(st.Name)
	if err != nil || s.Server == "" || !s.Bundle.TestToken {
		return
	}
	shared := s.Bundle.Catalog.Shared()
	if !slices.ContainsFunc(slices.Collect(maps.Keys(st.Dependencies)), func(d string) bool { _, ok := shared[d]; return ok }) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, tokenWait)
	defer cancel()
	l, err := o.token(ctx, s)
	if err != nil {
		slog.Debug("no test token", "error", err)
		return
	}
	if st.Login == nil {
		st.Login = &core.Login{}
	}
	st.Login.Token, st.Login.ExpiresAt = l.Token, l.ExpiresAt
}

func (o *operations) token(ctx context.Context, s Spec) (core.Login, error) {
	if s.Server == "" {
		return core.Login{}, core.Errorf(core.ReasonInvalidRequest, "a test token comes from a Bento server, and %s was made from a catalog file", s.Name)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if l, ok := o.tokens[s.Server]; ok && l.ExpiresAt != nil && time.Until(*l.ExpiresAt) > time.Minute {
		return l, nil
	}
	_, server, err := o.m.app.Server(s.Server)
	if err != nil {
		return core.Login{}, err
	}
	l, err := server.TestToken(ctx)
	if err == nil {
		o.tokens[s.Server] = l
	}
	return l, err
}

// Catalog is the platform as the environment of this checkout has it, or as the
// server has it now when there is none yet.
func (o *operations) Catalog(ctx context.Context, _ core.Identity) (core.CatalogView, error) {
	specs, err := o.m.home.specs()
	if err != nil {
		return core.CatalogView{}, err
	}
	var s Spec
	if here, err := checkout.Open(ctx, o.m.app.Dir); err == nil {
		s, _ = ofCheckout(specs, here.Dir)
	}
	if s.Name == "" && len(specs) > 0 {
		s = specs[0]
	}
	if s.Name == "" {
		_, server, err := o.m.app.Server("")
		if err != nil {
			return core.CatalogView{}, err
		}
		if s.Bundle, err = server.Bundle(ctx, ""); err != nil {
			return core.CatalogView{}, err
		}
	}
	return catalogView(ctx, s)
}

func catalogView(ctx context.Context, s Spec) (core.CatalogView, error) {
	all, err := s.platform(ctx)
	if err != nil {
		return core.CatalogView{}, err
	}
	for name, d := range s.Bundle.Catalog.Shared() {
		if _, own := all[name]; !own {
			all[name] = d
		}
	}
	v := core.CatalogView{Components: all, Dependencies: s.Bundle.Catalog.Dependencies, Limits: map[string]core.Limit{}, BaseDomain: "localhost"}
	for name := range all {
		v.Limits[name] = limitOf(s.Bundle.Limits, name)
	}
	return v, nil
}

func limitOf(l bundle.Limits, name string) core.Limit {
	if own, ok := l.Components[name]; ok {
		return own.Limit
	}
	return l.Default.Limit
}
