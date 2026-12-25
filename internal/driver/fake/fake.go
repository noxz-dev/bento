// Package fake holds in-memory servers behind core.DriverFactory for the
// simulator. It passes the same contract as the real engines.
package fake

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"sync"

	"bento/internal/core"
	"bento/internal/driver/internal/engine"
)

type Op string

const (
	OpCreate Op = "create"
	OpCheck  Op = "check"
	OpReset  Op = "reset"
	OpRemove Op = "remove"
	OpRotate Op = "rotate"
	OpList   Op = "list"
	OpCopy   Op = "copy"
)

var (
	ErrLogin     = errors.New("login refused")
	ErrLoggedOut = errors.New("connection closed by the server")
	ErrDenied    = errors.New("permission denied")
)

// Factory opens drivers on named servers.
type Factory struct {
	// ServerName says which server a target means. The default is the
	// dependency's name, which puts all environments on one server. Set it
	// before the first Open to tell dedicated servers apart.
	ServerName func(core.Dependency, core.ServerTarget) string

	naming  core.Naming
	mu      sync.Mutex
	servers map[string]*Server
}

func New(n core.Naming) *Factory { return NewOn(n, map[string]*Server{}) }

// NewOn returns the factory of another installation, or of a restarted one, on existing servers.
func NewOn(n core.Naming, servers map[string]*Server) *Factory {
	return &Factory{naming: n, servers: maps.Clone(servers)}
}

// Open never dials the target; use Server.SetDown for a server that is unreachable.
func (f *Factory) Open(ctx context.Context, dep core.Dependency, target core.ServerTarget) (core.Driver, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	name := dep.Name
	if f.ServerName != nil {
		name = f.ServerName(dep, target)
	}
	return f.Server(name).open(engine.Server{Naming: f.naming, Dep: dep, Target: target}), nil
}

// Server returns the server of that name and creates it when needed.
func (f *Factory) Server(name string) *Server {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.servers[name]
	if !ok {
		s = &Server{accounts: map[string]*account{}, stores: map[string]*store{}, created: map[string]int{}, faults: map[Op][]int{}}
		f.servers[name] = s
	}
	return s
}

// Servers lists the names in order.
func (f *Factory) Servers() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Sorted(maps.Keys(f.servers))
}

// Delete forgets a server with all its data, like the volume of a dedicated one.
func (f *Factory) Delete(name string) {
	f.mu.Lock()
	s := f.servers[name]
	delete(f.servers, name)
	f.mu.Unlock()
	if s != nil {
		s.SetDown(true)
	}
}

// Server is one in-memory server. It outlives the drivers that are opened on it.
type Server struct {
	mu       sync.Mutex
	down     bool
	accounts map[string]*account
	stores   map[string]*store // databases and vhosts
	created  map[string]int    // never shrinks, so a recreated store can be told apart
	faults   map[Op][]int
	admin    string
}

// Initialize gives the server its administrator, as an engine does with an empty
// volume. A server that has one keeps it. Without any, every admin may log in.
func (s *Server) Initialize(password string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.admin == "" {
		s.admin = password
	}
}

// Image is everything a server keeps in its volume.
type Image struct {
	Admin    string
	Accounts map[string]AccountImage
	Stores   map[string]StoreImage
	Created  map[string]int
}

type AccountImage struct {
	Env      core.EnvID
	Password string
}

type StoreImage struct {
	Env         core.EnvID
	Incarnation int
	Data        map[string]string
}

// Image copies the volume of a server that does not run.
func (s *Server) Image() Image {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := Image{Admin: s.admin, Accounts: map[string]AccountImage{}, Stores: map[string]StoreImage{}, Created: maps.Clone(s.created)}
	for name, a := range s.accounts {
		out.Accounts[name] = AccountImage{a.env, a.password}
	}
	for name, st := range s.stores {
		out.Stores[name] = StoreImage{st.env, st.incarnation, maps.Clone(st.data)}
	}
	return out
}

// Load puts a server with this volume under a name, in place of what was there.
func (f *Factory) Load(name string, i Image) {
	f.Delete(name)
	s := f.Server(name)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.admin, s.created = i.Admin, maps.Clone(i.Created)
	for name, a := range i.Accounts {
		s.accounts[name] = &account{env: a.Env, password: a.Password, sessions: map[*Session]struct{}{}}
	}
	for name, st := range i.Stores {
		s.stores[name] = &store{env: st.Env, incarnation: st.Incarnation, data: maps.Clone(st.Data)}
	}
}

// Has reports whether there is a server of that name, without creating it.
func (f *Factory) Has(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.servers[name] != nil
}

type account struct {
	env      core.EnvID
	password string
	sessions map[*Session]struct{}
}

