package rabbitmq_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"bento/internal/core"
	"bento/internal/driver"
	"bento/internal/driver/drivertest"
)

func TestRabbitMQ(t *testing.T) {
	server := drivertest.Start(t, "rabbitmq:3-management-alpine", []int{5672, 15672}, "-e", "RABBITMQ_DEFAULT_USER="+drivertest.AdminUser, "-e", "RABBITMQ_DEFAULT_PASS="+drivertest.AdminPass)
	open := func(t *testing.T, n core.Naming, target core.ServerTarget) core.Driver {
		t.Helper()
		d, err := driver.NewFactory(n).Open(t.Context(), core.Dependency{Name: "rabbitmq", Engine: core.EngineRabbitMQ, Ports: []int{5672}}, target)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	d := open(t, core.Naming{}, server.Target())
	defer d.Close()
	drivertest.Ready(t, d)

	drivertest.Contract(t, drivertest.Subject{
		Open: func(t *testing.T, n core.Naming) core.Driver { return open(t, n, server.Target()) },
		OpenBroken: func(t *testing.T, n core.Naming, after int) core.Driver {
			target := server.Target()
			target.Dial = drivertest.CutAfter(target.Dial, after)
			return open(t, n, target)
		},
		Login: func(ctx context.Context, url string) (drivertest.Session, error) {
			c, err := dialAMQP(ctx, server.Dial, url)
			if err != nil {
				return nil, err
			}
			return c, nil
		},
	})

	admin := func(t *testing.T, path, user, password string, out any) int {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+server.Addr(15672)+"/api/"+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.SetBasicAuth(user, password)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if out != nil {
			if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
				t.Fatal(err)
			}
		}
		return resp.StatusCode
	}

	t.Run("VhostIsLimited", func(t *testing.T) {
		tenant := core.Tenant{Env: "aaaaaa", Password: "pa"}
		if err := d.Create(t.Context(), tenant); err != nil {
			t.Fatal(err)
		}
		defer d.Remove(context.WithoutCancel(t.Context()), tenant.Env)
		c, err := dialAMQP(t.Context(), server.Dial, d.Outputs("rabbitmq", tenant)["url"].V)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if err := c.Put(t.Context(), "q", "message"); err != nil {
			t.Fatal(err)
		}
		var queue struct {
			Policy map[string]any `json:"effective_policy_definition"`
		}
		// The management API shows a new queue in full only after its next statistics interval.
		for deadline := time.After(20 * time.Second); len(queue.Policy) == 0; {
			admin(t, "queues/env-aaaaaa/q", drivertest.AdminUser, drivertest.AdminPass, &queue)
			select {
			case <-deadline:
				t.Fatal("no policy applies to the queue")
			case <-time.After(200 * time.Millisecond):
			}
		}
		for _, key := range []string{"max-length", "max-length-bytes", "message-ttl"} {
			if v, _ := queue.Policy[key].(float64); v <= 0 {
				t.Errorf("the queue has no %s: %v", key, queue.Policy)
			}
		}
		var limits []struct {
			Value map[string]int `json:"value"`
		}
		admin(t, "vhost-limits/env-aaaaaa", drivertest.AdminUser, drivertest.AdminPass, &limits)
		if len(limits) != 1 || limits[0].Value["max-connections"] <= 0 || limits[0].Value["max-queues"] <= 0 {
			t.Errorf("limits: %+v", limits)
		}
		if status := admin(t, "overview", "env_aaaaaa", tenant.Password, nil); status != http.StatusUnauthorized {
			t.Errorf("a tenant reaches the management API: %d", status)
		}
	})
}
