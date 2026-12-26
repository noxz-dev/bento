// Package client is the HTTP side of core.Operations. Every method ignores the
// actor it is given: the token decides who the caller is.
package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"bento/internal/api"
	"bento/internal/api/wire"
	"bento/internal/core"
	"bento/internal/urls"
)

const maxAnswer = 32 << 20

type Client struct {
	base  string
	token func(ctx context.Context) (string, error) // nil for none
	http  *http.Client
}

var _ core.Operations = (*Client)(nil)

// New returns a client for the control address, such as https://bento.example.internal.
// token is asked before each request, so a short-lived one can be renewed.
func New(server string, token func(ctx context.Context) (string, error)) *Client {
	return &Client{base: strings.TrimSuffix(server, "/") + api.Base, token: token, http: &http.Client{
		Transport: urls.Transport,
		// Nothing in the API redirects. Following one could carry a token elsewhere.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// NewDial returns a client for a server that gives every request the same
// identity (api.Deps.Fixed). It sends no token. dial opens each connection, and
// a *core.Error from it is returned as it is.
func NewDial(dial func(ctx context.Context) (net.Conn, error)) *Client {
	return &Client{base: "http://bento" + api.Base, http: &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) },
	}}}
}

// Static is a token that does not change.
func Static(token string) func(context.Context) (string, error) {
	return func(context.Context) (string, error) { return token, nil }
}

func (c *Client) send(ctx context.Context, method, path string, q url.Values, body any) (*http.Response, error) {
	var payload io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, core.Wrap(core.ReasonInternal, err, "encode the request")
		}
		payload = bytes.NewReader(raw)
	}
	target := c.base + path
	if len(q) > 0 {
		target += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, target, payload)
	if err != nil {
		return nil, core.Wrap(core.ReasonInvalidRequest, err, "the server address %q is not valid", c.base)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != nil {
		token, err := c.token(ctx)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if e, ok := errors.AsType[*core.Error](err); ok {
			return nil, e
		}
		return nil, core.Wrap(core.ReasonInternal, err, "the Bento server at %s does not answer", strings.TrimSuffix(c.base, api.Base))
	}
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		return res, nil
	}
	defer res.Body.Close()
	var e wire.ErrorBody
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&e); err != nil || e.Error.Reason == "" {
		return nil, core.Errorf(core.ReasonInternal, "%s answered with status %d and no Bento error; check that the address is a Bento server", strings.TrimSuffix(c.base, api.Base), res.StatusCode)
	}
	return nil, e.Error.Core()
}

// call sends one request and decodes its answer into T; struct{} for none.
func call[T any](ctx context.Context, c *Client, method, path string, q url.Values, body any) (T, error) {
	var out T
	res, err := c.send(ctx, method, path, q, body)
	if err != nil {
		return out, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNoContent {
		return out, nil
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxAnswer)).Decode(&out); err != nil {
		return out, core.Wrap(core.ReasonInternal, err, "the answer of the Bento server cannot be read")
	}
	return out, nil
}

func do(ctx context.Context, c *Client, method, path string, body any) error {
	_, err := call[struct{}](ctx, c, method, path, nil, body)
	return err
}

func env(name string, rest string) string { return "/environments/" + url.PathEscape(name) + rest }

type values struct{ url.Values }

func (v values) str(name, s string) values {
	if s != "" {
		v.Set(name, s)
	}
	return v
}

func (v values) num(name string, n int64) values {
	if n != 0 {
		v.Set(name, strconv.FormatInt(n, 10))
	}
	return v
}

func (v values) time(name string, t time.Time) values {
	if !t.IsZero() {
		v.Set(name, t.Format(time.RFC3339Nano))
	}
	return v
}

func query() values { return values{url.Values{}} }

type object map[string]any

func (c *Client) change(ctx context.Context, name, action string, body any) (core.ChangeResult, error) {
	return call[core.ChangeResult](ctx, c, "POST", env(name, "/"+action), nil, body)
}