type store struct {
	env         core.EnvID
	incarnation int
	data        map[string]string
}

// SetDown makes every call and login fail until it is set to false. Open sessions end.
func (s *Server) SetDown(down bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.down = down
	if down {
		for _, a := range s.accounts {
			a.logout()
		}
	}
}

// FailNext makes the next call of op fail after that many of its steps took
// effect: a step is one user or one database created or dropped. With more steps than the
// call has, all of it takes effect and only the answer is lost. Several
// calls of FailNext queue up.
func (s *Server) FailNext(op Op, after int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.faults[op] = append(s.faults[op], after)
}

// ClearFaults brings the server up and forgets failures that did not happen yet.
func (s *Server) ClearFaults() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.down = false
	clear(s.faults)
}

// Tenant is what one environment has on a server.
type Tenant struct {
	Env      core.EnvID
	User     string // "" when only databases are left
	Password string
	Stores   []Store
}

// Store is one database, or the vhost of a RabbitMQ tenant.
type Store struct {
	Resource string // engine name
	// Incarnation starts at 1 and grows each time the store is created again, so it changes with every reset.
	Incarnation int
	Data        map[string]string // what sessions wrote, for example applied migrations
}

// Tenants returns a copy of the state, ordered by environment.
func (s *Server) Tenants() []Tenant {
	s.mu.Lock()
	defer s.mu.Unlock()
	found := map[core.EnvID]*Tenant{}
	tenant := func(env core.EnvID) *Tenant {
		if found[env] == nil {
			found[env] = &Tenant{Env: env}
		}
		return found[env]
	}
	for user, a := range s.accounts {
		t := tenant(a.env)
		t.User, t.Password = user, a.password
	}
	for _, name := range slices.Sorted(maps.Keys(s.stores)) {
		st := s.stores[name]
		t := tenant(st.env)
		t.Stores = append(t.Stores, Store{Resource: name, Incarnation: st.incarnation, Data: maps.Clone(st.data)})
	}
	out := make([]Tenant, 0, len(found))
	for _, env := range slices.Sorted(maps.Keys(found)) {
		out = append(out, *found[env])
	}
	return out
}

// Tenant returns the state of one environment.
func (s *Server) Tenant(env core.EnvID) (Tenant, bool) {
	for _, t := range s.Tenants() {
		if t.Env == env {
			return t, true
		}
	}
	return Tenant{}, false
}

// Valid reports whether the password opens the environment's login right now.
func (s *Server) Valid(env core.EnvID, password string) bool {
	t, ok := s.Tenant(env)
	return ok && t.User != "" && t.Password == password
}

// Login opens a session the way a service does, from a URL among Driver.Outputs.
func (s *Server) Login(rawURL string) (*Session, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, errors.New("bad server URL") // the parse error would show the password
	}
	password, _ := u.User.Password()
	resource := strings.TrimPrefix(u.Path, "/")
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.accounts[u.User.Username()]
	if s.down || !ok || a.password != password {
		return nil, ErrLogin
	}
	if st, ok := s.stores[resource]; !ok || st.env != a.env {
		return nil, ErrDenied
	}
	session := &Session{server: s, account: a, resource: resource}
	a.sessions[session] = struct{}{}
	return session, nil
}

// Session is an open connection to one store.
type Session struct {
	server   *Server
	account  *account
	resource string
}

func (c *Session) use(f func(data map[string]string)) error {
	c.server.mu.Lock()
	defer c.server.mu.Unlock()
	if _, open := c.account.sessions[c]; !open {
		return ErrLoggedOut
	}
	st, ok := c.server.stores[c.resource]
	if !ok {
		return ErrDenied
	}
	f(st.data)
	return nil
}

func (c *Session) Put(key, value string) error {
	return c.use(func(data map[string]string) { data[key] = value })
}

func (c *Session) Get(key string) (value string, found bool, err error) {
	err = c.use(func(data map[string]string) { value, found = data[key] })
	return value, found, err
}

func (c *Session) Close() error {
	c.server.mu.Lock()
	defer c.server.mu.Unlock()
	delete(c.account.sessions, c)
	return nil
}

func (a *account) logout() { clear(a.sessions) }

func (s *Server) open(names engine.Server) core.Driver {
	return &driver{Server: names, state: s}
}

type driver struct {
	engine.Server
	state *Server
}

func (d *driver) Close() error { return nil }

