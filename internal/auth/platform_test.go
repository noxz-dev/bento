package auth_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"bento/internal/auth"
	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/reconciler"
)

func TestSharedServiceIsToldAboutEnvironments(t *testing.T) {
	var got reconciler.HookNotice
	var env string
	status := http.StatusNoContent
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/base/hooks/env" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("%s %s %s", r.Method, r.URL.Path, r.Header.Get("Content-Type"))
		}
		env, got = r.Header.Get("X-Bento-Environment"), reconciler.HookNotice{}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()
	p := auth.NewPlatform(&config.Config{})
	d := core.Descriptor{Component: "auth", Shared: &core.SharedSpec{URL: srv.URL + "/base/", EnvHook: "/hooks/env"}}
	n := reconciler.HookNotice{Event: reconciler.HookCreated, Name: "shop", ID: "k3f9q2", Hostnames: map[string]string{"app": "app-shop.envs.example.test"}}

	if err := p.Call(t.Context(), d, n); err != nil {
		t.Fatal(err)
	}
	if env != "shop" || got.Event != "created" || got.ID != "k3f9q2" || got.Hostnames["app"] != "app-shop.envs.example.test" {
		t.Errorf("notice %+v for %q", got, env)
	}
	for _, s := range []int{http.StatusFound, http.StatusConflict, http.StatusInternalServerError} {
		if status = s; p.Call(t.Context(), d, n) == nil {
			t.Errorf("status %d was taken for acceptance", s)
		}
	}
	srv.Close()
	if err := p.Call(t.Context(), d, n); !core.IsReason(err, core.ReasonSharedServerDown) {
		t.Errorf("service down: %v", err)
	}
}

func TestTestIdentityToken(t *testing.T) {
	answer := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/test-token" || r.Header.Get("X-Bento-Environment") != "shop" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		_, _ = io.WriteString(w, answer)
	}))
	defer srv.Close()
	p := auth.NewPlatform(&config.Config{})
	d := core.Descriptor{Component: "auth", Shared: &core.SharedSpec{URL: srv.URL, TestToken: "/test-token"}}
	for _, answer = range []string{"tok.en\n", `{"token":"tok.en","expires_at":"2027-01-31T14:00:00Z"}`} {
		login, err := p.TestLogin(t.Context(), d, "shop")
		if err != nil || login.Token != "tok.en" || strings.HasPrefix(answer, "{") != (login.ExpiresAt != nil) {
			t.Errorf("%s: %+v %v", answer, login, err)
		}
	}
	for _, answer = range []string{"", "{}", "<!doctype html>", `{"token":"tok.en","expires_at":1893456000}`, `"tok.en"`} {
		if _, err := p.TestLogin(t.Context(), d, "shop"); err == nil {
			t.Errorf("%q was taken for a token", answer)
		}
	}
}
