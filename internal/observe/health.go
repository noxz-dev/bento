package observe

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"
)

const (
	// startGrace is the time in which a main loop may not have finished a pass yet.
	startGrace   = 5 * time.Minute
	checkTimeout = 5 * time.Second
	snapshotAge  = 30 * time.Minute
)

// verdict is the answer of a health endpoint. Checks maps every check to "ok"
// or to what is wrong. It is readable without a sign-in, so it holds no error
// texts of other systems.
type verdict struct {
	OK      bool              `json:"ok"`
	Failing []string          `json:"failing,omitempty"`
	Checks  map[string]string `json:"checks"`
}

func judge(problems map[string]string) verdict {
	v := verdict{Checks: map[string]string{}}
	for _, name := range slices.Sorted(maps.Keys(problems)) {
		if v.Checks[name] = "ok"; problems[name] != "" {
			v.Checks[name] = problems[name]
			v.Failing = append(v.Failing, name)
		}
	}
	v.OK = len(v.Failing) == 0
	return v
}

func (v verdict) serve(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if !v.OK {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	_ = json.NewEncoder(w).Encode(v)
}

func (o *Observer) live() verdict {
	problems := map[string]string{}
	for _, l := range o.Loops {
		problems[l.Name] = ""
		last := l.Last()
		if last.IsZero() {
			last = o.started.Add(startGrace)
		}
		if silent := time.Since(last); silent > l.Max {
			problems[l.Name] = fmt.Sprintf("no progress for %s", silent.Round(time.Second))
		}
	}
	return judge(problems)
}

// Live is nil while every main loop makes progress.
func (o *Observer) Live() error {
	if v := o.live(); !v.OK {
		return fmt.Errorf("no progress: %s", strings.Join(v.Failing, ", "))
	}
	return nil
}

func (o *Observer) ready(ctx context.Context) verdict {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	problems := map[string]string{"store": "", "runner": "", "snapshot": ""}
	if _, err := o.Store.Hosts(ctx); err != nil {
		problems["store"] = "cannot be read"
	}
	hosts, err := o.Hosts(ctx)
	connected := false
	for _, h := range hosts {
		connected = connected || h.Connected
	}
	if err != nil || !connected {
		problems["runner"] = "no runner is connected"
	}
	for name, h := range o.Shared() {
		problems["shared:"+name] = ""
		if !h.OK {
			problems["shared:"+name] = "does not pass its check"
		}
	}
	switch at := o.Snapshot(); {
	case at.IsZero():
		problems["snapshot"] = "none was taken yet"
	case time.Since(at) > snapshotAge:
		problems["snapshot"] = fmt.Sprintf("the last one is %s old", time.Since(at).Round(time.Minute))
	}
	return judge(problems)
}

// Healthz answers whether the process works at all.
func (o *Observer) Healthz() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { o.live().serve(w) })
}

// Readyz answers whether environments can be created and restored.
func (o *Observer) Readyz() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { o.ready(r.Context()).serve(w) })
}

// Heartbeat calls the external URL, unless the process is not alive or none is configured.
func (o *Observer) Heartbeat(ctx context.Context) error {
	url := o.Config().Alerts.Heartbeat
	if url == "" {
		return nil
	}
	if err := o.Live(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return errorWithout(url, err)
	}
	res, err := o.Client.Do(req)
	if err != nil {
		return errorWithout(url, err)
	}
	res.Body.Close()
	if res.StatusCode >= 300 {
		return fmt.Errorf("the heartbeat URL answers %s", res.Status)
	}
	return nil
}