func (c *Client) Me(ctx context.Context) (api.Me, error) {
	return call[api.Me](ctx, c, "GET", "/me", nil, nil)
}

func (c *Client) Create(ctx context.Context, _ core.Identity, req core.CreateRequest) (core.ChangeResult, error) {
	return call[core.ChangeResult](ctx, c, "POST", "/environments", nil, req)
}

func (c *Client) Update(ctx context.Context, _ core.Identity, name string, req core.UpdateRequest) (core.ChangeResult, error) {
	return call[core.ChangeResult](ctx, c, "PATCH", env(name, ""), nil, req)
}

func (c *Client) List(ctx context.Context, _ core.Identity) ([]core.Summary, error) {
	return call[[]core.Summary](ctx, c, "GET", "/environments", nil, nil)
}

func (c *Client) Describe(ctx context.Context, _ core.Identity, name string) (core.Status, error) {
	return call[core.Status](ctx, c, "GET", env(name, ""), nil, nil)
}

func (c *Client) Wait(ctx context.Context, _ core.Identity, name string, req core.WaitRequest) (core.WaitResult, error) {
	return call[core.WaitResult](ctx, c, "POST", env(name, "/wait"), nil, req)
}

func (c *Client) Timeline(ctx context.Context, _ core.Identity, f core.AuditFilter) ([]core.Event, error) {
	q := query().str("env", f.Env).str("actor", f.Actor).str("type", f.Type).num("before", f.Before).num("limit", int64(f.Limit))
	return call[[]core.Event](ctx, c, "GET", "/audit", q.Values, nil)
}

func (c *Client) Revisions(ctx context.Context, _ core.Identity, name string) ([]core.Revision, error) {
	return call[[]core.Revision](ctx, c, "GET", env(name, "/revisions"), nil, nil)
}

func (c *Client) Logs(ctx context.Context, _ core.Identity, name string, l core.LogsRequest) (core.LogPage, error) {
	q := query().str("component", l.Component).str("instance", l.Instance).num("revision", int64(l.Revision)).
		time("since", l.Since).time("until", l.Until).num("tail", int64(l.Tail))
	return call[core.LogPage](ctx, c, "GET", env(name, "/logs"), q.Values, nil)
}

func (c *Client) LogInstances(ctx context.Context, _ core.Identity, name, component string) ([]core.LogInstance, error) {
	return call[[]core.LogInstance](ctx, c, "GET", env(name, "/logs/instances"), query().str("component", component).Values, nil)
}

func (c *Client) RunJob(ctx context.Context, _ core.Identity, name string, req core.RunJobRequest) (core.JobRun, error) {
	return call[core.JobRun](ctx, c, "POST", env(name, "/jobs"), nil, req)
}

func (c *Client) JobRun(ctx context.Context, _ core.Identity, name, id string) (core.JobRun, error) {
	return call[core.JobRun](ctx, c, "GET", env(name, "/jobs/"+url.PathEscape(id)), nil, nil)
}

func (c *Client) JobRuns(ctx context.Context, _ core.Identity, name string) ([]core.JobRun, error) {
	return call[[]core.JobRun](ctx, c, "GET", env(name, "/jobs"), nil, nil)
}

func (c *Client) JobReport(ctx context.Context, _ core.Identity, name, id string) (string, []byte, error) {
	return c.download(ctx, env(name, "/jobs/"+url.PathEscape(id)+"/report"), nil)
}

func (c *Client) JobTests(ctx context.Context, _ core.Identity, name, id string) (core.JobTests, error) {
	return call[core.JobTests](ctx, c, "GET", env(name, "/jobs/"+url.PathEscape(id)+"/tests"), nil, nil)
}

func (c *Client) ReportFile(ctx context.Context, _ core.Identity, name, id, file string) ([]byte, error) {
	_, content, err := c.download(ctx, env(name, "/jobs/"+url.PathEscape(id)+"/report/file"), url.Values{"name": {file}})
	return content, err
}

