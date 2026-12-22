package logs_test

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"bento/internal/blob"
	"bento/internal/core"
	"bento/internal/logs"
	"bento/internal/store"
)

var start = time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)

func newArchive(t *testing.T) *logs.Archive {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "bento.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.SaveHost(t.Context(), core.Host{HostInfo: core.HostInfo{ID: "h1", Platform: true}}); err != nil {
		t.Fatal(err)
	}
	e := core.Environment{ID: "aaaaaa", Name: "shop", Goal: core.GoalRunning, State: core.StateReady, Host: "h1"}
	if err := st.CreateEnvironment(t.Context(), e, core.Revision{}, core.Event{Type: "revision"}); err != nil {
		t.Fatal(err)
	}
	return &logs.Archive{Store: st, Blobs: blob.NewDir(t.TempDir()), Refused: &logs.Refused{}}
}

func lines(from, n int) []core.LogLine {
	out := make([]core.LogLine, n)
	for i := range out {
		out[i] = core.LogLine{At: start.Add(time.Duration(from+i) * time.Second), Stream: "stdout", Text: fmt.Sprint("line ", from+i)}
	}
	return out
}

func add(t *testing.T, a *logs.Archive, inst core.LogInstance, ls []core.LogLine) {
	t.Helper()
	if err := a.LogChunk(t.Context(), "h1", inst, ls); err != nil {
		t.Fatal(err)
	}
}

func TestPagesComeFromTheNewestChunks(t *testing.T) {
	a := newArchive(t)
	inst := core.LogInstance{ID: "0123456789ab", Env: "aaaaaa", Component: "api", Revision: 2, StartedAt: start}
	add(t, a, inst, nil)
	for i := range 5 {
		add(t, a, inst, lines(i*100, 100))
	}
	add(t, a, inst, lines(400, 100)) // repeated after a lost connection
	for _, c := range []struct {
		name        string
		q           core.LogsRequest
		first, last string
		n           int
		truncated   bool
	}{
		{"default", core.LogsRequest{}, "line 300", "line 499", 200, true},
		{"tail", core.LogsRequest{Tail: 3}, "line 497", "line 499", 3, true},
		{"all", core.LogsRequest{Tail: 5000}, "line 0", "line 499", 500, false},
		{"between", core.LogsRequest{Since: start.Add(150 * time.Second), Until: start.Add(250 * time.Second)}, "line 150", "line 250", 101, false},
	} {
		page, err := logs.Reader{Blobs: a.Blobs}.Page(t.Context(), "shop", inst, c.q)
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Lines) != c.n || page.Lines[0].Text != c.first || page.Lines[c.n-1].Text != c.last || page.Truncated != c.truncated {
			t.Errorf("%s: %d lines, truncated %v, %+v", c.name, len(page.Lines), page.Truncated, page.Lines[:min(1, len(page.Lines))])
		}
	}
	if _, err := (logs.Reader{Blobs: a.Blobs}).Page(t.Context(), "shop", core.LogInstance{ID: "other", Env: "aaaaaa"}, core.LogsRequest{}); !core.IsReason(err, core.ReasonNotFound) {
		t.Errorf("unknown instance: %v", err)
	}
}

func TestInstancesAreRecorded(t *testing.T) {
	a := newArchive(t)
	inst := core.LogInstance{ID: "0123456789ab", Env: "aaaaaa", Component: "api", StartedAt: start, Host: "forged"}
	add(t, a, inst, lines(0, 1))
	ended := start.Add(time.Minute)
	inst.EndedAt = &ended
	add(t, a, inst, nil)
	got, err := a.Store.LogInstances(t.Context(), "aaaaaa", "api")
	if err != nil || len(got) != 1 || got[0].EndedAt == nil || got[0].Host != "h1" {
		t.Errorf("instances %+v, %v", got, err)
	}

	// A forgotten environment must not make the runner repeat its logs.
	add(t, a, core.LogInstance{ID: "x1", Env: "zzzzzz", Component: "api"}, lines(0, 1))
	add(t, a, core.LogInstance{ID: "x2", Component: "postgres"}, lines(0, 1))
	all, err := a.Blobs.List(context.Background(), logs.Root)
	if err != nil || len(all) != 2 {
		t.Errorf("stored %v, %v; want one chunk of the environment and one of the platform", all, err)
	}
	for _, id := range []string{"", "../x", "a/b", "reports"} {
		if err := a.LogChunk(t.Context(), "h1", core.LogInstance{ID: id, Env: "aaaaaa"}, lines(0, 1)); err == nil {
			t.Errorf("instance %q was accepted", id)
		}
	}
}