// run applies the steps that plan returns under one lock, up to an injected failure.
func (d *driver) run(ctx context.Context, op Op, plan func() []func()) error {
	d.state.mu.Lock()
	defer d.state.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return d.Fail(err, string(op))
	}
	if d.state.down {
		return d.Down(errors.New("the simulated server is down"))
	}
	failAfter := -1
	if queue := d.state.faults[op]; len(queue) > 0 {
		failAfter, d.state.faults[op] = queue[0], queue[1:]
	}
	injected := func(done int) error {
		return d.Fail(fmt.Errorf("simulated failure after %d steps", done), string(op))
	}
	var steps []func()
	if plan != nil {
		steps = plan()
	}
	for i, step := range steps {
		if i == failAfter {
			return injected(i)
		}
		step()
	}
	if failAfter >= 0 {
		return injected(len(steps))
	}
	return nil
}

func (d *driver) resources(t core.Tenant) ([]string, error) {
	if d.Dep.Engine == core.EngineRabbitMQ {
		return []string{d.Vhost(t.Env)}, nil
	}
	return d.Databases(t)
}

func (d *driver) createSteps(t core.Tenant, resources []string) []func() {
	s, user := d.state, d.User(t.Env)
	steps := []func(){func() {
		a, ok := s.accounts[user]
		if !ok {
			a = &account{env: t.Env, sessions: map[*Session]struct{}{}}
			s.accounts[user] = a
		}
		a.password = t.Password
	}}
	for _, name := range resources {
		steps = append(steps, func() {
			if _, ok := s.stores[name]; !ok {
				s.created[name]++
				s.stores[name] = &store{env: t.Env, incarnation: s.created[name], data: map[string]string{}}
			}
		})
	}
	return steps
}

func (d *driver) removeSteps(env core.EnvID) []func() {
	s := d.state
	steps := []func(){func() { d.dropAccount(env) }}
	for _, name := range slices.Sorted(maps.Keys(s.stores)) {
		if d.Owns(env, name) {
			steps = append(steps, func() { delete(s.stores, name) })
		}
	}
	return steps
}

func (d *driver) dropAccount(env core.EnvID) {
	user := d.User(env)
	if a, ok := d.state.accounts[user]; ok {
		a.logout()
		delete(d.state.accounts, user)
	}
}

func (d *driver) Check(ctx context.Context) error {
	if err := d.run(ctx, OpCheck, nil); err != nil {
		return d.Down(err)
	}
	return nil
}

func (d *driver) Create(ctx context.Context, t core.Tenant) error {
	names, err := d.resources(t)
	if err != nil {
		return err
	}
	return d.run(ctx, OpCreate, func() []func() { return d.createSteps(t, names) })
}

func (d *driver) Reset(ctx context.Context, t core.Tenant) error {
	names, err := d.resources(t)
	if err != nil {
		return err
	}
	return d.run(ctx, OpReset, func() []func() { return append(d.removeSteps(t.Env), d.createSteps(t, names)...) })
}

func (d *driver) Remove(ctx context.Context, env core.EnvID) error {
	return d.run(ctx, OpRemove, func() []func() { return d.removeSteps(env) })
}

func (d *driver) Rotate(ctx context.Context, t core.Tenant) error {
	names, err := d.resources(t)
	if err != nil {
		return err
	}
	return d.run(ctx, OpRotate, func() []func() {
		return append([]func(){func() { d.dropAccount(t.Env) }}, d.createSteps(t, names)...)
	})
}

// Copy refuses the engines whose real driver has none.
func (d *driver) Copy(ctx context.Context, from core.EnvID, to core.Tenant) error {
	if d.Dep.Engine != core.EnginePostgres {
		return core.ErrNoCopy
	}
	names, err := d.resources(to)
	if err != nil {
		return err
	}
	missing := false
	err = d.run(ctx, OpCopy, func() []func() {
		s := d.state
		source, ok := s.accounts[d.User(from)]
		if missing = !ok; missing {
			return nil
		}
		steps := append(d.removeSteps(to.Env), source.logout)
		steps = append(steps, d.createSteps(to, names)...)
		for i, name := range names {
			steps = append(steps, func() {
				if st, ok := s.stores[d.Database(from, to.Databases[i])]; ok {
					s.stores[name].data = maps.Clone(st.data)
				}
			})
		}
		return steps
	})
	if err == nil && missing {
		return core.Errorf(core.ReasonNotFound, "%s: there is no data of %s to copy", d.Dep.Name, from)
	}
	return err
}

func (d *driver) List(ctx context.Context) ([]core.Tenancy, error) {
	var out []core.Tenancy
	err := d.run(ctx, OpList, func() []func() {
		s := d.state
		for _, name := range slices.Sorted(maps.Keys(s.stores)) {
			var size int64
			for k, v := range s.stores[name].data {
				size += int64(len(k) + len(v))
			}
			if t, ok := d.Tenancy(name, size); ok {
				out = append(out, t)
			}
		}
		for _, name := range slices.Sorted(maps.Keys(s.accounts)) {
			if t, ok := d.Tenancy(name, 0); ok {
				out = append(out, t)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