func (c *Client) download(ctx context.Context, path string, query url.Values) (name string, content []byte, err error) {
	res, err := c.send(ctx, "GET", path, query, nil)
	if err != nil {
		return "", nil, err
	}
	defer res.Body.Close()
	content, err = io.ReadAll(io.LimitReader(res.Body, maxAnswer))
	if err != nil {
		return "", nil, core.Wrap(core.ReasonInternal, err, "the job report cannot be read")
	}
	_, p, _ := mime.ParseMediaType(res.Header.Get("Content-Disposition"))
	return p["filename"], content, nil
}

func (c *Client) Retest(ctx context.Context, _ core.Identity, name string) (core.Verdict, error) {
	return call[core.Verdict](ctx, c, "POST", env(name, "/test"), nil, nil)
}

func (c *Client) Redeploy(ctx context.Context, _ core.Identity, name string, req core.RedeployRequest) (core.ChangeResult, error) {
	return c.change(ctx, name, "redeploy", req)
}

func (c *Client) Refresh(ctx context.Context, _ core.Identity, name string, dryRun bool) (core.ChangeResult, error) {
	return c.change(ctx, name, "refresh", object{"dry_run": dryRun})
}

func (c *Client) Rollback(ctx context.Context, _ core.Identity, name string, revision int, req core.ConfirmRequest) (core.ChangeResult, error) {
	return c.change(ctx, name, "rollback", object{"revision": revision, "confirm": req.Confirm, "dry_run": req.DryRun})
}

func (c *Client) Stop(ctx context.Context, _ core.Identity, name string, dryRun bool) (core.ChangeResult, error) {
	return c.change(ctx, name, "stop", object{"dry_run": dryRun})
}

func (c *Client) Start(ctx context.Context, _ core.Identity, name string, dryRun bool) (core.ChangeResult, error) {
	return c.change(ctx, name, "start", object{"dry_run": dryRun})
}

func (c *Client) ResetData(ctx context.Context, _ core.Identity, name string, req core.ResetRequest) (core.ChangeResult, error) {
	return c.change(ctx, name, "reset-data", req)
}

func (c *Client) SaveData(ctx context.Context, _ core.Identity, name string, req core.SaveDataRequest) (core.ChangeResult, error) {
	return c.change(ctx, name, "save-data", req)
}

func (c *Client) Move(ctx context.Context, _ core.Identity, name string, req core.MoveRequest) (core.ChangeResult, error) {
	return c.change(ctx, name, "move", req)
}

func (c *Client) SavedData(ctx context.Context, _ core.Identity) ([]core.SavedDataView, error) {
	return call[[]core.SavedDataView](ctx, c, "GET", "/saved-data", nil, nil)
}

func (c *Client) DeleteSavedData(ctx context.Context, _ core.Identity, name string) error {
	return do(ctx, c, "DELETE", "/saved-data/"+url.PathEscape(name), nil)
}

func (c *Client) Extend(ctx context.Context, _ core.Identity, name string, by core.Duration, dryRun bool) (core.ChangeResult, error) {
	return c.change(ctx, name, "extend", object{"by": by, "dry_run": dryRun})
}

func (c *Client) Destroy(ctx context.Context, _ core.Identity, name string, req core.ConfirmRequest) (core.ChangeResult, error) {
	q := url.Values{"confirm": {strconv.FormatBool(req.Confirm)}, "dry_run": {strconv.FormatBool(req.DryRun)}}
	return call[core.ChangeResult](ctx, c, "DELETE", env(name, ""), q, nil)
}

func (c *Client) CommentOnPreview(ctx context.Context, _ core.Identity, name string, comment core.PreviewComment) (core.PreviewCommentResult, error) {
	return call[core.PreviewCommentResult](ctx, c, "POST", env(name, "/comments"), nil, comment)
}

func (c *Client) JoinPullRequest(ctx context.Context, _ core.Identity, name string, key core.PRKey, dryRun bool) (core.ChangeResult, error) {
	return c.change(ctx, name, "join", object{"repo": key.Repo, "number": key.Number, "dry_run": dryRun})
}

