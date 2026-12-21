// Package rabbitmq manages one vhost and one user per environment through the
// management API.
package rabbitmq

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"bento/internal/core"
	"bento/internal/driver/internal/engine"
)

const (
	defaultAdminPort = 15672
	policyName       = "bento-limits"

	maxConnections = 200
	maxQueues      = 1000
	maxLength      = 100_000
	maxLengthBytes = 256 << 20
	maxAge         = 24 * time.Hour
)

type driver struct {
	engine.Server
	base   string
	client *http.Client
}

type object map[string]any

func Open(s engine.Server) (core.Driver, error) {
	port := defaultAdminPort
	if s.Dep.Server != nil && s.Dep.Server.AdminPort != 0 {
		port = s.Dep.Server.AdminPort
	}
	addr := s.Target.Addr(port)
	tlsConfig, err := s.TLS(addr)
	if err != nil {
		return nil, err
	}
	scheme := "http"
	if tlsConfig != nil {
		scheme = "https"
	}
	return &driver{Server: s, base: scheme + "://" + addr + "/api/", client: &http.Client{
		Timeout:   30 * time.Second,
		Transport: &http.Transport{DialContext: s.Dial, TLSClientConfig: tlsConfig, MaxIdleConns: 1, IdleConnTimeout: 30 * time.Second},
	}}, nil
}

func (d *driver) Close() error {
	d.client.CloseIdleConnections()
	return nil
}

// call sends one request. A DELETE of something absent is a success.
func (d *driver) call(ctx context.Context, method string, path []string, body, out any) error {
	escaped := make([]string, len(path))
	for i, p := range path {
		escaped[i] = url.PathEscape(p)
	}
	var payload io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		payload = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, d.base+strings.Join(escaped, "/"), payload)
	if err != nil {
		return err
	}
	req.SetBasicAuth(d.Target.AdminUser, d.Target.AdminPass)
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.client.Do(req)
	if err != nil {
		return d.Down(err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound && method == http.MethodDelete:
		return nil
	case resp.StatusCode == http.StatusUnauthorized, resp.StatusCode == http.StatusBadGateway, resp.StatusCode == http.StatusServiceUnavailable:
		return d.Down(fmt.Errorf("management API answered %s", resp.Status))
	case resp.StatusCode >= 300:
		text, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("management API answered %s: %s", resp.Status, text)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (d *driver) Check(ctx context.Context) error {
	// Lists users, which only an administrator may do.
	var users []struct{}
	if err := d.call(ctx, http.MethodGet, []string{"users"}, nil, &users); err != nil {
		return d.Down(err)
	}
	return nil
}

func (d *driver) Create(ctx context.Context, t core.Tenant) error {
	vhost, user := d.Vhost(t.Env), d.User(t.Env)
	for _, step := range []struct {
		path []string
		body any
	}{
		{[]string{"vhosts", vhost}, object{}},
		// An operator policy also caps queues whose own arguments ask for more,
		// and no other policy replaces it.
		{[]string{"operator-policies", vhost, policyName}, object{
			"pattern": ".*", "apply-to": "queues", "priority": 0,
			"definition": object{"max-length": maxLength, "max-length-bytes": maxLengthBytes, "message-ttl": maxAge.Milliseconds()},
		}},
		{[]string{"vhost-limits", vhost, "max-connections"}, object{"value": maxConnections}},
		{[]string{"vhost-limits", vhost, "max-queues"}, object{"value": maxQueues}},
		{[]string{"users", user}, object{"password": t.Password, "tags": ""}},
		{[]string{"permissions", vhost, user}, object{"configure": ".*", "write": ".*", "read": ".*"}},
	} {
		if err := d.call(ctx, http.MethodPut, step.path, step.body, nil); err != nil {
			return d.Fail(err, "create the vhost")
		}
	}
	return nil
}

func (d *driver) Reset(ctx context.Context, t core.Tenant) error {
	if err := d.Remove(ctx, t.Env); err != nil {
		return err
	}
	return d.Create(ctx, t)
}

func (d *driver) Remove(ctx context.Context, env core.EnvID) error {
	if err := d.dropUser(ctx, env); err != nil {
		return err
	}
	return d.Fail(d.call(ctx, http.MethodDelete, []string{"vhosts", d.Vhost(env)}, nil, nil), "remove the vhost")
}

func (d *driver) Rotate(ctx context.Context, t core.Tenant) error {
	// The broker keeps connections open after a password change, and closes them
	// when their user is deleted.
	if err := d.dropUser(ctx, t.Env); err != nil {
		return err
	}
	return d.Create(ctx, t)
}

func (d *driver) dropUser(ctx context.Context, env core.EnvID) error {
	return d.Fail(d.call(ctx, http.MethodDelete, []string{"users", d.User(env)}, nil, nil), "remove the user")
}

func (d *driver) List(ctx context.Context) ([]core.Tenancy, error) {
	var vhosts, users []struct {
		Name string `json:"name"`
	}
	var queues []struct {
		Vhost string `json:"vhost"`
		Bytes int64  `json:"message_bytes"`
	}
	for path, out := range map[string]any{"vhosts": &vhosts, "users": &users, "queues": &queues} {
		if err := d.call(ctx, http.MethodGet, []string{path}, nil, out); err != nil {
			return nil, d.Fail(err, "list the vhosts")
		}
	}
	size := map[string]int64{}
	for _, q := range queues {
		size[q.Vhost] += q.Bytes
	}
	var out []core.Tenancy
	for _, r := range append(vhosts, users...) {
		if t, ok := d.Tenancy(r.Name, size[r.Name]); ok {
			out = append(out, t)
		}
	}
	return out, nil
}
