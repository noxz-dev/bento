package api_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"bento/internal/api"
	"bento/internal/core"
	"bento/internal/local/bundle"
)

type forMachines struct{ from []string }

func (f *forMachines) Bundle(_ context.Context, from string) (bundle.Bundle, error) {
	f.from = append(f.from, from)
	if from == "nowhere" {
		return bundle.Bundle{}, core.Errorf(core.ReasonNotFound, "there is no environment nowhere")
	}
	return bundle.Bundle{From: from, Nginx: "an-nginx"}, nil
}
func (*forMachines) TestToken(context.Context) (core.Login, error) {
	return core.Login{Token: "a-token"}, nil
}

func TestDevelopersMachines(t *testing.T) {
	m, busy := &forMachines{}, false
	f := setup(t, func(d *api.Deps) {
		d.Local = m
		d.Preview = func(id core.Identity) error {
			if busy {
				return core.Errorf(core.ReasonRateLimited, "too many")
			}
			return nil
		}
	})
	for _, who := range []string{"user", "agent"} {
		if rec := f.do(who, "GET", "/api/v1/local/bundle?from=shop", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "an-nginx") {
			t.Errorf("%s: %d %s", who, rec.Code, rec.Body)
		}
	}
	if len(m.from) != 2 || m.from[0] != "shop" {
		t.Errorf("asked for %v", m.from)
	}
	if rec := f.do("user", "POST", "/api/v1/local/test-token", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "a-token") {
		t.Errorf("test token: %d %s", rec.Code, rec.Body)
	}
	if rec := f.do("user", "GET", "/api/v1/local/bundle?from=nowhere", ""); rec.Code != http.StatusNotFound {
		t.Errorf("an unknown environment: %d", rec.Code)
	}
	for _, who := range []string{"", "pipeline", "runner"} {
		for _, call := range [][2]string{{"GET", "bundle"}, {"POST", "test-token"}} {
			if rec := f.do(who, call[0], "/api/v1/local/"+call[1], ""); rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
				t.Errorf("%q may call %s: %d", who, call[1], rec.Code)
			}
		}
	}
	busy = true
	for _, call := range [][2]string{{"GET", "bundle"}, {"POST", "test-token"}} {
		if rec := f.do("user", call[0], "/api/v1/local/"+call[1], ""); rec.Code != http.StatusTooManyRequests {
			t.Errorf("%s above the limit: %d", call[1], rec.Code)
		}
	}
	if rec := setup(t).do("user", "GET", "/api/v1/local/bundle", ""); rec.Code != http.StatusNotFound {
		t.Errorf("a service without it answers %d", rec.Code)
	}
}