func (c *Client) LeavePullRequest(ctx context.Context, _ core.Identity, name string, key core.PRKey, dryRun bool) (core.ChangeResult, error) {
	return c.change(ctx, name, "leave", object{"repo": key.Repo, "number": key.Number, "dry_run": dryRun})
}

func (c *Client) PullRequests(ctx context.Context, _ core.Identity) (core.PullRequestsView, error) {
	return call[core.PullRequestsView](ctx, c, "GET", "/pull-requests", nil, nil)
}

func (c *Client) Catalog(ctx context.Context, _ core.Identity) (core.CatalogView, error) {
	return call[core.CatalogView](ctx, c, "GET", "/catalog", nil, nil)
}

func (c *Client) Capacity(ctx context.Context, _ core.Identity) (core.CapacityView, error) {
	return call[core.CapacityView](ctx, c, "GET", "/capacity", nil, nil)
}

func (c *Client) DrainHost(ctx context.Context, _ core.Identity, host core.HostID, drain bool) error {
	return do(ctx, c, "POST", "/hosts/"+url.PathEscape(string(host))+"/drain", object{"drain": drain})
}

func (c *Client) RemoveHost(ctx context.Context, _ core.Identity, host core.HostID) error {
	return do(ctx, c, "DELETE", "/hosts/"+url.PathEscape(string(host)), nil)
}

func (c *Client) SetSecret(ctx context.Context, _ core.Identity, name string, req core.SecretRequest) error {
	return do(ctx, c, "PUT", "/secrets/"+url.PathEscape(name), req)
}

func (c *Client) Secrets(ctx context.Context, _ core.Identity) ([]core.SecretInfo, error) {
	return call[[]core.SecretInfo](ctx, c, "GET", "/secrets", nil, nil)
}

func (c *Client) DeleteSecret(ctx context.Context, _ core.Identity, name string) error {
	return do(ctx, c, "DELETE", "/secrets/"+url.PathEscape(name), nil)
}

func (c *Client) Tokens(ctx context.Context, _ core.Identity) ([]core.Token, error) {
	return call[[]core.Token](ctx, c, "GET", "/tokens", nil, nil)
}

func (c *Client) CreateToken(ctx context.Context, _ core.Identity, req core.TokenRequest) (core.TokenResponse, error) {
	return call[core.TokenResponse](ctx, c, "POST", "/tokens", nil, req)
}

func (c *Client) DeleteToken(ctx context.Context, _ core.Identity, id string) error {
	return do(ctx, c, "DELETE", "/tokens/"+url.PathEscape(id), nil)
}

func (c *Client) AllowEgress(ctx context.Context, _ core.Identity, req core.EgressRequest) error {
	return do(ctx, c, "POST", "/egress", req)
}

func (c *Client) RefusedEgress(ctx context.Context, _ core.Identity) ([]core.RefusedCall, error) {
	return call[[]core.RefusedCall](ctx, c, "GET", "/egress", nil, nil)
}

func (c *Client) ConfirmSweep(ctx context.Context, _ core.Identity) (core.SweepReport, error) {
	return call[core.SweepReport](ctx, c, "POST", "/sweep/confirm", nil, nil)
}

func (c *Client) VerifyBaseline(ctx context.Context, _ core.Identity) error {
	return do(ctx, c, "POST", "/baseline/verify", nil)
}

func (c *Client) System(ctx context.Context, _ core.Identity) (core.SystemView, error) {
	return call[core.SystemView](ctx, c, "GET", "/system", nil, nil)
}

func (c *Client) UpdateHost(ctx context.Context, _ core.Identity, host core.HostID) error {
	return do(ctx, c, "POST", "/hosts/"+url.PathEscape(string(host))+"/update", nil)
}

func (c *Client) Snapshot(ctx context.Context, _ core.Identity) error {
	return do(ctx, c, "POST", "/snapshot", nil)
}

