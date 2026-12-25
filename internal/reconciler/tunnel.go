package reconciler

import (
	"context"
	"net"
	"slices"
	"time"

	"bento/internal/core"
	"bento/internal/protocol"
)

const sharedDialTimeout = 8 * time.Second // the gate waits for ten

// remote reports whether a host is known and does not run the shared servers.
func (m *Manager) remote(id core.HostID) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	h := m.hosts[id]
	return h != nil && !h.Platform
}

// sleeps reports whether the runner of a host can let services sleep. One that
// is too old runs them all the time. Without a host, it is about all of them.
func (m *Manager) sleeps(id core.HostID) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if h := m.hosts[id]; h != nil {
		return h.Sleeps
	}
	for _, h := range m.hosts {
		if !h.Sleeps {
			return false
		}
	}
	return true
}

// DialShared connects an environment on another host to a managed shared server
// or service. The runner's word is not enough for anything here: the environment
// has to be placed on its host and has to use the server, and the address comes
// from the config.
func (m *Manager) DialShared(ctx context.Context, host core.HostID, d protocol.DialShared) (net.Conn, error) {
	refused := core.Errorf(core.ReasonForbidden, "environment %s on host %s has no access to %s:%d", d.Env, host, d.Name, d.Port)
	e, err := m.Store.Environment(ctx, d.Env)
	if core.IsReason(err, core.ReasonNotFound) || err == nil && e.Host != host {
		return nil, refused
	}
	if err != nil {
		return nil, err
	}
	// During an update the containers of both revisions are there.
	uses := false
	for _, number := range slices.Compact([]int{e.Revision, e.Applied.StartedRev}) {
		if number == 0 || uses {
			continue
		}
		rev, err := m.Store.Revision(ctx, e.ID, number)
		if err != nil {
			return nil, err
		}
		uses = usesShared(rev, m.Central(), d.Name, d.Port)
	}
	if !uses {
		return nil, refused
	}
	ctx, cancel := context.WithTimeout(ctx, sharedDialTimeout)
	defer cancel()
	c, err := (&net.Dialer{}).DialContext(ctx, "tcp", m.Config().Shared.ServerAddress(d.Name, d.Port))
	if err != nil {
		return nil, core.Wrap(core.ReasonSharedServerDown, err, "%s does not answer", d.Name)
	}
	return c, nil
}

// usesShared follows what the renderer puts behind a gate.
func usesShared(rev core.Revision, cat core.Catalog, name string, port int) bool {
	if rev.Dependencies[name] == core.ModeDedicated {
		return false
	}
	dep, isServer := cat.Dependencies[name]
	service := cat.Components[name].Shared
	for _, c := range rev.Descriptors {
		if _, needs := c.Needs.Dependencies[name]; needs && isServer && dep.Server == nil && slices.Contains(dep.Ports, port) {
			return true
		}
		if slices.Contains(c.Needs.Shared, name) && service != nil && service.URL == "" && port == service.Port {
			return true
		}
	}
	return false
}
