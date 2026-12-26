package e2e_test

import (
	"cmp"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"bento/internal/core"
	"bento/internal/render"
)

// environmentsAreIsolated runs two environments side by side. One of them has a
// component that tries to get out.
func (s *stack) environmentsAreIsolated(t *testing.T) {
	const branch, prober = "feature/prober", "prober"
	// An nginx component, because its image has a shell.
	at := s.push(t, "gateway", branch, map[string]string{
		".bento/prober.yaml": "kind: service\nnginx: prober.conf\nhealth: { http: /healthz, port: 8080, timeout: 30s }\n",
		"prober.conf":        "server { listen 8080; location = /healthz { return 200 ok; } }\n",
	})
	s.create(t, "inside", map[core.RepoName]string{"gateway": branch})
	s.create(t, "neighbour", nil)
	inside, neighbour := s.ready(t, "inside", commits{"gateway": at}), s.ready(t, "neighbour", nil)
	mine, theirs := s.containers(t, inside.ID), s.containers(t, neighbour.ID)
	// sh runs a script in the prober and returns what it printed.
	sh := func(t *testing.T, script string) string {
		t.Helper()
		out, _ := docker(s.ctx, "exec", s.containers(t, inside.ID)[prober], "sh", "-c", script)
		return out
	}

	t.Run("each has its own data", func(t *testing.T) {
		// Both count their orders from 1, and the tests that Bento runs by itself place
		// some too, so the neighbour may have an order of this number, but not this one.
		const ours = `"quantity":7`
		at := s.placeOrderOf(t, inside, 7)
		if body := s.get(t, inside, at); !strings.Contains(body, ours) {
			t.Errorf("the order is not stored: %s", body)
		}
		a, err := s.request(t, http.MethodGet, neighbour.URLs["app"]+at, neighbour.Login.Token, "")
		if err != nil || a.status != http.StatusNotFound && a.status != http.StatusOK || strings.Contains(a.body, ours) {
			t.Errorf("the neighbour answers for the order with status %d, %v: %s", a.status, err, a.body)
		}
	})

	t.Run("its logins open nothing of the neighbour", func(t *testing.T) {
		for _, engine := range []string{"postgres", "mongodb", "clickhouse"} {
			own, foreign := s.query(t, engine, inside, inside), s.query(t, engine, inside, neighbour)
			if own != nil {
				t.Errorf("%s: its own database does not open: %v", engine, own)
			}
			if foreign == nil {
				t.Errorf("%s: the neighbour's database opens", engine)
			} else if text := strings.ToLower(foreign.Error()); !strings.Contains(text, "permission denied") && !strings.Contains(text, "not authorized") && !strings.Contains(text, "not enough privileges") {
				t.Errorf("%s: refused for another reason: %v", engine, foreign)
			}
		}
		vhost := s.lab.Loaded().Naming().Vhost(neighbour.ID)
		var users []string
		for line := range strings.Lines(mustDocker(t, "exec", s.platform("rabbitmq"), "rabbitmqctl", "-q", "--no-table-headers", "list_permissions", "-p", vhost)) {
			users = append(users, strings.Fields(line)[0])
		}
		slices.Sort(users)
		if want := []string{render.AdminUser, s.lab.Loaded().Naming().User(neighbour.ID)}; !slices.Equal(users, want) {
			t.Errorf("want %v on the vhost %s, got %v", want, vhost, users)
		}
	})

	t.Run("no path leads out", func(t *testing.T) {
		var targets []string
		for _, id := range theirs {
			for _, addr := range addresses(t, id) {
				for _, port := range []string{"8080", "3128", "19000"} {
					targets = append(targets, addr+" "+port)
				}
			}
		}
		bento := port(s.lab.BentoAddr)
		for _, id := range []string{mine["gate"], theirs["gate"]} {
			for _, gateway := range gateways(t, id) {
				targets = append(targets, gateway+" "+bento, gateway+" 22", gateway+" 19000")
			}
		}
		own := addresses(t, mine["api"])[0] + " 8080"
		var script strings.Builder
		for _, target := range append(targets, own) {
			fmt.Fprintf(&script, "(nc -z -w 2 %s 2>/dev/null && echo '%s') &\n", target, target)
		}
		script.WriteString("wait")
		// Its own API shows that the probe works.
		if open := sh(t, script.String()); open != own {
			t.Errorf("want only %q open, got %q", own, open)
		}
		if route := sh(t, "ip route"); route == "" || strings.Contains(route, "default") {
			t.Errorf("want routes without a default one, got %q", route)
		}
		if out := sh(t, "getent hosts host.docker.internal"); out != "" {
			t.Errorf("the host has a name inside: %s", out)
		}
	})

	t.Run("the gate lets through what an admin allows", func(t *testing.T) {
		outside := s.outsideService(t)
		curl := func(host string) string {
			return sh(t, "curl -s -o /tmp/answer -w '%{http_code} ' -m 5 http://"+host+"/; cat /tmp/answer; rm -f /tmp/answer")
		}
		host := net.JoinHostPort(hostName, strconv.Itoa(outside))
		for _, refused := range []string{host, "blocked.example"} {
			if out := curl(refused); !strings.HasPrefix(out, "403") {
				t.Errorf("%s: want the gate's refusal, got %q", refused, out)
			}
		}
		s.eventually(t, "the refused calls are listed", 20*time.Second, func() error {
			var calls []core.RefusedCall
			s.cliJSON(t, &calls, "egress", "ls")
			for _, want := range []core.RefusedCall{{Env: "inside", Host: hostName, Port: outside}, {Env: "inside", Host: "blocked.example", Port: 80}} {
				if !slices.ContainsFunc(calls, func(c core.RefusedCall) bool {
					return c.Env == want.Env && c.Host == want.Host && c.Port == want.Port && c.Count > 0
				}) {
					return fmt.Errorf("%s:%d is not in %+v", want.Host, want.Port, calls)
				}
			}
			return nil
		})
		s.cli(t, "egress", "allow", prober, host, "--private")
		// The gate is replaced by a run, which waits for its turn behind the other scenarios.
		s.eventually(t, "the allowed call goes through", settle, func() error {
			if out := curl(host); out != "200 hello from outside" {
				return fmt.Errorf("got %q", out)
			}
			return nil
		})
		if out := curl("blocked.example"); !strings.HasPrefix(out, "403") {
			t.Errorf("the other host is no longer refused: %q", out)
		}
		s.ready(t, "inside", nil)
	})
	s.destroy(t, "inside")
	s.destroy(t, "neighbour")
}

