package e2e_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"bento/internal/auth"
	"bento/internal/core"
	"bento/internal/store"
)

// reach waits until a change is in one of the states, in which the test then
// interrupts it.
func (s *stack) reach(t *testing.T, name string, states ...core.State) core.Status {
	t.Helper()
	var st core.Status
	s.eventually(t, fmt.Sprintf("%s is %v", name, states), settle, func() (err error) {
		if st, err = s.admin.Describe(s.ctx, nobody, name); err == nil && !slices.Contains(states, st.State) {
			err = fmt.Errorf("it is %s", st.State)
		}
		return err
	})
	return st
}

// controlDies kills the control process while it sets up an environment.
func (s *stack) controlDies(t *testing.T) {
	const name, branch = "phoenix", "feature/phoenix"
	at := s.push(t, "api", branch, map[string]string{"VERSION": "5.0.0"})
	s.create(t, name, map[core.RepoName]string{"api": branch})
	before := s.reach(t, name, core.StateMigrating)
	s.control.kill()
	s.startControl(t)
	st := s.ready(t, name, commits{"api": at})
	if st.ID != before.ID || st.Revision != before.Revision {
		t.Errorf("want revision %d of %s, got revision %d of %s", before.Revision, before.ID, st.Revision, st.ID)
	}
	s.alone(t, st)
	runs, err := s.admin.JobRuns(s.ctx, nobody, name)
	if err != nil {
		t.Fatal(err)
	}
	stages := map[string]int{}
	for _, r := range runs {
		if !r.Automatic { // the tests begin when it is ready
			stages[r.Component+" "+r.State]++
		}
	}
	if want := map[string]int{"migrator succeeded": 1, "bootstrap succeeded": 1, "seed succeeded": 1}; !maps.Equal(stages, want) {
		t.Errorf("want each job once, got %v", stages)
	}
	if v := s.apiVersion(t, st); v != "5.0.0" {
		t.Errorf("the API answers as version %s", v)
	}
}

// runnerDies kills the runner of an environment while it replaces the containers.
func (s *stack) runnerDies(t *testing.T) {
	const name = "phoenix"
	s.watch(t, name)
	st := s.ready(t, name, nil)
	order := s.placeOrder(t, st)
	old := s.containers(t, st.ID)
	at := s.push(t, "api", "feature/phoenix", map[string]string{"VERSION": "5.1.0"})
	s.cli(t, "redeploy", name, "--no-wait")
	s.eventually(t, "the runner stops the old API", settle, func() error {
		if up, err := docker(s.ctx, "ps", "-q", "--no-trunc", "--filter", "id="+old["api"]); err != nil || up != "" {
			return fmt.Errorf("%s still runs, %v", up, err)
		}
		return nil
	})
	s.runners[st.Host].kill()
	s.startRunner(t, st.Host)
	now := s.ready(t, name, commits{"api": at})
	if now.Host != st.Host {
		t.Errorf("it moved from %s to %s although the runner came back", st.Host, now.Host)
	}
	s.alone(t, now)
	s.get(t, now, order)
	if v := s.apiVersion(t, now); v != "5.1.0" {
		t.Errorf("the API answers as version %s", v)
	}
}

// alone checks that an environment exists once, with one container for each
// service, and that the shared servers hold data of known environments only.
func (s *stack) alone(t *testing.T, st core.Status) {
	t.Helper()
	all, err := s.admin.List(s.ctx, nobody)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, e := range all {
		ids = append(ids, string(e.ID))
		if e.Name == st.Name && e.ID != st.ID {
			t.Errorf("there is a second environment %s", e.Name)
		}
	}
	var want []string
	for name, c := range st.Components {
		if c.Kind == core.KindService {
			want = append(want, name)
		}
	}
	slices.Sort(want)
	have := slices.DeleteFunc(slices.Sorted(maps.Keys(s.containers(t, st.ID))), func(name string) bool { return name == core.GateService })
	if !slices.Equal(have, want) {
		t.Errorf("want containers of %v, got %v", want, have)
	}
	for _, name := range s.resources(t, "") {
		if !slices.ContainsFunc(ids, func(id string) bool { return strings.Contains(name, id) }) {
			t.Errorf("%s belongs to no environment", name)
		}
	}
}

// restoredFromSnapshot loses the control process's data folder, except for the
// snapshots in it.
func (s *stack) restoredFromSnapshot(t *testing.T) {
	// list leaves out the environment whose grace period may end at any moment.
	list := func() map[string]string {
		all, err := s.admin.List(s.ctx, nobody)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, e := range all {
			if e.ID == s.abandoned.ID {
				continue
			}
			out[e.Name] = fmt.Sprintf("%s r%d %s on %s, %v", e.ID, e.Revision, e.State, e.Host, e.URLs)
		}
		return out
	}
	const name = "phoenix"
	s.watch(t, name)
	st := s.ready(t, name, nil)
	order := s.placeOrder(t, st)
	before, running := list(), s.containers(t, st.ID)

	s.control.stop()
	s.loseData(t)
	// After a restore every environment is checked against its host, so its state differs for a moment.
	s.eventually(t, "the environments are as before", 60*time.Second, func() error {
		if after := list(); !maps.Equal(before, after) {
			return fmt.Errorf("before %v, now %v", before, after)
		}
		return nil
	})
	st = s.ready(t, name, nil)
	s.get(t, st, order)
	if now := s.containers(t, st.ID); !maps.Equal(running, now) {
		t.Errorf("the restore touched the containers: %v, now %v", running, now)
	}
	if !strings.Contains(s.cli(t, "logs", name, "migrator"), "up to date") {
		t.Error("the log from before the restore is gone")
	}
	at := s.push(t, "api", "feature/phoenix", map[string]string{"VERSION": "5.2.0"})
	if v := s.apiVersion(t, s.ready(t, name, commits{"api": at})); v != "5.2.0" {
		t.Errorf("after a push the API answers as version %s", v)
	}
}

