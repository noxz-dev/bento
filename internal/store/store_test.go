package store_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"bento/internal/core"
	"bento/internal/store"
)

func open(t *testing.T) *store.Store {
	t.Helper()
	return openAt(t, filepath.Join(t.TempDir(), "bento.db"))
}

func openAt(t *testing.T, path string) *store.Store {
	t.Helper()
	s, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func wantReason(t *testing.T, err error, r core.Reason) {
	t.Helper()
	if !core.IsReason(err, r) {
		t.Fatalf("got error %v, want reason %s", err, r)
	}
}

func create(t *testing.T, s *store.Store, id core.EnvID, name string) {
	t.Helper()
	must(t, s.CreateEnvironment(t.Context(),
		core.Environment{ID: id, Name: name, State: core.StateRequested, Goal: core.GoalRunning, CreatedAt: time.Now()},
		core.Revision{Cause: core.Cause{Actor: "user:anna", Intent: "create"}},
		core.Event{Type: "action", Actor: "user:anna", Message: "created"}))
}

func update(s *store.Store, id core.EnvID, fn func(*core.Environment)) error {
	_, err := s.UpdateEnvironment(context.Background(), id, func(e *core.Environment) (*core.Revision, []core.Event, error) {
		fn(e)
		return nil, nil, nil
	})
	return err
}

func TestCreateEnvironment(t *testing.T) {
	s, ctx := open(t), t.Context()
	create(t, s, "aaaaaa", "checkout")

	e, err := s.Environment(ctx, "aaaaaa")
	must(t, err)
	if e.Name != "checkout" || e.Version != 1 || e.Revision != 1 || e.CreatedAt.IsZero() {
		t.Errorf("stored environment: %+v", e)
	}
	r, err := s.Revision(ctx, "aaaaaa", 1)
	must(t, err)
	if r.Env != "aaaaaa" || r.Number != 1 || r.Cause.Intent != "create" {
		t.Errorf("stored revision: %+v", r)
	}
	evs, err := s.Events(ctx, "aaaaaa", 0, 0)
	must(t, err)
	if len(evs) != 1 || evs[0].EnvName != "checkout" || evs[0].Revision != 1 || evs[0].Seq == 0 {
		t.Errorf("stored events: %+v", evs)
	}
}

func TestCreateConflictStoresNothing(t *testing.T) {
	s, ctx := open(t), t.Context()
	create(t, s, "aaaaaa", "checkout")
	for _, e := range []core.Environment{{ID: "bbbbbb", Name: "checkout"}, {ID: "aaaaaa", Name: "other"}} {
		wantReason(t, s.CreateEnvironment(ctx, e, core.Revision{}, core.Event{Type: "action"}), core.ReasonConflict)
	}
	envs, err := s.Environments(ctx, true)
	must(t, err)
	evs, err := s.Events(ctx, "", 0, 0)
	must(t, err)
	if len(envs) != 1 || len(evs) != 1 {
		t.Errorf("%d environments and %d events after a refused create, want 1 and 1", len(envs), len(evs))
	}
}

func TestConcurrentCreatesOfOneName(t *testing.T) {
	s := open(t)
	const n = 16
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			errs[i] = s.CreateEnvironment(t.Context(), core.Environment{ID: core.EnvID(fmt.Sprintf("aaaa%02d", i)), Name: "checkout"}, core.Revision{}, core.Event{})
		})
	}
	wg.Wait()
	won := 0
	for _, err := range errs {
		if err == nil {
			won++
		} else {
			wantReason(t, err, core.ReasonConflict)
		}
	}
	if won != 1 {
		t.Errorf("%d creates succeeded, want 1", won)
	}
}

