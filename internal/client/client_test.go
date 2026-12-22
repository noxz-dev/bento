package client_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"bento/internal/api"
	"bento/internal/api/apitest"
	"bento/internal/client"
	"bento/internal/core"
)

var admin = core.Identity{Kind: core.IdentityUser, ID: "anna@example.test", Admin: true}

func serve(t *testing.T, ops core.Operations) *client.Client {
	srv := httptest.NewServer(api.New(api.Deps{Ops: ops, Auth: &apitest.Auth{Users: map[string]core.Identity{"good": admin}}}))
	t.Cleanup(srv.Close)
	return client.New(srv.URL, client.Static("good"))
}

// fill gives every field that travels as JSON a value, so a field that gets lost
// on the way shows up as a difference.
func fill(v reflect.Value, name string) {
	switch v.Interface().(type) {
	case core.Duration:
		v.Set(reflect.ValueOf(core.Duration(90 * time.Second)))
		return
	case time.Time:
		v.Set(reflect.ValueOf(time.Date(2027, 1, 31, 14, 0, 0, 5000, time.UTC)))
		return
	case core.IdentityKind:
		v.SetString("agent")
		return
	}
	switch v.Kind() {
	case reflect.String:
		v.SetString("a/" + strings.ToLower(name) + " %1")
	case reflect.Int, reflect.Int64:
		v.SetInt(int64(len(name) + 1))
	case reflect.Float64:
		v.SetFloat(1.5)
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fill(v.Elem(), name)
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		if v.Type().Elem().Kind() == reflect.Uint8 {
			v.SetBytes([]byte("raw \x00\xff"))
			return
		}
		fill(v.Index(0), name)
	case reflect.Map:
		key, value := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
		fill(key, name)
		fill(value, name)
		v.Set(reflect.MakeMap(v.Type()))
		v.SetMapIndex(key, value)
	case reflect.Struct:
		for i := range v.NumField() {
			f := v.Type().Field(i)
			if f.Tag.Get("json") != "-" {
				fill(v.Field(i), f.Name)
			}
		}
	default:
		panic(fmt.Sprintf("cannot fill %s", v.Type()))
	}
}

func TestEveryOperationSurvivesTheRoundTrip(t *testing.T) {
	iface := reflect.TypeFor[core.Operations]()
	for i := range iface.NumMethod() {
		m := iface.Method(i)
		t.Run(m.Name, func(t *testing.T) {
			ops := apitest.New()
			c := serve(t, ops)

			in := []reflect.Value{reflect.ValueOf(t.Context()), reflect.ValueOf(core.Identity{ID: "ignored"})}
			var sent []any
			for j := 2; j < m.Type.NumIn(); j++ {
				v := reflect.New(m.Type.In(j)).Elem()
				fill(v, fmt.Sprint("argument ", j))
				in = append(in, v)
				sent = append(sent, v.Interface())
			}
			if m.Name == "SetOwners" { // the API lets nobody hand out the admin role
				sent = []any{sent[0], []core.Identity{{Kind: "agent", ID: "a/id %1", Name: "a/name %1", Responsible: "a/responsible %1"}}, sent[2]}
			}

			var want []any
			switch m.Name {
			case "Events":
				ops.Set(m.Name, []core.Event{{Seq: 1000, Message: "x"}})
			case "JobReport":
				want = []any{"näme \"1\".xml", []byte("raw \x00\xff")}
				ops.Set(m.Name, apitest.Report{Name: want[0].(string), Content: want[1].([]byte)})
			default:
				if m.Type.NumOut() == 2 {
					v := reflect.New(m.Type.Out(0)).Elem()
					fill(v, "answer")
					want = []any{v.Interface()}
					ops.Set(m.Name, v.Interface())
				}
			}

			out := reflect.ValueOf(c).MethodByName(m.Name).Call(in)
			if err := out[len(out)-1].Interface(); err != nil {
				t.Fatal(err)
			}
			calls := ops.Calls(m.Name)
			if len(calls) != 1 || !calls[0].Actor.Same(admin) || !reflect.DeepEqual(calls[0].Args, sent) {
				t.Fatalf("the operation received\n%+v\nwant\n%+v", calls, sent)
			}
			if m.Name == "Events" {
				if ev := <-out[0].Interface().(<-chan core.Event); ev.Seq != 1000 || ev.Message != "x" {
					t.Fatalf("event %+v", ev)
				}
				return
			}
			for k, w := range want {
				if got := out[k].Interface(); !reflect.DeepEqual(got, w) {
					a, _ := json.Marshal(got)
					b, _ := json.Marshal(w)
					t.Errorf("answer\n%s\nwant\n%s", a, b)
				}
			}

			ops.Set(m.Name, &core.Error{Reason: core.ReasonDataResetRequired, Message: "m", Component: "c", Missing: []string{"001.sql"}})
			out = reflect.ValueOf(c).MethodByName(m.Name).Call(in)
			err, _ := out[len(out)-1].Interface().(*core.Error)
			if err == nil || err.Reason != core.ReasonDataResetRequired || err.Message != "m" || err.Component != "c" || len(err.Missing) != 1 {
				t.Errorf("error %+v", err)
			}
		})
	}
}

