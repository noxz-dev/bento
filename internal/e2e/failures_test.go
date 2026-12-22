package e2e_test

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"bento/internal/core"
)

func (s *stack) failingMigration(t *testing.T) {
	const name, branch = "broken-migration", "feature/broken-migration"
	s.watch(t, name)
	prs, err := s.lab.OpenFeature(name, "", "[env]")
	if err != nil {
		t.Fatal(err)
	}
	s.find(t, name)
	st := s.failed(t, name, core.ReasonJobExitNonzero, core.StepMigrate, "migrator")
	if !slices.Contains(st.NextActions, core.ActionReadLogs) {
		t.Errorf("the status does not suggest the log: %v", st.NextActions)
	}
	if log := s.cli(t, "logs", name, "migrator"); !strings.Contains(log, "order_list") {
		t.Errorf("the job's log lacks the message of PostgreSQL:\n%s", log)
	}
	if running := slices.Sorted(maps.Keys(s.containers(t, st.ID))); !slices.Equal(running, []string{core.GateService}) {
		t.Errorf("services started although the migration failed: %v", running)
	}
	s.reported(t, prs["migrator"], "failed", "**Problem at step migrate:**")

	fix := s.push(t, "migrator", branch, map[string]string{"db/postgres/0003_delivery_dates.sql": "ALTER TABLE orders ADD COLUMN deliver_on date;\n"})
	s.ready(t, name, commits{"migrator": fix})
	s.reported(t, prs["migrator"], "succeeded", fix.Short())
	s.destroy(t, name)
}

func (s *stack) crashingWorker(t *testing.T) {
	const name, branch = "crashing-worker", "feature/crashing-worker"
	if _, err := s.lab.PushFeature(name, ""); err != nil {
		t.Fatal(err)
	}
	// The team adds its own descriptor, here with a shorter timeout than the catalog's.
	s.push(t, "worker", branch, map[string]string{".bento/worker.yaml": `kind: service
image: ` + s.lab.Loaded().Registry.URL + `/worker
needs:
  rabbitmq: {}
  mongodb: { databases: [app] }
  clickhouse: { databases: [analytics] }
config:
  AMQP_URL: "{{ rabbitmq.url }}"
  MONGODB_URL: "{{ mongodb.app.url }}"
  CLICKHOUSE_URL: "{{ clickhouse.analytics.url }}"
health: { http: /healthz, port: 8080, timeout: 8s }
`})
	s.create(t, name, map[core.RepoName]string{"worker": branch})
	st := s.failed(t, name, core.ReasonHealthTimeout, core.StepStart, "worker")
	if log := s.cli(t, "logs", name, "worker"); !strings.Contains(log, "PAYMENT_URL is not set") {
		t.Errorf("the log does not say why the worker ends:\n%s", log)
	}
	if up := s.containers(t, st.ID); up["api"] == "" || up["frontend"] == "" {
		t.Errorf("the other services are not there for inspection: %v", up)
	}
	fix := s.push(t, "worker", branch, map[string]string{"payment.go": ""})
	s.get(t, s.ready(t, name, commits{"worker": fix}), "/api/orders")
	s.destroy(t, name)
}

// failed waits until the environment has failed for this reason.
func (s *stack) failed(t *testing.T, name string, reason core.Reason, step core.Step, component string) core.Status {
	t.Helper()
	st := s.settled(t, name, nil)
	if st.State != core.StateFailed || st.Reason != reason || st.Step != step || st.Problem == nil || st.Problem.Component != component {
		t.Fatalf("want %s failed at %s with %s, got %s at %q: %s %s %+v", component, step, reason, st.State, st.Step, st.Reason, st.Message, st.Problem)
	}
	return st
}

// schemaConflict edits a migration that was applied already.
func (s *stack) schemaConflict(t *testing.T) {
	const name, branch, migration = "notes", "feature/notes", "db/postgres/0003_notes.sql"
	first := s.push(t, "migrator", branch, map[string]string{migration: "ALTER TABLE orders ADD COLUMN note text;\n"})
	s.create(t, name, map[core.RepoName]string{"migrator": branch})
	st := s.ready(t, name, commits{"migrator": first})
	order := s.placeOrder(t, st)
	before := s.containers(t, st.ID)

	edited := s.push(t, "migrator", branch, map[string]string{migration: "ALTER TABLE orders ADD COLUMN remark text;\n"})
	out := s.run(t, "", nil, "wait", name, "--commit", "migrator="+string(edited), "--timeout", settle.String(), "--json")
	var res core.WaitResult
	if err := json.Unmarshal([]byte(out.stdout), &res); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if out.code != 1 || res.Status.Reason != core.ReasonDataResetRequired || !slices.Contains(res.Status.Problem.Missing, migration) || !slices.Contains(res.Status.NextActions, core.ActionResetData) {
		t.Fatalf("want data_reset_required that names %s, got exit %d, %s, %+v", migration, out.code, res.Status.Reason, res.Status.Problem)
	}
	if after := s.containers(t, st.ID); !maps.Equal(before, after) {
		t.Errorf("the last good revision was touched: %v, now %v", before, after)
	}
	s.get(t, st, order)

	if out := s.run(t, "", nil, "reset-data", name); out.code != 1 || !strings.Contains(out.stderr, "--yes") {
		t.Errorf("a reset without a confirmation: %s", out)
	}
	s.cli(t, "reset-data", name, "--yes")
	st = s.ready(t, name, commits{"migrator": edited})
	if a, err := s.request(t, http.MethodGet, st.URLs["app"]+order, st.Login.Token, ""); err != nil || a.status != http.StatusNotFound {
		t.Errorf("the old order after the reset: status %d, %v", a.status, err)
	}
	columns := mustDocker(t, "exec", s.platform("postgres"), "psql", "-U", "bento", "-d", s.lab.Loaded().Naming().Database(st.ID, "app"), "-Atc",
		"SELECT column_name FROM information_schema.columns WHERE table_name = 'orders'")
	if names := strings.Fields(columns); !slices.Contains(names, "remark") || slices.Contains(names, "note") {
		t.Errorf("the columns of orders are %v", names)
	}
	s.placeOrder(t, st)
	s.destroy(t, name)
}