func user(id, rest string) string { return "/users/" + url.PathEscape(id) + rest }

func (c *Client) Users(ctx context.Context, _ core.Identity) (core.UsersView, error) {
	return call[core.UsersView](ctx, c, "GET", "/users", nil, nil)
}

func (c *Client) InviteUser(ctx context.Context, _ core.Identity, req core.InviteRequest) (core.Invitation, error) {
	return call[core.Invitation](ctx, c, "POST", "/users", nil, req)
}

func (c *Client) UserLink(ctx context.Context, _ core.Identity, id string) (core.Invitation, error) {
	return call[core.Invitation](ctx, c, "POST", user(id, "/link"), nil, nil)
}

func (c *Client) ChangeUser(ctx context.Context, _ core.Identity, id string, patch core.UserPatch) (core.UserInfo, error) {
	return call[core.UserInfo](ctx, c, "PATCH", user(id, ""), nil, patch)
}

func (c *Client) RemoveUser(ctx context.Context, _ core.Identity, id string) error {
	return do(ctx, c, "DELETE", user(id, ""), nil)
}

func (c *Client) SignOutUser(ctx context.Context, _ core.Identity, id string) error {
	return do(ctx, c, "POST", user(id, "/sign-out"), nil)
}

func (c *Client) SetAccess(ctx context.Context, _ core.Identity, req core.AccessRequest) error {
	return do(ctx, c, "PUT", "/access", req)
}

const (
	firstRetry = time.Second
	lastRetry  = 30 * time.Second
	// The server sends something every 15 seconds; silence means a dead connection.
	streamSilence = time.Minute
)

// Events reconnects by itself and continues after the last event it delivered.
// The channel closes when ctx ends or when the server refuses the caller.
func (c *Client) Events(ctx context.Context, _ core.Identity, name string, after int64) (<-chan core.Event, error) {
	path := "/events"
	if name != "" {
		path = env(name, "/events")
	}
	open := func(ctx context.Context) (io.ReadCloser, error) {
		res, err := c.send(ctx, "GET", path, url.Values{"after": {strconv.FormatInt(after, 10)}}, nil)
		if err != nil {
			return nil, err
		}
		return res.Body, nil
	}
	streamCtx, cancel := context.WithCancel(ctx)
	stream, err := open(streamCtx)
	if err != nil {
		cancel()
		return nil, err
	}
	out := make(chan core.Event)
	go func() {
		defer close(out)
		defer func() { cancel() }()
		retry := firstRetry
		for {
			if stream != nil && read(ctx, cancel, stream, out, &after) {
				retry = firstRetry
			}
			cancel()
			select {
			case <-ctx.Done():
				return
			case <-time.After(retry):
			}
			retry = min(retry*2, lastRetry)
			streamCtx, cancel = context.WithCancel(ctx)
			if stream, err = open(streamCtx); err != nil {
				if s := core.ReasonOf(err).Info().HTTP; s >= 400 && s < 500 {
					return
				}
			}
		}
	}()
	return out, nil
}

// read delivers events until the stream ends and reports whether there were any.
func read(ctx context.Context, cancel context.CancelFunc, stream io.ReadCloser, out chan<- core.Event, after *int64) (any bool) {
	defer stream.Close()
	silence := time.AfterFunc(streamSilence, cancel)
	defer silence.Stop()
	lines := bufio.NewReader(stream)
	for {
		line, err := lines.ReadString('\n')
		if err != nil {
			return any
		}
		silence.Reset(streamSilence)
		data, ok := strings.CutPrefix(line, "data: ") // the server writes one data line per event
		if !ok {
			continue
		}
		var ev core.Event
		if err := json.Unmarshal([]byte(data), &ev); err != nil || ev.Seq <= *after {
			continue
		}
		silence.Stop() // the reader of the channel may take its time
		select {
		case out <- ev:
			*after, any = ev.Seq, true
		case <-ctx.Done():
			return any
		}
		silence.Reset(streamSilence)
	}
}
