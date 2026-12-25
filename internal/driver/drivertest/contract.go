// Package drivertest holds the contract every core.Driver keeps, the real
// engines and the fake alike, and the containers to test it against.
package drivertest

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"bento/internal/core"
)

// ErrNoKey means that the login works and the database holds no such key.
var ErrNoKey = errors.New("no such key")

// Session is one open connection of a service to one database or vhost.
type Session interface {
	Put(ctx context.Context, key, value string) error
	Get(ctx context.Context, key string) (string, error) // ErrNoKey
	Close() error
}

// Subject is one server under test.
type Subject struct {
	// Open returns a driver for an installation with that naming. Databases are ignored by RabbitMQ.
	Open func(t *testing.T, n core.Naming) core.Driver
	// OpenBroken returns a driver that loses its server after so many steps,
	// where 0 means at once.
	OpenBroken func(t *testing.T, n core.Naming, after int) core.Driver
	// Login connects with a URL from Driver.Outputs, whose host is Host.
	Login func(ctx context.Context, url string) (Session, error)
}

// Host is the fixed server name the contract passes to Outputs.
const Host = "dependency"

var naming = core.Naming{Prefix: "env"}

// maxCuts ends a sweep that never gets through; no call needs that many steps.
const maxCuts = 200

type suite struct {
	Subject
	next int
}

// Contract runs the suite. The server must hold no tenants of the prefixes "env" and "envb".
func Contract(t *testing.T, s Subject) {
	c := &suite{Subject: s}
	for _, test := range []struct {
		name string
		run  func(*testing.T)
	}{
		{"Outputs", c.outputs},
		{"CreateTwiceKeepsData", c.createTwice},
		{"CreateRepairsPassword", c.repairsPassword},
		{"CreateAddsDatabase", c.addsDatabase},
		{"CreateRefusesBadDatabaseName", c.refusesName},
		{"TenantsAreIsolated", c.isolation},
		{"TenantsCreatedAtOnce", c.concurrent},
		{"ResetEmpties", c.reset},
		{"RotateEndsOldAccess", c.rotate},
		{"RemoveTwice", c.remove},
		{"ListOwnPrefixOnly", c.list},
		{"CheckReportsDownServer", c.down},
		{"InterruptedCallsConverge", c.interrupted},
		{"CopyIsIndependent", c.copies},
		{"InterruptedCopyConverges", c.interruptedCopy},
	} {
		t.Run(test.name, test.run)
	}
}

func (c *suite) tenant(databases ...string) core.Tenant {
	c.next++
	return core.Tenant{
		Env: core.EnvID(fmt.Sprintf("t%05d", c.next)), Databases: databases,
		// Characters that break a URL or a quoted literal which is not escaped.
		Password: fmt.Sprintf(`p%d'"@:/?#%%&\ x`, c.next),
	}
}

func (c *suite) open(t *testing.T) core.Driver { return c.openAs(t, naming) }

func (c *suite) openAs(t *testing.T, n core.Naming) core.Driver {
	t.Helper()
	d := c.Open(t, n)
	t.Cleanup(func() { d.Close() })
	return d
}

func (c *suite) create(t *testing.T, d core.Driver, tenant core.Tenant) {
	t.Helper()
	t.Cleanup(func() {
		if err := d.Remove(context.WithoutCancel(t.Context()), tenant.Env); err != nil {
			t.Errorf("clean up %s: %v", tenant.Env, err)
		}
	})
	must(t, d.Create(t.Context(), tenant))
}