func TestNameIsFreeAfterDestroy(t *testing.T) {
	s, ctx := open(t), t.Context()
	create(t, s, "aaaaaa", "checkout")
	must(t, update(s, "aaaaaa", func(e *core.Environment) { e.State = core.StateDestroying }))
	if _, err := s.EnvironmentByName(ctx, "checkout"); err != nil {
		t.Errorf("a destroying environment still holds its name: %v", err)
	}
	must(t, update(s, "aaaaaa", func(e *core.Environment) { now := time.Now(); e.State, e.DestroyedAt = core.StateDestroyed, &now }))
	_, err := s.EnvironmentByName(ctx, "checkout")
	wantReason(t, err, core.ReasonNotFound)

	create(t, s, "bbbbbb", "checkout")
	wantReason(t, update(s, "aaaaaa", func(e *core.Environment) { e.State = core.StateReady }), core.ReasonConflict)

	live, err := s.Environments(ctx, false)
	must(t, err)
	all, err := s.Environments(ctx, true)
	must(t, err)
	if len(live) != 1 || live[0].ID != "bbbbbb" || len(all) != 2 {
		t.Errorf("got %d live and %d in total, want 1 and 2", len(live), len(all))
	}
}

func TestUpdateEnvironment(t *testing.T) {
	s, ctx := open(t), t.Context()
	create(t, s, "aaaaaa", "checkout")
	got, err := s.UpdateEnvironment(ctx, "aaaaaa", func(e *core.Environment) (*core.Revision, []core.Event, error) {
		e.State, e.ID, e.Version, e.Revision = core.StateReady, "zzzzzz", 99, 99
		return &core.Revision{Number: 99}, []core.Event{{Type: "revision"}, {Type: "state"}}, nil
	})
	must(t, err)
	if got.ID != "aaaaaa" || got.Version != 2 || got.Revision != 2 || got.State != core.StateReady {
		t.Errorf("returned %+v", got)
	}
	stored, err := s.Environment(ctx, "aaaaaa")
	must(t, err)
	if !reflect.DeepEqual(got, stored) {
		t.Errorf("returned value differs from the stored one:\n%+v\n%+v", got, stored)
	}
	revs, err := s.Revisions(ctx, "aaaaaa")
	must(t, err)
	if len(revs) != 2 || revs[0].Number != 2 || revs[1].Number != 1 {
		t.Errorf("revisions %+v", revs)
	}
	evs, err := s.Events(ctx, "aaaaaa", 1, 0)
	must(t, err)
	if len(evs) != 2 || evs[0].Type != "revision" || evs[0].Revision != 2 {
		t.Errorf("events %+v", evs)
	}
	_, err = s.UpdateEnvironment(ctx, "nobody", func(*core.Environment) (*core.Revision, []core.Event, error) { return nil, nil, nil })
	wantReason(t, err, core.ReasonNotFound)
}

func TestUpdateThatStoresNothing(t *testing.T) {
	s, ctx := open(t), t.Context()
	create(t, s, "aaaaaa", "checkout")
	must(t, update(s, "aaaaaa", func(e *core.Environment) { e.Layers.Members = map[string]core.Member{"api#1": {Title: "one"}} }))
	before, err := s.Environment(ctx, "aaaaaa")
	must(t, err)

	boom := errors.New("boom")
	for _, stop := range []error{core.ErrNoChange, boom} {
		got, err := s.UpdateEnvironment(ctx, "aaaaaa", func(e *core.Environment) (*core.Revision, []core.Event, error) {
			e.Layers.Members["api#2"] = core.Member{Title: "two"}
			return &core.Revision{}, []core.Event{{Type: "state"}}, stop
		})
		if stop == core.ErrNoChange {
			must(t, err)
			if !reflect.DeepEqual(got, before) {
				t.Errorf("ErrNoChange returned %+v, want the stored value", got)
			}
		} else if !errors.Is(err, boom) {
			t.Errorf("got %v, want the error of fn", err)
		}
	}
	func() {
		defer func() { recover() }()
		update(s, "aaaaaa", func(*core.Environment) { panic("bug in fn") })
	}()

	after, err := s.Environment(ctx, "aaaaaa")
	must(t, err)
	evs, err := s.Events(ctx, "", 0, 0)
	must(t, err)
	if !reflect.DeepEqual(after, before) || len(evs) != 1 {
		t.Errorf("a refused update left something behind: %+v, %d events", after, len(evs))
	}
	must(t, update(s, "aaaaaa", func(e *core.Environment) { e.State = core.StateReady }))
}

