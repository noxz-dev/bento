// Package engine holds what every driver and the fake share: resource names,
// the values handed to services, and how a server is reached.
package engine

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/url"
	"slices"
	"strconv"
	"syscall"

	"bento/internal/core"
)

// maxNameLen is the shortest limit among the engines, that of PostgreSQL and MongoDB.
const maxNameLen = 63

// Server is one stateful server as one installation sees it.
type Server struct {
	core.Naming
	Dep    core.Dependency
	Target core.ServerTarget
}

// Databases returns the engine names of the tenant's databases. A name that
// ParseID cannot read back is refused, because Remove and the sweep would never find it.
func (s Server) Databases(t core.Tenant) ([]string, error) {
	names := make([]string, 0, len(t.Databases))
	for _, db := range t.Databases {
		name := s.Database(t.Env, db)
		if !s.Owns(t.Env, name) || len(name) > maxNameLen {
			return nil, core.Errorf(core.ReasonCatalogInvalid, "%s: database name %q must consist of lowercase letters, digits and underscores, and may have at most %d characters",
				s.Dep.Name, db, maxNameLen-len(s.Database(t.Env, "")))
		}
		names = append(names, name)
	}
	return names, nil
}

// Owns reports whether the resource belongs to that environment of this installation.
func (s Server) Owns(env core.EnvID, resource string) bool {
	id, ok := s.ParseID(resource)
	return ok && id == env
}

// Tenancy reports a resource of this installation, whichever environment it belongs to.
func (s Server) Tenancy(resource string, size int64) (core.Tenancy, bool) {
	id, ok := s.ParseID(resource)
	return core.Tenancy{Env: id, Resource: resource, SizeBytes: size}, ok
}

// Outputs are the template values of the dependency, see core.Driver.
func (s Server) Outputs(host string, t core.Tenant) map[string]core.Value {
	user := s.User(t.Env)
	link := func(scheme string, port int, path string, query url.Values) core.Value {
		u := url.URL{
			Scheme: scheme, User: url.UserPassword(user, t.Password),
			Host: net.JoinHostPort(host, strconv.Itoa(port)), Path: "/" + path, RawQuery: query.Encode(),
		}
		return core.Value{V: u.String(), Sensitive: true}
	}
	main := s.MainPort()
	out := map[string]core.Value{
		"host":     {V: host},
		"port":     {V: strconv.Itoa(main)},
		"user":     {V: user},
		"password": {V: t.Password, Sensitive: true},
	}
	if s.Dep.Engine == core.EngineRabbitMQ {
		vhost := s.Vhost(t.Env)
		out["vhost"] = core.Value{V: vhost}
		out["url"] = link(s.pick("amqp", "amqps"), main, vhost, nil)
		return out
	}
	for _, db := range t.Databases {
		name := s.Database(t.Env, db)
		out[db+".name"] = core.Value{V: name}
		switch s.Dep.Engine {
		case core.EnginePostgres:
			out[db+".url"] = link("postgres", main, name, url.Values{"sslmode": {s.pick("disable", "require")}})
		case core.EngineMongoDB:
			// A replica set advertises an address that does not exist inside an environment.
			q := url.Values{"authSource": {"admin"}, "directConnection": {"true"}}
			if s.Target.TLS {
				q.Set("tls", "true")
			}
			out[db+".url"] = link("mongodb", main, name, q)
		case core.EngineClickHouse:
			web, native := s.ClickHousePorts()
			var q url.Values
			if s.Target.TLS {
				q = url.Values{"secure": {"true"}}
			}
			out[db+".url"] = link(s.pick("http", "https"), web, name, nil)
			out[db+".native_url"] = link("clickhouse", native, name, q)
		}
	}
	if len(t.Databases) == 1 {
		out["url"] = out[t.Databases[0]+".url"]
	}
	return out
}

func (s Server) pick(plain, secure string) string {
	if s.Target.TLS {
		return secure
	}
	return plain
}

// MainPort is the first declared port, or the engine's usual one.
func (s Server) MainPort() int {
	if len(s.Dep.Ports) > 0 {
		return s.Dep.Ports[0]
	}
	switch s.Dep.Engine {
	case core.EnginePostgres:
		return 5432
	case core.EngineMongoDB:
		return 27017
	case core.EngineClickHouse:
		web, _ := s.ClickHousePorts()
		return web
	default:
		if s.Target.TLS {
			return 5671
		}
		return 5672
	}
}

// ClickHousePorts tells the HTTP and the native port apart. The usual numbers
// decide, in any order; unusual ones are read as HTTP first, native second.
func (s Server) ClickHousePorts() (web, native int) {
	usualWeb, usualNative := []int{8123, 8443}, []int{9000, 9440}
	var rest []int
	for _, p := range s.Dep.Ports {
		switch {
		case web == 0 && slices.Contains(usualWeb, p):
			web = p
		case native == 0 && slices.Contains(usualNative, p):
			native = p
		default:
			rest = append(rest, p)
		}
	}
	take := func(usual []int) int {
		if len(rest) > 0 {
			p := rest[0]
			rest = rest[1:]
			return p
		}
		if s.Target.TLS {
			return usual[1]
		}
		return usual[0]
	}
	if web == 0 {
		web = take(usualWeb)
	}
	if native == 0 {
		native = take(usualNative)
	}
	return web, native
}

// Dial connects to an address from Target.Addr, without TLS.
func (s Server) Dial(ctx context.Context, network, addr string) (net.Conn, error) {
	if s.Target.Dial == nil {
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	return s.Target.Dial(ctx, network, addr)
}

// TLS returns nil for a plain server. addr gives the name the certificate must contain.
func (s Server) TLS(addr string) (*tls.Config, error) {
	if !s.Target.TLS {
		return nil, nil
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, core.Wrap(core.ReasonCatalogInvalid, err, "%s: bad server address %q", s.Dep.Name, addr)
	}
	cfg := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	if len(s.Target.CA) > 0 {
		cfg.RootCAs = x509.NewCertPool()
		if !cfg.RootCAs.AppendCertsFromPEM(s.Target.CA) {
			return nil, core.Errorf(core.ReasonCatalogInvalid, "%s: the CA file holds no PEM certificate", s.Dep.Name)
		}
	}
	return cfg, nil
}

// Down reports that the server cannot be reached or refuses the admin login.
func (s Server) Down(err error) error {
	if core.IsReason(err, core.ReasonSharedServerDown) {
		return err
	}
	return core.Wrap(core.ReasonSharedServerDown, err, "%s: the server does not answer or refuses the admin login", s.Dep.Name)
}

// Fail gives err a reason. Lost connections count as a server that is down.
func (s Server) Fail(err error, doing string) error {
	if err == nil {
		return nil
	}
	if e, ok := errors.AsType[*core.Error](err); ok {
		return e
	}
	if lostConnection(err) {
		return s.Down(err)
	}
	return core.Wrap(core.ReasonProvisionFailed, err, "%s: could not %s", s.Dep.Name, doing)
}

func lostConnection(err error) bool {
	if _, ok := errors.AsType[net.Error](err); ok {
		return true
	}
	for _, e := range []error{io.EOF, io.ErrUnexpectedEOF, io.ErrClosedPipe, net.ErrClosed, syscall.ECONNRESET, syscall.EPIPE, context.DeadlineExceeded} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}