func TestEventsContinueAfterADroppedConnection(t *testing.T) {
	var connects atomic.Int32
	after := make(chan string, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		after <- r.URL.Query().Get("after")
		switch connects.Add(1) {
		case 1:
			fmt.Fprint(w, ": connected\n\nid: 5\ndata: {\"seq\":5}\n\nid: 6\nda") // cut in the middle
		case 2:
			w.WriteHeader(http.StatusBadGateway)
		case 3:
			fmt.Fprint(w, "data: {\"seq\":5}\n\ndata: {\"seq\":6}\n\n")
		default:
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"error":{"reason":"unauthorized","message":"expired"}}`)
		}
	}))
	t.Cleanup(srv.Close)
	events, err := client.New(srv.URL, client.Static("t")).Events(t.Context(), core.Identity{}, "", 4)
	if err != nil {
		t.Fatal(err)
	}
	var got []int64
	for ev := range events {
		got = append(got, ev.Seq)
	}
	if fmt.Sprint(got) != "[5 6]" {
		t.Errorf("events %v", got)
	}
	if a, b, c := <-after, <-after, <-after; a != "4" || b != "5" || c != "5" {
		t.Errorf("asked after %s, %s, %s", a, b, c)
	}
}

func TestUnixSocket(t *testing.T) {
	dir, err := os.MkdirTemp("", "bento") // t.TempDir is too long for a socket address
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "s")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	ops := apitest.New()
	handler := api.New(api.Deps{Ops: ops, Fixed: &admin})
	local := &httptest.Server{Listener: listener, Config: &http.Server{Handler: handler}}
	local.Start()
	defer local.Close()

	if _, err := client.NewUnix(socket).Create(t.Context(), core.Identity{}, core.CreateRequest{Name: "shop"}); err != nil {
		t.Fatal(err)
	}
	if err := client.NewUnix(socket).DeleteSecret(t.Context(), core.Identity{}, "x"); err != nil {
		t.Errorf("admin work: %v", err)
	}
	if got := ops.Calls("Create"); len(got) != 1 || got[0].Actor != admin {
		t.Errorf("calls %+v", got)
	}

	// The same handler on a port would let every web page in.
	open := httptest.NewServer(handler)
	defer open.Close()
	if _, err := client.New(open.URL, client.Static("x")).List(t.Context(), core.Identity{}); !core.IsReason(err, core.ReasonForbidden) {
		t.Errorf("over TCP: %v", err)
	}
}

func TestErrorsOfOtherServers(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	c := client.New(srv.URL, client.Static("t"))
	if _, err := c.List(t.Context(), core.Identity{}); err == nil || !strings.Contains(err.Error(), "check that the address") {
		t.Errorf("error %v", err)
	}
	srv.Close()
	if _, err := c.List(t.Context(), core.Identity{}); err == nil || !strings.Contains(err.Error(), "does not answer") {
		t.Errorf("error %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.List(ctx, core.Identity{}); err != context.Canceled {
		t.Errorf("error %v", err)
	}
}