func TestConcurrentUpdatesAreNotLost(t *testing.T) {
	s, ctx := open(t), t.Context()
	create(t, s, "aaaaaa", "checkout")
	const workers, each = 8, 20
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for range each {
				_, err := s.UpdateEnvironment(ctx, "aaaaaa", func(e *core.Environment) (*core.Revision, []core.Event, error) {
					if _, err := s.Environments(ctx, false); err != nil { // fn may read the store
						return nil, nil, err
					}
					e.ResetWanted++
					return &core.Revision{}, []core.Event{{Type: "revision"}}, nil
				})
				if err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	e, err := s.Environment(ctx, "aaaaaa")
	must(t, err)
	if want := workers * each; e.ResetWanted != want || e.Revision != want+1 || e.Version != int64(want+1) {
		t.Errorf("counter %d, revision %d, version %d after %d updates", e.ResetWanted, e.Revision, e.Version, want)
	}
}

func TestCancelledContext(t *testing.T) {
	s := open(t)
	create(t, s, "aaaaaa", "checkout")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.SetKV(ctx, "k", []byte("v")); !errors.Is(err, context.Canceled) {
		t.Errorf("write: %v", err)
	}
	if _, err := s.Environment(ctx, "aaaaaa"); !errors.Is(err, context.Canceled) {
		t.Errorf("read: %v", err)
	}
	// Cancelled halfway: the write completes and says so.
	ctx, cancel = context.WithCancel(t.Context())
	got, err := s.UpdateEnvironment(ctx, "aaaaaa", func(e *core.Environment) (*core.Revision, []core.Event, error) {
		cancel()
		e.State = core.StateReady
		return nil, nil, nil
	})
	if err != nil || got.State != core.StateReady {
		t.Errorf("got %v, %v", got.State, err)
	}
}

func TestEventQueries(t *testing.T) {
	s, ctx := open(t), t.Context()
	for i := range 6 {
		ev := core.Event{Env: "aaaaaa", Type: "state", Actor: "system:bento", Message: fmt.Sprint(i)}
		if i%2 == 1 {
			ev.Env, ev.Type, ev.Actor = "bbbbbb", "action", "user:anna"
		}
		must(t, s.AppendEvent(ctx, ev))
	}
	messages := func(evs []core.Event, err error) (out []string) {
		must(t, err)
		for _, e := range evs {
			out = append(out, e.Message)
		}
		return out
	}
	all, err := s.Events(ctx, "", 0, 0)
	must(t, err)
	for _, tt := range []struct {
		name string
		got  []string
		want []string
	}{
		{"after a sequence number", messages(s.Events(ctx, "", all[1].Seq, 2)), []string{"2", "3"}},
		{"of one environment", messages(s.Events(ctx, "bbbbbb", 0, 0)), []string{"1", "3", "5"}},
		{"newest first", messages(s.RecentEvents(ctx, core.EventFilter{Limit: 2})), []string{"5", "4"}},
		{"by actor before a number", messages(s.RecentEvents(ctx, core.EventFilter{Actor: "user:anna", Before: all[5].Seq})), []string{"3", "1"}},
		{"by environment and type", messages(s.RecentEvents(ctx, core.EventFilter{Env: "aaaaaa", Type: "action"})), nil},
	} {
		if !slices.Equal(tt.got, tt.want) {
			t.Errorf("%s: got %v, want %v", tt.name, tt.got, tt.want)
		}
	}
}

func TestSubscribe(t *testing.T) {
	s, ctx := open(t), t.Context()
	must(t, s.AppendEvent(ctx, core.Event{Message: "before"}))
	subCtx, cancel := context.WithCancel(ctx)
	ch := s.Subscribe(subCtx)
	create(t, s, "aaaaaa", "checkout")
	ev := <-ch
	if ev.Message != "created" {
		t.Errorf("first delivered event is %q", ev.Message)
	}
	stored, err := s.Events(ctx, "", ev.Seq-1, 1)
	must(t, err)
	if len(stored) != 1 || stored[0].Message != ev.Message {
		t.Errorf("a delivered event is not readable: %+v", stored)
	}
	wantReason(t, s.CreateEnvironment(ctx, core.Environment{ID: "bbbbbb", Name: "checkout"}, core.Revision{}, core.Event{Message: "rolled back"}), core.ReasonConflict)
	must(t, s.AppendEvent(ctx, core.Event{Message: "after"}))
	if ev := <-ch; ev.Message != "after" {
		t.Errorf("delivered %q, want the next committed event", ev.Message)
	}
	cancel()
	if _, ok := <-ch; ok {
		t.Error("channel still open after its context ended")
	}
	open := s.Subscribe(ctx)
	must(t, s.Close())
	if _, ok := <-open; ok {
		t.Error("channel still open after Close")
	}
	if _, ok := <-s.Subscribe(ctx); ok {
		t.Error("subscribing to a closed store delivers events")
	}
}

func TestSlowSubscriberDoesNotBlockWriters(t *testing.T) {
	s, ctx := open(t), t.Context()
	ch := s.Subscribe(ctx)
	const n = 600
	for range n {
		must(t, s.AppendEvent(ctx, core.Event{}))
	}
	var last int64
	for received := 0; last != n; received++ {
		if received == n {
			t.Fatal("the newest event was dropped")
		}
		ev := <-ch
		if ev.Seq <= last {
			t.Fatalf("event %d after %d", ev.Seq, last)
		}
		last = ev.Seq
	}
}

func TestSubscribersSeeCommitOrder(t *testing.T) {
	s, ctx := open(t), t.Context()
	ch := s.Subscribe(ctx)
	const n = 200
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			for range n / 10 {
				if err := s.AppendEvent(ctx, core.Event{}); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	for want := int64(1); want <= n; want++ {
		if ev := <-ch; ev.Seq != want {
			t.Fatalf("got event %d, want %d", ev.Seq, want)
		}
	}
}

// fill sets every field of v to something that is not its zero value.
func fill(v reflect.Value) {
	switch v.Kind() {
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fill(v.Elem())
	case reflect.Struct:
		if v.Type() == reflect.TypeFor[time.Time]() {
			v.Set(reflect.ValueOf(time.Date(2026, 3, 4, 5, 6, 7, 89, time.UTC)))
			return
		}
		for i := range v.NumField() {
			fill(v.Field(i))
		}
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fill(v.Index(0))
	case reflect.Map:
		k, e := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
		fill(k)
		fill(e)
		v.Set(reflect.MakeMap(v.Type()))
		v.SetMapIndex(k, e)
	case reflect.String:
		v.SetString("x")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int64:
		v.SetInt(7)
	case reflect.Float64:
		v.SetFloat(1.5)
	default:
		panic("fill: " + v.Type().String())
	}
}

func filled[T any]() (v T) {
	fill(reflect.ValueOf(&v).Elem())
	return v
}

// A field that a stored document drops would silently change after a restart.
func TestRecordsKeepEveryField(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bento.db")
	s, ctx := openAt(t, path), t.Context()
	env, rev, ev := filled[core.Environment](), filled[core.Revision](), filled[core.Event]()
	pr, host, job, inst := filled[core.PRRecord](), filled[core.Host](), filled[core.JobRun](), filled[core.LogInstance]()
	token, base := filled[core.Token](), filled[core.Baseline]()
	must(t, s.CreateEnvironment(ctx, env, rev, ev))
	must(t, s.UpdatePRRecord(ctx, pr.PRKey, func(r *core.PRRecord) { *r = pr }))
	must(t, s.SaveHost(ctx, host))
	must(t, s.SaveJobRun(ctx, job))
	must(t, s.SaveLogInstance(ctx, inst))
	must(t, s.SaveToken(ctx, token))
	tests := filled[core.MainTests]()
	must(t, s.SaveVerifiedBaseline(ctx, base, tests))
	must(t, s.Close())

	s = openAt(t, path)
	env.Version, env.Revision, rev.Env, rev.Number, ev.Seq = 1, 1, env.ID, 1, 1
	check := func(got, want any, err error) {
		t.Helper()
		must(t, err)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("read back\n%+v\nwant\n%+v", got, want)
		}
	}
	gotEnv, err := s.Environment(ctx, env.ID)
	if gotEnv.UpdatedAt.IsZero() {
		t.Error("the time of the last change was not stored")
	}
	env.UpdatedAt = gotEnv.UpdatedAt // the store sets it
	check(gotEnv, env, err)
	gotRev, err := s.Revision(ctx, env.ID, 1)
	check(gotRev, rev, err)
	gotEvents, err := s.Events(ctx, "", 0, 0)
	check(gotEvents, []core.Event{ev}, err)
	gotPR, err := s.PRRecord(ctx, pr.PRKey)
	check(gotPR, pr, err)
	gotHosts, err := s.Hosts(ctx)
	check(gotHosts, []core.Host{host}, err)
	gotJob, err := s.JobRun(ctx, job.ID)
	check(gotJob, job, err)
	gotInst, err := s.LogInstances(ctx, inst.Env, inst.Component)
	check(gotInst, []core.LogInstance{inst}, err)
	gotToken, err := s.TokenByHash(ctx, token.Hash)
	check(gotToken, token, err)
	gotTokens, err := s.Tokens(ctx)
	check(gotTokens, []core.Token{token}, err)
	gotBase, ok, err := s.VerifiedBaseline(ctx)
	check(gotBase, base, err)
	gotTests, err := s.MainTests(ctx)
	check(gotTests, tests, err)
	if !ok {
		t.Error("verified baseline reported as absent")
	}
}

func TestResultsOfMainFromAnOlderVersion(t *testing.T) {
	s := open(t)
	must(t, s.SetKV(t.Context(), "store/main-tests", []byte(`{"e2e":{"passed":[{"class":"shop","name":"orders"}],"failed":[{"name":"signs in"}]}}`)))
	tests, err := s.MainTests(t.Context())
	must(t, err)
	if j := tests["e2e"]; len(j.Passed) != 1 || j.Passed[0].Name != "orders" || j.Passed[0].Seconds != nil || len(j.Failed) != 1 || !j.At.IsZero() {
		t.Errorf("read %+v", tests)
	}
}

func TestRecords(t *testing.T) {
	s, ctx := open(t), t.Context()
	key := core.PRKey{Repo: "api", Number: 4}

	rec, err := s.PRRecord(ctx, key)
	must(t, err)
	if !reflect.DeepEqual(rec, core.PRRecord{PRKey: key}) {
		t.Errorf("unknown pull request: %+v", rec)
	}

	if _, ok, err := s.Image(ctx, "r/api", "c1"); ok || err != nil {
		t.Errorf("unknown image: %v, %v", ok, err)
	}
	must(t, s.SaveImage(ctx, "r/api", "c1", "sha256:1"))
	must(t, s.SaveImage(ctx, "r/api", "c1", "sha256:2"))
	if d, ok, err := s.Image(ctx, "r/api", "c1"); d != "sha256:2" || !ok || err != nil {
		t.Errorf("image: %v, %v, %v", d, ok, err)
	}

	for _, tt := range []struct {
		save   func()
		failed bool
	}{
		{func() {}, false},
		{func() { must(t, s.SaveBuildResult(ctx, "api", "c1", false)) }, true},
		{func() { must(t, s.SaveBuildResult(ctx, "api", "c1", true)) }, false},
	} {
		tt.save()
		if failed, err := s.BuildFailed(ctx, "api", "c1"); failed != tt.failed || err != nil {
			t.Errorf("build failed: %v, %v, want %v", failed, err, tt.failed)
		}
	}

	must(t, s.SaveNewestMain(ctx, "api", "c1"))
	must(t, s.SaveNewestMain(ctx, "api", "c2"))
	newest, err := s.NewestMain(ctx)
	must(t, err)
	if !reflect.DeepEqual(newest, map[string]core.Commit{"api": "c2"}) {
		t.Errorf("newest main: %v", newest)
	}

	must(t, s.SaveGitCache(ctx, "api", "c1", "hashes:db", nil))
	if v, ok, err := s.GitCache(ctx, "api", "c1", "hashes:db"); len(v) != 0 || !ok || err != nil {
		t.Errorf("an empty cached value must count as cached: %v, %v, %v", v, ok, err)
	}
	if _, ok, err := s.GitCache(ctx, "api", "c2", "hashes:db"); ok || err != nil {
		t.Errorf("unknown cache entry: %v, %v", ok, err)
	}

	must(t, s.SetKV(ctx, "k", []byte("one")))
	must(t, s.SetKV(ctx, "k", []byte("two")))
	if v, ok, err := s.KV(ctx, "k"); string(v) != "two" || !ok || err != nil {
		t.Errorf("kv: %s, %v, %v", v, ok, err)
	}

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i, id := range []string{"j1", "j2", "j3"} {
		must(t, s.SaveJobRun(ctx, core.JobRun{ID: id, Env: "aaaaaa", StartedAt: base.Add(time.Duration(i) * time.Second)}))
	}
	runs, err := s.JobRuns(ctx, "aaaaaa", 2)
	must(t, err)
	if len(runs) != 2 || runs[0].ID != "j3" || runs[1].ID != "j2" {
		t.Errorf("job runs: %+v", runs)
	}
	_, err = s.JobRun(ctx, "nope")
	wantReason(t, err, core.ReasonNotFound)

	must(t, s.PutSecret(ctx, "a", "one", []byte("c1"), []byte("m1")))
	must(t, s.PutSecret(ctx, "a", "two", []byte("c2"), nil))
	must(t, s.PutSecret(ctx, "b", "one", []byte("c3"), nil))
	c, m, err := s.GetSecret(ctx, "a", "one")
	must(t, err)
	if string(c) != "c1" || string(m) != "m1" {
		t.Errorf("secret: %s, %s", c, m)
	}
	must(t, s.DeleteSecrets(ctx, "a", "one"))
	_, _, err = s.GetSecret(ctx, "a", "one")
	wantReason(t, err, core.ReasonNotFound)
	must(t, s.DeleteSecrets(ctx, "a", ""))
	a, err := s.ListSecrets(ctx, "a")
	must(t, err)
	b, err := s.ListSecrets(ctx, "b")
	must(t, err)
	if len(a) != 0 || len(b) != 1 {
		t.Errorf("after deleting scope a: %v and %v", a, b)
	}
}

func TestOneTimeTokenIsRedeemedOnce(t *testing.T) {
	s, ctx := open(t), t.Context()
	must(t, s.SaveToken(ctx, core.Token{ID: "t1", Hash: "h1"}))
	const n = 8
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { errs[i] = s.DeleteToken(ctx, "t1") })
	}
	wg.Wait()
	won := 0
	for _, err := range errs {
		if err == nil {
			won++
		} else {
			wantReason(t, err, core.ReasonNotFound)
		}
	}
	if won != 1 {
		t.Errorf("%d callers redeemed one token", won)
	}
	_, err := s.TokenByHash(ctx, "h1")
	wantReason(t, err, core.ReasonNotFound)
}