// urls returns every URL in the outputs that stands for one database or vhost.
func urls(d core.Driver, tenant core.Tenant) []string {
	var out []string
	for key, v := range d.Outputs(Host, tenant) {
		if key == "url" || strings.HasSuffix(key, ".url") || strings.HasSuffix(key, ".native_url") {
			out = append(out, v.V)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func (c *suite) login(t *testing.T, url string) Session {
	t.Helper()
	s, err := c.Login(t.Context(), url)
	must(t, err)
	t.Cleanup(func() { s.Close() })
	return s
}

func (c *suite) put(t *testing.T, url, key, value string) {
	t.Helper()
	s := c.login(t, url)
	must(t, s.Put(t.Context(), key, value))
	must(t, s.Close())
}

func (c *suite) wantValue(t *testing.T, url, key, want string) {
	t.Helper()
	got, err := c.login(t, url).Get(t.Context(), key)
	if err != nil || got != want {
		t.Fatalf("read %s: got %q, %v; want %q", key, got, err, want)
	}
}

func (c *suite) wantEmpty(t *testing.T, url, key string) {
	t.Helper()
	if got, err := c.login(t, url).Get(t.Context(), key); !errors.Is(err, ErrNoKey) {
		t.Fatalf("read %s: got %q, %v; want no value and a working login", key, got, err)
	}
}

// wantRefused accepts a refusal at login or at the first use, because some
// clients only connect when used.
func (c *suite) wantRefused(t *testing.T, url, key string) {
	t.Helper()
	for name, use := range map[string]func(Session) error{
		"read":  func(s Session) error { _, err := s.Get(t.Context(), key); return err },
		"write": func(s Session) error { return s.Put(t.Context(), key, "intruder") },
	} {
		s, err := c.Login(t.Context(), url)
		if err != nil {
			return
		}
		if err := use(s); err == nil || errors.Is(err, ErrNoKey) {
			t.Errorf("%s was allowed", name)
		}
		s.Close()
	}
}

func (c *suite) outputs(t *testing.T) {
	d := c.open(t)
	two, one := c.tenant("app", "audit"), c.tenant("app")
	for _, tenant := range []core.Tenant{one, two} {
		out := d.Outputs(Host, tenant)
		for _, key := range []string{"host", "port", "user", "password"} {
			if out[key].V == "" {
				t.Errorf("no output %q", key)
			}
		}
		if out["host"].V != Host || out["password"].V != tenant.Password {
			t.Errorf("host %q, password matches: %v", out["host"].V, out["password"].V == tenant.Password)
		}
		_, rabbit := out["vhost"]
		if _, ok := out["url"]; ok != (rabbit || len(tenant.Databases) == 1) {
			t.Errorf("%d databases: output url present: %v", len(tenant.Databases), ok)
		}
		if !rabbit {
			for _, db := range tenant.Databases {
				if got, want := out[db+".name"].V, naming.Database(tenant.Env, db); got != want {
					t.Errorf("%s.name = %q, want %q", db, got, want)
				}
				if out[db+".url"].V == "" {
					t.Errorf("no output %s.url", db)
				}
			}
		}
		for key, v := range out {
			secret := key == "password" || strings.HasSuffix(key, "url")
			if v.Sensitive != secret {
				t.Errorf("output %s: sensitive = %v", key, v.Sensitive)
			}
		}
	}
	c.create(t, d, two)
	for _, u := range urls(d, two) {
		c.wantEmpty(t, u, "nothing")
	}
}

func (c *suite) createTwice(t *testing.T) {
	d, tenant := c.open(t), c.tenant("app", "audit")
	c.create(t, d, tenant)
	c.put(t, urls(d, tenant)[0], "k", "v")
	must(t, d.Create(t.Context(), tenant))
	c.wantValue(t, urls(d, tenant)[0], "k", "v")
}

func (c *suite) repairsPassword(t *testing.T) {
	d, tenant := c.open(t), c.tenant("app")
	c.create(t, d, tenant)
	old := urls(d, tenant)[0]
	c.put(t, old, "k", "v")
	tenant.Password += "-changed"
	must(t, d.Create(t.Context(), tenant))
	c.wantValue(t, urls(d, tenant)[0], "k", "v")
	c.wantRefused(t, old, "k")
}

func (c *suite) addsDatabase(t *testing.T) {
	d, tenant := c.open(t), c.tenant("app")
	c.create(t, d, tenant)
	tenant.Databases = append(tenant.Databases, "audit")
	must(t, d.Create(t.Context(), tenant))
	for _, u := range urls(d, tenant) {
		c.wantEmpty(t, u, "nothing")
	}
}

func (c *suite) refusesName(t *testing.T) {
	d, tenant := c.open(t), c.tenant()
	if _, rabbit := d.Outputs(Host, tenant)["vhost"]; rabbit {
		t.Skip("RabbitMQ has no databases")
	}
	for _, name := range []string{"", "with-hyphen", "Upper", `x"; DROP`, strings.Repeat("x", 60)} {
		tenant.Databases = []string{name}
		if err := d.Create(t.Context(), tenant); !core.IsReason(err, core.ReasonCatalogInvalid) {
			t.Errorf("database %q: got %v", name, err)
		}
	}
	c.wantAbsent(t, d, tenant.Env)
}

func (c *suite) isolation(t *testing.T) {
	d, a, b := c.open(t), c.tenant("app"), c.tenant("app")
	c.create(t, d, a)
	c.create(t, d, b)
	c.put(t, urls(d, a)[0], "k", "of a")
	c.wantEmpty(t, urls(d, b)[0], "k")
	for _, raw := range urls(d, a) {
		u, err := url.Parse(raw)
		must(t, err)
		u.User = url.UserPassword(naming.User(b.Env), b.Password)
		c.wantRefused(t, u.String(), "k")
	}
	c.wantValue(t, urls(d, a)[0], "k", "of a")
}

func (c *suite) concurrent(t *testing.T) {
	d := c.open(t)
	tenants := make([]core.Tenant, 6)
	errs := make([]error, len(tenants))
	var wg sync.WaitGroup
	for i := range tenants {
		tenants[i] = c.tenant("app", "audit")
		wg.Go(func() { errs[i] = d.Create(t.Context(), tenants[i]) })
	}
	wg.Wait()
	must(t, errors.Join(errs...))
	for _, tenant := range tenants {
		c.wantEmpty(t, urls(d, tenant)[0], "nothing")
	}
	for i := range tenants {
		wg.Go(func() { errs[i] = d.Remove(t.Context(), tenants[i].Env) })
	}
	wg.Wait()
	must(t, errors.Join(errs...))
	for _, tenant := range tenants {
		c.wantAbsent(t, d, tenant.Env)
	}
}

func (c *suite) reset(t *testing.T) {
	d, tenant, other := c.open(t), c.tenant("app", "audit"), c.tenant("app")
	c.create(t, d, tenant)
	c.create(t, d, other)
	c.put(t, urls(d, other)[0], "k", "kept")
	for _, u := range urls(d, tenant) {
		c.put(t, u, "k", "v")
	}
	// A service that was not stopped must not block the reset.
	c.login(t, urls(d, tenant)[0])
	tenant.Password += "-new"
	must(t, d.Reset(t.Context(), tenant))
	for _, u := range urls(d, tenant) {
		c.wantEmpty(t, u, "k")
	}
	c.wantValue(t, urls(d, other)[0], "k", "kept")
}

func (c *suite) rotate(t *testing.T) {
	d, tenant, other := c.open(t), c.tenant("app"), c.tenant("app")
	c.create(t, d, tenant)
	c.create(t, d, other)
	old := urls(d, tenant)
	c.put(t, old[0], "k", "v")
	var open []Session
	for _, u := range old {
		s := c.login(t, u)
		if _, err := s.Get(t.Context(), "k"); err != nil {
			t.Fatal(err)
		}
		open = append(open, s)
	}
	bystander := c.login(t, urls(d, other)[0])
	must(t, bystander.Put(t.Context(), "k", "v"))

	tenant.Password += "-new"
	must(t, d.Rotate(t.Context(), tenant))
	for i, s := range open {
		eventuallyFails(t, func() error { _, err := s.Get(t.Context(), "k"); return err })
		c.wantRefused(t, old[i], "k")
	}
	c.wantValue(t, urls(d, tenant)[0], "k", "v")
	if _, err := bystander.Get(t.Context(), "k"); err != nil {
		t.Errorf("rotating one tenant ended the connection of another: %v", err)
	}
}

func (c *suite) remove(t *testing.T) {
	d, tenant, other := c.open(t), c.tenant("app", "audit"), c.tenant("app")
	c.create(t, d, tenant)
	c.create(t, d, other)
	url := urls(d, tenant)[0]
	c.put(t, url, "k", "v")
	c.login(t, url)
	must(t, d.Remove(t.Context(), tenant.Env))
	must(t, d.Remove(t.Context(), tenant.Env))
	c.wantRefused(t, url, "k")
	c.wantAbsent(t, d, tenant.Env)
	c.wantEmpty(t, urls(d, other)[0], "k")

	must(t, d.Create(t.Context(), tenant))
	c.wantEmpty(t, url, "k")
}

func (c *suite) list(t *testing.T) {
	ours, theirs := c.open(t), c.openAs(t, core.Naming{Prefix: "envb"})
	a, b := c.tenant("app"), c.tenant("app")
	c.create(t, ours, a)
	c.create(t, theirs, a) // same ID, other installation
	c.create(t, theirs, b)
	c.put(t, urls(theirs, a)[0], "k", "v")
	c.put(t, urls(ours, a)[0], "k", "v")

	resource := resourceOf(ours, a)
	found := false
	for _, r := range c.listed(t, ours) {
		if r.Env != a.Env || strings.HasPrefix(r.Resource, "envb") {
			t.Errorf("listed %+v, which this installation does not own", r)
		}
		found = found || r.Resource == resource
	}
	if !found {
		t.Errorf("%s holds data and is not listed", resource)
	}
	must(t, ours.Remove(t.Context(), a.Env))
	c.wantValue(t, urls(theirs, a)[0], "k", "v")
	c.wantAbsent(t, ours, a.Env)
}

func resourceOf(d core.Driver, tenant core.Tenant) string {
	out := d.Outputs(Host, tenant)
	if v, ok := out["vhost"]; ok {
		return v.V
	}
	return out[tenant.Databases[0]+".name"].V
}

func (c *suite) listed(t *testing.T, d core.Driver) []core.Tenancy {
	t.Helper()
	list, err := d.List(t.Context())
	must(t, err)
	return list
}

func (c *suite) wantAbsent(t *testing.T, d core.Driver, env core.EnvID) {
	t.Helper()
	for _, r := range c.listed(t, d) {
		if r.Env == env {
			t.Errorf("%s is still there", r.Resource)
		}
	}
}

func (c *suite) down(t *testing.T) {
	d := c.OpenBroken(t, naming, 0)
	defer d.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := d.Check(ctx); !core.IsReason(err, core.ReasonSharedServerDown) {
		t.Errorf("got %v", err)
	}
}

// interrupted loses the server after every possible step of each call, and
// expects the repeated call to finish the work.
func (c *suite) interrupted(t *testing.T) {
	changed := func(tenant core.Tenant) core.Tenant { tenant.Password += "-new"; return tenant }
	usable := func(t *testing.T, d core.Driver, tenant core.Tenant) {
		for _, u := range urls(d, tenant) {
			c.wantEmpty(t, u, "nothing")
		}
	}
	for _, call := range []struct {
		name   string
		exists bool
		run    func(context.Context, core.Driver, core.Tenant) error
		verify func(*testing.T, core.Driver, core.Tenant)
	}{
		{"create", false, func(ctx context.Context, d core.Driver, x core.Tenant) error { return d.Create(ctx, x) }, usable},
		{"reset", true, func(ctx context.Context, d core.Driver, x core.Tenant) error { return d.Reset(ctx, changed(x)) },
			func(t *testing.T, d core.Driver, x core.Tenant) {
				usable(t, d, changed(x))
				c.wantEmpty(t, urls(d, changed(x))[0], "k")
			}},
		{"rotate", true, func(ctx context.Context, d core.Driver, x core.Tenant) error { return d.Rotate(ctx, changed(x)) },
			func(t *testing.T, d core.Driver, x core.Tenant) {
				usable(t, d, changed(x))
				c.wantValue(t, urls(d, changed(x))[0], "k", "v")
				c.wantRefused(t, urls(d, x)[0], "k")
			}},
		{"remove", true, func(ctx context.Context, d core.Driver, x core.Tenant) error { return d.Remove(ctx, x.Env) },
			func(t *testing.T, d core.Driver, x core.Tenant) { c.wantAbsent(t, d, x.Env) }},
	} {
		t.Run(call.name, func(t *testing.T) {
			d := c.open(t)
			for cut := 0; ; cut++ {
				if cut == maxCuts {
					t.Fatalf("still failing after %d steps", cut)
				}
				tenant := c.tenant("app", "audit")
				if call.exists {
					must(t, d.Create(t.Context(), tenant))
					c.put(t, urls(d, tenant)[0], "k", "v")
				}
				broken := c.OpenBroken(t, naming, cut)
				ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
				err := call.run(ctx, broken, tenant)
				cancel()
				broken.Close()
				if err != nil {
					if _, ok := errors.AsType[*core.Error](err); !ok {
						t.Errorf("cut after %d: error without a reason: %v", cut, err)
					}
					if strings.Contains(err.Error(), tenant.Password) || strings.Contains(err.Error(), AdminPass) {
						t.Errorf("cut after %d: the error shows a password", cut)
					}
				}
				must(t, call.run(t.Context(), d, tenant))
				call.verify(t, d, tenant)
				must(t, d.Remove(t.Context(), tenant.Env))
				if t.Failed() {
					t.Fatalf("cut after %d steps", cut)
				}
				if err == nil {
					if cut == 0 {
						t.Fatal("OpenBroken never failed")
					}
					return
				}
			}
		})
	}
}

func copier(t *testing.T, d core.Driver, tenant core.Tenant) core.Copier {
	t.Helper()
	cp, ok := d.(core.Copier)
	if !ok {
		t.Skip("this engine does not copy")
	}
	// The fake has the method for every engine.
	if err := cp.Copy(t.Context(), "nobody", tenant); errors.Is(err, core.ErrNoCopy) {
		t.Skip("this engine does not copy")
	} else if !core.IsReason(err, core.ReasonNotFound) {
		t.Fatalf("copied from nobody: %v", err)
	}
	return cp
}

// copies checks that both sides can go on, and go away, without the other.
func (c *suite) copies(t *testing.T) {
	d, from, to := c.open(t), c.tenant("app", "audit"), c.tenant("app", "audit", "extra")
	cp := copier(t, d, to)
	c.create(t, d, from)
	c.create(t, d, to)
	first := func(tenant core.Tenant) string { return d.Outputs(Host, tenant)["app.url"].V }
	c.put(t, first(from), "k", "v")
	c.put(t, first(to), "old", "gone")
	c.login(t, first(from)) // a service that was not stopped must not block it
	must(t, cp.Copy(t.Context(), from.Env, to))
	c.wantValue(t, first(to), "k", "v")
	c.wantEmpty(t, first(to), "old")
	c.wantEmpty(t, d.Outputs(Host, to)["extra.url"].V, "k")

	c.put(t, first(to), "new", "copy") // it owns what it got
	c.wantEmpty(t, first(from), "new")
	c.put(t, first(from), "more", "source") // and the source kept what it had
	c.wantEmpty(t, first(to), "more")

	must(t, d.Remove(t.Context(), from.Env))
	c.wantAbsent(t, d, from.Env)
	c.wantValue(t, first(to), "k", "v")
	must(t, d.Remove(t.Context(), to.Env))
	c.wantAbsent(t, d, to.Env)
}

func (c *suite) interruptedCopy(t *testing.T) {
	d, from := c.open(t), c.tenant("app", "audit")
	copier(t, d, from)
	c.create(t, d, from)
	url := func(tenant core.Tenant) string { return d.Outputs(Host, tenant)["app.url"].V }
	c.put(t, url(from), "k", "v")
	for cut := range maxCuts {
		to := c.tenant("app", "audit")
		broken := c.OpenBroken(t, naming, cut)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		err := broken.(core.Copier).Copy(ctx, from.Env, to)
		cancel()
		broken.Close()
		must(t, d.(core.Copier).Copy(t.Context(), from.Env, to))
		c.wantValue(t, url(to), "k", "v")
		c.put(t, url(from), fmt.Sprint("after", cut), "v")
		must(t, d.Remove(t.Context(), to.Env))
		c.wantAbsent(t, d, to.Env)
		if t.Failed() {
			t.Fatalf("cut after %d steps", cut)
		}
		if err == nil {
			return
		}
	}
	t.Fatal("the copy never got through")
}

// eventuallyFails waits, because a server may close connections a moment after it answered.
func eventuallyFails(t *testing.T, f func() error) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		if err := f(); err != nil && !errors.Is(err, ErrNoKey) {
			return
		}
		select {
		case <-deadline:
			t.Fatal("an old connection still works")
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
