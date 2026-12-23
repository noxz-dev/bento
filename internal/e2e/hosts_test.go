package e2e_test

import (
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"bento/internal/core"
)

// drainAndQueue takes one host out of use, fills the other, and lets the next
// environment wait for room.
func (s *stack) drainAndQueue(t *testing.T) {
	const name, branch = "phoenix", "feature/hog"
	s.watch(t, name)
	st := s.ready(t, name, nil)
	order := s.placeOrder(t, st)
	drained, other := st.Host, platformHost
	if drained == other {
		other = secondHost
	}
	s.cli(t, "host", "drain", string(drained))
	s.eventually(t, name+" moves to the other host", settle, func() error {
		now, err := s.admin.Describe(s.ctx, nobody, name)
		if err == nil && (now.Host != other || now.State != core.StateReady) {
			err = fmt.Errorf("it is %s on %s", now.State, now.Host)
		}
		return err
	})
	s.get(t, s.ready(t, name, nil), order) // its data did not move
	// The first check was on one host and this is the other, so the databases
	// answered through the tunnel and directly.
	if raw := s.gateConfig(t, other, st.ID); strings.Contains(raw, "tunnel_key") != (other == secondHost) {
		t.Errorf("the gate on %s has the wrong way to the shared servers", other)
	}
	s.alone(t, st)

	at := s.push(t, "frontend", branch, map[string]string{".bento/" + hog + ".yaml": "kind: service\nimage: " + s.lab.Loaded().Registry.URL + `/frontend
config: { API_URL: "{{ expose.app.url }}/api" }
health: { http: /healthz, port: 8080 }
`})
	s.create(t, "hog-one", map[core.RepoName]string{"frontend": branch})
	if one := s.ready(t, "hog-one", commits{"frontend": at}); one.Host != other {
		t.Errorf("a new environment went to %s, which is drained", one.Host)
	}
	s.create(t, "hog-two", map[core.RepoName]string{"frontend": branch})
	s.eventually(t, "the second one is queued", settle, func() error {
		two, err := s.admin.Describe(s.ctx, nobody, "hog-two")
		if err == nil && (two.QueuePosition != 1 || two.Reason != core.ReasonNoCapacity) {
			err = fmt.Errorf("it is %s, position %d, %s", two.State, two.QueuePosition, two.Reason)
		}
		return err
	})
	var view core.CapacityView
	s.cliJSON(t, &view, "host", "ls")
	if len(view.Queue) != 1 || view.Queue[0].Name != "hog-two" {
		t.Errorf("the queue is %+v", view.Queue)
	}
	if i := slices.IndexFunc(view.Hosts, func(h core.HostView) bool { return h.ID == drained }); !view.Hosts[i].Draining || len(view.Hosts[i].Environments) > 0 {
		t.Errorf("the drained host: %+v", view.Hosts[i])
	}
	s.destroy(t, "hog-one")
	if two := s.ready(t, "hog-two", nil); two.Host != other {
		t.Errorf("the queued environment went to %s", two.Host)
	}
	s.cli(t, "host", "drain", string(drained), "--undo")
}

func (s *stack) gateConfig(t *testing.T, host core.HostID, env core.EnvID) string {
	t.Helper()
	ids, err := exec.Command("docker", "ps", "-q", "--filter", "label=bento.host="+string(host), "--filter", "label=bento.env="+string(env), "--filter", "label=com.docker.compose.service="+core.GateService).Output()
	if err != nil || len(strings.Fields(string(ids))) != 1 {
		t.Fatalf("gates of %s on %s: %q, %v", env, host, ids, err)
	}
	raw, err := exec.Command("docker", "inspect", "--format", "{{json .Config.Env}}", strings.TrimSpace(string(ids))).Output()
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