func TestPruneHistory(t *testing.T) {
	s, ctx := open(t), t.Context()
	cutoff := time.Now().Add(-30 * 24 * time.Hour)
	old, recent := cutoff.Add(-time.Hour), cutoff.Add(time.Hour)

	for id, at := range map[core.EnvID]*time.Time{"oldenv": &old, "newenv": &recent, "living": nil} {
		create(t, s, id, string(id))
		if at != nil {
			must(t, update(s, id, func(e *core.Environment) { e.State, e.DestroyedAt = core.StateDestroyed, at }))
		}
		must(t, s.SaveJobRun(ctx, core.JobRun{ID: "old-" + string(id), Env: id, StartedAt: old}))
		must(t, s.SaveJobRun(ctx, core.JobRun{ID: "new-" + string(id), Env: id, StartedAt: recent}))
	}
	must(t, s.SaveLogInstance(ctx, core.LogInstance{ID: "ended", Env: "living", StartedAt: old, EndedAt: &old}))
	must(t, s.SaveLogInstance(ctx, core.LogInstance{ID: "running", Env: "living", StartedAt: old}))
	must(t, s.AppendEvent(ctx, core.Event{Env: "living", At: old, Message: "old"}))
	must(t, s.SaveToken(ctx, core.Token{ID: "expired", Hash: "1", ExpiresAt: &old}))
	must(t, s.SaveToken(ctx, core.Token{ID: "forever", Hash: "2"}))

	must(t, s.PruneHistory(ctx, cutoff))

	envs, err := s.Environments(ctx, true)
	must(t, err)
	if len(envs) != 2 {
		t.Errorf("%d environments left, want newenv and living", len(envs))
	}
	_, err = s.Revision(ctx, "oldenv", 1)
	wantReason(t, err, core.ReasonNotFound)
	for env, want := range map[core.EnvID]int{"oldenv": 0, "newenv": 1, "living": 1} {
		runs, err := s.JobRuns(ctx, env, 0)
		must(t, err)
		if len(runs) != want {
			t.Errorf("%s: %d job runs left, want %d", env, len(runs), want)
		}
	}
	insts, err := s.LogInstances(ctx, "living", "")
	must(t, err)
	if len(insts) != 1 || insts[0].ID != "running" {
		t.Errorf("log instances left: %+v", insts)
	}
	evs, err := s.RecentEvents(ctx, core.EventFilter{Env: "living"})
	must(t, err)
	if len(evs) != 1 || evs[0].Message != "created" {
		t.Errorf("events left: %+v", evs)
	}
	tokens, err := s.Tokens(ctx)
	must(t, err)
	if len(tokens) != 1 || tokens[0].ID != "forever" {
		t.Errorf("tokens left: %+v", tokens)
	}
}