// restoredFromOlderSnapshot loses the changes since a snapshot: a push, and a
// reset that replaced the data and its passwords. The data has to survive.
func (s *stack) restoredFromOlderSnapshot(t *testing.T) {
	const name = "phoenix"
	s.watch(t, name)
	s.ready(t, name, nil)
	s.control.stop() // takes a snapshot
	pattern := filepath.Join(s.lab.Loaded().Blob.Dir, "state", "*.db.gz")
	older, err := filepath.Glob(pattern)
	if err != nil || len(older) == 0 {
		t.Fatalf("no snapshot in %s, %v", pattern, err)
	}
	s.startControl(t)
	s.connected(t)

	at := s.push(t, "api", "feature/phoenix", map[string]string{"VERSION": "5.3.0"})
	s.ready(t, name, commits{"api": at})
	s.cli(t, "reset-data", name, "--yes")
	st := s.ready(t, name, commits{"api": at})
	order := s.placeOrder(t, st)

	s.control.kill()
	all, err := filepath.Glob(pattern)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range all {
		if !slices.Contains(older, path) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}
	}
	s.loseData(t)
	now := s.ready(t, name, commits{"api": at})
	if now.ID != st.ID {
		t.Errorf("the environment was %s and is %s", st.ID, now.ID)
	}
	s.alone(t, now)
	s.get(t, now, order)
	s.placeOrder(t, now)
	if v := s.apiVersion(t, now); v != "5.3.0" {
		t.Errorf("the API answers as version %s", v)
	}
}

// loseData removes the data folder of the stopped control process, except for
// the snapshots in it, and starts the process again.
func (s *stack) loseData(t *testing.T) {
	t.Helper()
	data := s.lab.Loaded().DataDir
	entries, err := os.ReadDir(data)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if path := filepath.Join(data, e.Name()); path != s.lab.Loaded().Blob.Dir {
			if err := os.RemoveAll(path); err != nil {
				t.Fatal(err)
			}
		}
	}
	restores := func() int {
		const text = "restored the newest snapshot"
		return strings.Count(s.log("control", 1000, text), text)
	}
	before := restores()
	s.startControl(t)
	if restores() == before {
		t.Error("control did not restore a snapshot")
	}
	s.connected(t)
}

// connected waits until both runners are back.
func (s *stack) connected(t *testing.T) {
	t.Helper()
	s.eventually(t, "both hosts are connected", 60*time.Second, func() error {
		view, err := s.admin.Capacity(s.ctx, nobody)
		if err != nil {
			return err
		}
		if len(view.Hosts) != len(s.runners) {
			return fmt.Errorf("%d hosts are known", len(view.Hosts))
		}
		for _, h := range view.Hosts {
			if !h.Connected {
				return fmt.Errorf("%s is not", h.ID)
			}
		}
		return nil
	})
}

// visitWakes lets an environment fall asleep and opens its address in a browser
// that is signed in to the dashboard only.
func (s *stack) visitWakes(t *testing.T) {
	const name = "phoenix"
	s.watch(t, name)
	st := s.ready(t, name, nil)
	order := s.placeOrder(t, st)

	// Nobody waits for hours here: the last use moves into the past instead.
	s.control.kill()
	db, err := store.Open(filepath.Join(s.lab.Loaded().DataDir, "bento.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.UpdateEnvironment(s.ctx, st.ID, func(e *core.Environment) (*core.Revision, []core.Event, error) {
		e.LastUsed = e.LastUsed.Add(-24 * time.Hour)
		return nil, nil, nil
	})
	if err := errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
	s.startControl(t)
	if st = s.reach(t, name, core.StateStopped); !st.Asleep {
		t.Error("it is stopped but not asleep")
	}

	open := func(path string) (int, string) {
		req, err := http.NewRequestWithContext(s.ctx, http.MethodGet, st.URLs["app"]+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Accept", "text/html")
		res, err := s.web.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return res.StatusCode, string(raw)
	}
	began := time.Now()
	if code, page := open("/"); code != http.StatusServiceUnavailable || !strings.Contains(page, name+" is starting") || !strings.Contains(page, `id="box"`) {
		t.Fatalf("the first visit: %d\n%s", code, page)
	}
	t.Logf("the page was there after %s", time.Since(began).Round(time.Millisecond))
	var said []string
	s.eventually(t, name+" wakes", settle, func() error {
		_, raw := open(auth.ProgressPath)
		var p auth.Progress
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			return fmt.Errorf("%w: %s", err, raw)
		}
		if len(said) == 0 || said[len(said)-1] != p.Step {
			said = append(said, p.Step)
		}
		if !p.Over {
			return errors.New(p.Step)
		}
		return nil
	})
	t.Logf("awake after %s: %q", time.Since(began).Round(time.Millisecond), said)
	if code, page := open("/"); code != http.StatusOK {
		t.Errorf("the application after the wait: %d\n%s", code, page)
	}
	s.get(t, s.ready(t, name, nil), order) // its data is still there
}