// serversHaveNoWayOut looks from inside the network of each shared server. That
// their published ports answer the host and the gates is shown by every
// environment that gets ready.
func (s *stack) serversHaveNoWayOut(t *testing.T) {
	in := func(service, script string) error {
		_, err := docker(s.ctx, "run", "--rm", "--network", "container:"+s.platform(service), "alpine:3", "sh", "-c", script)
		return err
	}
	const connect, resolve = "nc -z -w 3 1.1.1.1 443", "nslookup example.com"
	if _, err := docker(s.ctx, "run", "--rm", "alpine:3", "sh", "-c", connect+" && "+resolve); err != nil {
		t.Skipf("containers on this machine have no internet: %v", err)
	}
	if err := in("auth", connect+" && "+resolve); err != nil {
		t.Fatalf("a shared service has no internet: %v", err)
	}
	for service, port := range map[string]int{"postgres": 5432, "mongodb": 27017, "clickhouse": 9000, "rabbitmq": 5672} {
		if err := in(service, fmt.Sprintf("nc -z -w 3 127.0.0.1 %d", port)); err != nil {
			t.Fatalf("%s is not where the test looks: %v", service, err)
		}
		if in(service, connect) == nil {
			t.Errorf("%s reaches the internet", service)
		}
		if in(service, resolve) == nil {
			t.Errorf("%s resolves foreign names", service)
		}
		if err := in("auth", fmt.Sprintf("nc -z -w 3 %s %d", service, port)); err != nil {
			t.Errorf("a shared service does not reach %s by name: %v", service, err)
		}
	}
}

// hostName is how a gate finds this machine.
const hostName = "host.docker.internal"

// outsideService answers on this machine where containers reach it. It takes the
// place of a company service outside of Bento.
func (s *stack) outsideService(t *testing.T) (port int) {
	t.Helper()
	address := "172.17.0.1:0"
	if runtime.GOOS == "darwin" {
		address = "127.0.0.1:0"
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "hello from outside") })}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { server.Close() })
	return listener.Addr().(*net.TCPAddr).Port
}

func addresses(t *testing.T, container string) []string {
	t.Helper()
	return strings.Fields(mustDocker(t, "inspect", "--format", "{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}", container))
}

// gateways are the host's addresses on the networks of a container. A network in
// isolated mode has none, then the first address of the range stands for it.
func gateways(t *testing.T, container string) []string {
	t.Helper()
	var out []string
	for id := range strings.FieldsSeq(mustDocker(t, "inspect", "--format", "{{range .NetworkSettings.Networks}}{{.NetworkID}} {{end}}", container)) {
		config := mustDocker(t, "network", "inspect", "--format", "{{range .IPAM.Config}}{{.Subnet}} {{.Gateway}}{{end}}", id)
		subnet, gateway, _ := strings.Cut(config, " ")
		out = append(out, cmp.Or(strings.TrimSpace(gateway), netip.MustParsePrefix(subnet).Masked().Addr().Next().String()))
	}
	return out
}

// variable is a value as a container of an environment got it.
func variable(t *testing.T, container, name string) string {
	t.Helper()
	for line := range strings.Lines(mustDocker(t, "inspect", "--format", "{{range .Config.Env}}{{println .}}{{end}}", container)) {
		if value, ok := strings.CutPrefix(strings.TrimSpace(line), name+"="); ok {
			return value
		}
	}
	t.Fatalf("container %.12s has no %s", container, name)
	return ""
}

// query reads the database of one environment with the login of another, on the
// shared server itself.
func (s *stack) query(t *testing.T, engine string, login, database core.Status) error {
	t.Helper()
	service, name, db := "worker", "MONGODB_URL", "app"
	switch engine {
	case "postgres":
		service, name = "api", "DATABASE_URL"
	case "clickhouse":
		name, db = "CLICKHOUSE_URL", "analytics"
	}
	u, err := url.Parse(variable(t, s.containers(t, login.ID)[service], name))
	if err != nil {
		t.Fatalf("%s is no address", name)
	}
	u.Host = "127.0.0.1"
	db = s.lab.Loaded().Naming().Database(database.ID, db)
	password, _ := u.User.Password()
	var args []string
	switch engine {
	case "postgres":
		u.Path = db
		args = []string{"psql", u.String(), "-Atc", "SELECT count(*) FROM orders"}
	case "mongodb":
		args = []string{"mongosh", u.String(), "--quiet", "--eval", `db.getSiblingDB("` + db + `").receipts.countDocuments()`}
	case "clickhouse":
		args = []string{"clickhouse-client", "--user", u.User.Username(), "--password=" + password, "-q", "SELECT count() FROM " + db + ".order_events"}
	}
	out, err := docker(s.ctx, append([]string{"exec", s.platform(engine)}, args...)...)
	if err != nil {
		// Without the command, which holds the password.
		return fmt.Errorf("%s", strings.ReplaceAll(out+err.Error(), password, "***"))
	}
	return nil
}