func TestPruneHistoryKeepsTheRevisionsThatAreNeeded(t *testing.T) {
	s, ctx := open(t), t.Context()
	cutoff := time.Now().Add(-30 * 24 * time.Hour)
	create(t, s, "living", "living")
	add := func(at time.Time) {
		t.Helper()
		_, err := s.UpdateEnvironment(ctx, "living", func(e *core.Environment) (*core.Revision, []core.Event, error) {
			e.Applied.Revision, e.Applied.StartedRev = 3, 4
			return &core.Revision{CreatedAt: at.In(time.FixedZone("", 5*3600)), Components: map[string]core.Pin{"api": {Commit: core.Commit(fmt.Sprint("c", e.Revision+1))}}}, nil, nil
		})
		must(t, err)
	}
	for i := range 28 { // 2 to 29
		add(cutoff.Add(time.Duration(i-40) * time.Hour))
	}
	for i := range 15 { // 30 to 44
		add(cutoff.Add(time.Duration(i+1) * time.Hour))
	}
	must(t, s.SaveJobRun(ctx, core.JobRun{ID: "j", Env: "living", Revision: 6, StartedAt: time.Now()}))
	for _, n := range []int{2, 4, 29} {
		must(t, s.SaveImage(ctx, "r/api", core.Commit(fmt.Sprint("c", n)), "sha256:1"))
		must(t, s.SaveBuildResult(ctx, "api", core.Commit(fmt.Sprint("c", n)), false))
	}
	must(t, s.PruneHistory(ctx, cutoff))

	revs, err := s.Revisions(ctx, "living")
	must(t, err)
	var got []int
	for _, r := range revs {
		got = append(got, r.Number)
	}
	// 29 was in use until 30 was made, after the cutoff.
	want := []int{44, 43, 42, 41, 40, 39, 38, 37, 36, 35, 34, 33, 32, 31, 30, 29, 6, 4, 3, 1}
	if !slices.Equal(got, want) {
		t.Errorf("revisions %v, want %v", got, want)
	}

	// What was found out about images goes by its own age, and stays while a revision has the commit.
	must(t, s.PruneHistory(ctx, time.Now().Add(time.Hour)))
	for commit, want := range map[core.Commit]bool{"c2": false, "c4": true, "c29": true} {
		if _, ok, err := s.Image(ctx, "r/api", commit); ok != want || err != nil {
			t.Errorf("image of %s: %v, %v, want %v", commit, ok, err, want)
		}
	}
	for commit, want := range map[core.Commit]bool{"c2": false, "c4": true, "c29": false} {
		if failed, err := s.BuildFailed(ctx, "api", commit); failed != want || err != nil {
			t.Errorf("build of %s: %v, %v, want %v", commit, failed, err, want)
		}
	}
	if revs, err = s.Revisions(ctx, "living"); err != nil || len(revs) != 10+3 {
		t.Errorf("%d revisions of an old environment, want the ten newest, the first and those in use: %v", len(revs), err)
	}
}