func TestAHostWritesOnlyForItsOwnEnvironments(t *testing.T) {
	a := newArchive(t)
	if err := a.Store.SaveHost(t.Context(), core.Host{HostInfo: core.HostInfo{ID: "h2"}}); err != nil {
		t.Fatal(err)
	}
	other := core.Environment{ID: "bbbbbb", Name: "blog", Goal: core.GoalRunning, State: core.StateReady, Host: "h2"}
	if err := a.Store.CreateEnvironment(t.Context(), other, core.Revision{}, core.Event{Type: "revision"}); err != nil {
		t.Fatal(err)
	}
	stored := func() (n int) {
		all, err := a.Blobs.List(t.Context(), logs.Root)
		if err != nil {
			t.Fatal(err)
		}
		return len(all)
	}
	gate := core.LogInstance{ID: "g1", Env: "aaaaaa", Component: core.GateService, StartedAt: start}
	add(t, a, gate, lines(0, 1))
	refusal := []core.LogLine{{At: start, Text: `{"bento":"refused","host":"evil.test","port":443}`}}
	restarted := func() *logs.Archive { return &logs.Archive{Store: a.Store, Blobs: a.Blobs, Refused: a.Refused} }

	for name, inst := range map[string]core.LogInstance{
		"an instance of another host":          gate,
		"a new one for another host":           {ID: "g2", Env: "aaaaaa", Component: core.GateService, StartedAt: start},
		"the platform project":                 {ID: "p1", Component: "postgres", StartedAt: start},
		"another's instance as its own":        {ID: "g1", Env: "bbbbbb", Component: core.GateService, StartedAt: start},
		"the same under a different component": {ID: "g1", Env: "aaaaaa", Component: "web", StartedAt: start},
	} {
		for _, a := range []*logs.Archive{a, restarted()} {
			_ = a.LogChunk(t.Context(), "h2", inst, refusal) // the answer may be an error or not
			if n := stored(); n != 1 {
				t.Fatalf("%s: %d chunks are stored", name, n)
			}
			if got := a.Refused.List(); len(got) != 0 {
				t.Fatalf("%s: refused %+v", name, got)
			}
		}
	}
	got, err := a.Store.LogInstances(t.Context(), "aaaaaa", "")
	if err != nil || len(got) != 1 || got[0].Host != "h1" || got[0].Component != core.GateService {
		t.Errorf("instances %+v, %v", got, err)
	}

	// The environment moves. What the old host still has of a known instance arrives.
	_, err = a.Store.UpdateEnvironment(t.Context(), "aaaaaa", func(e *core.Environment) (*core.Revision, []core.Event, error) {
		e.Host = "h2"
		return nil, nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for i, a := range []*logs.Archive{a, restarted()} {
		add(t, a, gate, lines(1+i, 1))
		if n := stored(); n != 2+i {
			t.Errorf("%d chunks are stored after the move", n)
		}
	}
	if err := a.LogChunk(t.Context(), "h2", core.LogInstance{ID: "g3", Env: "aaaaaa", Component: core.GateService, StartedAt: start}, lines(0, 1)); err != nil || stored() != 4 {
		t.Errorf("the new host: %v, %d chunks", err, stored())
	}
}

func TestRefusedCallsAreCounted(t *testing.T) {
	a := newArchive(t)
	refusal := func(host string, at int) core.LogLine {
		return core.LogLine{At: start.Add(time.Duration(at) * time.Second), Text: fmt.Sprintf(`{"bento":"refused","host":%q,"port":443}`, host)}
	}
	add(t, a, core.LogInstance{ID: "g1", Env: "aaaaaa", Component: core.GateService},
		[]core.LogLine{refusal("a.test", 1), refusal("b.test", 2), {Text: "gate started"}, refusal("a.test", 3)})
	// Any component can print such a line. Only the gate is believed.
	add(t, a, core.LogInstance{ID: "w1", Env: "aaaaaa", Component: "web"}, []core.LogLine{refusal("c.test", 4)})
	got := a.Refused.List()
	if len(got) != 2 || got[0].Host != "a.test" || got[0].Count != 2 || got[0].Env != "shop" || !got[0].Last.Equal(start.Add(3*time.Second)) || got[1].Host != "b.test" {
		t.Errorf("refused %+v", got)
	}
	var flood []core.LogLine
	for i := range 2000 {
		flood = append(flood, refusal(fmt.Sprint("n", i), 10+i))
	}
	add(t, a, core.LogInstance{ID: "g1", Env: "aaaaaa", Component: core.GateService}, flood)
	if got := a.Refused.List(); len(got) != 1000 || got[0].Host != "n1999" {
		t.Errorf("%d destinations are remembered, the newest is %s", len(got), got[0].Host)
	}
}