func TestPruneHistoryRemovesTheNotesOfWhatIsGone(t *testing.T) {
	s, ctx := open(t), t.Context()
	cutoff := time.Now().Add(-30 * 24 * time.Hour)
	old, recent := cutoff.Add(-time.Hour), cutoff.Add(time.Hour)
	create(t, s, "living", "living")
	create(t, s, "gonenv", "gonenv")
	must(t, update(s, "gonenv", func(e *core.Environment) { e.State, e.DestroyedAt = core.StateDestroyed, &recent }))
	must(t, s.SaveJobRun(ctx, core.JobRun{ID: "young", Env: "living", StartedAt: recent}))
	must(t, s.SaveJobRun(ctx, core.JobRun{ID: "old", Env: "living", StartedAt: old}))

	kept := map[string]bool{
		"job/young": true, "job/old": false, "job/unknown": false,
		"verdict/living": true, "verdict/gonenv": false,
		"containers/living": true, "containers/gonenv": false, "containers/unknown": false,
		"main-heads:api": true,
	}
	for i, tt := range []struct {
		rec  core.PRRecord
		keep bool
	}{
		{core.PRRecord{LastCommentAt: "1"}, true}, // open, however old
		{core.PRRecord{ClosedAt: old}, false},
		{core.PRRecord{ClosedAt: old, Dismissed: true}, false},
		{core.PRRecord{ClosedAt: recent}, true},
		{core.PRRecord{ClosedAt: old, Env: "living"}, true},
		{core.PRRecord{ClosedAt: old, Env: "gonenv"}, false},
	} {
		key := core.PRKey{Repo: "api", Number: i + 1}
		must(t, s.UpdatePRRecord(ctx, key, func(r *core.PRRecord) { *r = tt.rec }))
		kept["intake-pr:"+key.String()] = tt.keep
	}
	for key := range kept {
		must(t, s.SetKV(ctx, key, []byte("{}")))
	}
	must(t, s.PruneHistory(ctx, cutoff))
	for key, want := range kept {
		if _, ok, err := s.KV(ctx, key); ok != want || err != nil {
			t.Errorf("%s: kept %v, want %v (%v)", key, ok, want, err)
		}
	}
	records, err := s.PRRecords(ctx)
	must(t, err)
	if len(records) != 3 {
		t.Errorf("records left: %+v", records)
	}
}

func TestOpenPathWithSpecialCharacters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a b?c#d%20&e=f", "bento.db")
	s := openAt(t, path)
	must(t, s.SetKV(t.Context(), "k", []byte("v")))
	info, err := os.Stat(path)
	must(t, err)
	if info.Mode().Perm() != 0o600 {
		t.Errorf("database mode is %v", info.Mode())
	}
	must(t, s.Close())
	must(t, s.Close())
	if err := s.SetKV(t.Context(), "k", nil); err == nil {
		t.Error("a closed store accepts writes")
	}
}
