package api_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"bento/internal/api"
	"bento/internal/api/apitest"
	"bento/internal/api/wire"
	"bento/internal/config"
	"bento/internal/core"
)

var users = map[string]core.Identity{
	"admin":    {Kind: core.IdentityUser, ID: "boss@example.test", Admin: true},
	"user":     {Kind: core.IdentityUser, ID: "anna@example.test"},
	"agent":    {Kind: core.IdentityAgent, ID: "bot", Admin: true}, // even a wrongly flagged agent is no admin
	"pipeline": {Kind: core.IdentityPipeline, ID: "api"},
	"runner":   {Kind: core.IdentityRunner, ID: "host-1"},
}

type fixture struct {
	t     *testing.T
	ops   *apitest.Ops
	auth  *apitest.Auth
	hints []api.ImageHint
	pokes int
	h     http.Handler
}

func setup(t *testing.T, change ...func(*api.Deps)) *fixture {
	f := &fixture{t: t, ops: apitest.New(), auth: &apitest.Auth{Users: users}}
	named := func(name string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(name)) })
	}
	d := api.Deps{
		Ops: f.ops, Auth: f.auth, Secure: true,
		Quota: func(core.IdentityKind) config.Quota {
			return config.Quota{Lifetime: core.Duration(time.Hour)}
		},
		Webhook:   func(*http.Request) error { f.pokes++; return nil },
		ImageHint: func(_ context.Context, h api.ImageHint) error { f.hints = append(f.hints, h); return nil },
		Static:    named("dashboard"), MCP: named("mcp"), Runner: named("runner"), Health: named("health"), Ready: named("ready"), Metrics: named("metrics"),
	}
	for _, c := range change {
		c(&d)
	}
	f.h = api.New(d)
	return f
}

func (f *fixture) do(token, method, path, body string, headers ...string) *httptest.ResponseRecorder {
	f.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	return rec
}

func reason(rec *httptest.ResponseRecorder) string {
	var b struct {
		Error struct {
			Reason string `json:"reason"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &b)
	return b.Error.Reason
}

func TestWhoMayCallWhat(t *testing.T) {
	f := setup(t)
	const everyone, people, admins, pipelines = "admin user agent", "admin user", "admin", "pipeline"
	for _, c := range []struct{ method, path, body, allowed string }{
		{"GET", "/me", "", everyone},
		{"GET", "/environments", "", everyone},
		{"POST", "/environments", `{"overrides":{}}`, everyone},
		{"PATCH", "/environments/a", `{}`, everyone},
		{"DELETE", "/environments/a?confirm=true", "", everyone},
		{"POST", "/environments/a/reset-data", `{"confirm":true}`, everyone},
		{"POST", "/environments/a/stop", "", everyone},
		{"POST", "/environments/a/start", "{}", everyone},
		{"POST", "/environments/a/wait", "{}", everyone},
		{"POST", "/environments/a/test", "", everyone},
		{"GET", "/environments/a/logs?component=api", "", everyone},
		{"GET", "/audit", "", everyone},
		{"GET", "/catalog", "", everyone},
		{"GET", "/schema", "", everyone},
		{"GET", "/egress", "", everyone},
		{"GET", "/tokens", "", people},
		{"POST", "/tokens", `{"kind":"agent","id":"x"}`, people},
		{"DELETE", "/tokens/x", "", people},
		{"POST", "/tokens", `{"kind":"runner","id":"x"}`, admins},
		{"POST", "/tokens", `{"kind":"pipeline","id":"x"}`, admins},
		{"POST", "/hosts/h/drain", `{"drain":true}`, admins},
		{"POST", "/hosts/h/update", "", admins},
		{"DELETE", "/hosts/h", "", admins},
		{"GET", "/secrets", "", admins},
		{"PUT", "/secrets/s", `{"value":"v","grants":[]}`, admins},
		{"DELETE", "/secrets/s", "", admins},
		{"POST", "/egress", `{"component":"*","host":"h"}`, admins},
		{"POST", "/sweep/confirm", "", admins},
		{"POST", "/baseline/verify", "{}", admins},
		{"POST", "/images", `{"repository":"api","commit":"` + strings.Repeat("a", 40) + `","succeeded":true}`, pipelines},
	} {
		for token := range users {
			before := len(f.ops.Calls("")) + len(f.hints)
			rec := f.do(token, c.method, api.Base+c.path, c.body)
			allowed := strings.Contains(" "+c.allowed+" ", " "+token+" ")
			if allowed && rec.Code >= 300 || !allowed && rec.Code != http.StatusForbidden {
				t.Errorf("%s %s as %s: status %d %s", c.method, c.path, token, rec.Code, rec.Body)
			}
			if !allowed && len(f.ops.Calls(""))+len(f.hints) != before {
				t.Errorf("%s %s as %s reached the operation", c.method, c.path, token)
			}
		}
		if rec := f.do("", c.method, api.Base+c.path, c.body); rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") == "" {
			t.Errorf("%s %s without a token: status %d", c.method, c.path, rec.Code)
		}
	}
}

func TestCookieRequestsNeedTheCSRFHeader(t *testing.T) {
	f := setup(t)
	for _, c := range []struct {
		method  string
		headers []string
		want    int
	}{
		{"POST", nil, 403},
		{"POST", []string{"X-Bento-CSRF", "0"}, 403},
		{"POST", []string{"Authorization", "Basic dXNlcjo="}, 403}, // browsers send Basic by themselves
		{"POST", []string{"X-Bento-CSRF", "1"}, 200},
		{"GET", nil, 200},
	} {
		req := httptest.NewRequest(c.method, api.Base+"/environments", nil)
		if c.method == "POST" {
			req = httptest.NewRequest(c.method, api.Base+"/environments/a/stop", nil)
		}
		req.AddCookie(&http.Cookie{Name: "session", Value: "user"})
		for i := 0; i < len(c.headers); i += 2 {
			req.Header.Set(c.headers[i], c.headers[i+1])
		}
		if strings.HasPrefix(req.Header.Get("Authorization"), "Basic") {
			f.auth.Users[req.Header.Get("Authorization")] = users["user"]
			defer delete(f.auth.Users, req.Header.Get("Authorization"))
		}
		rec := httptest.NewRecorder()
		f.h.ServeHTTP(rec, req)
		if rec.Code != c.want {
			t.Errorf("%s with %v: %d, want %d", c.method, c.headers, rec.Code, c.want)
		}
	}
	if n := len(f.ops.Calls("Stop")); n != 1 {
		t.Errorf("Stop ran %d times", n)
	}
}

func TestMalformedRequestsAreRefused(t *testing.T) {
	f := setup(t)
	big := `{"name":"` + strings.Repeat("x", 2<<20) + `"}`
	for _, c := range []struct{ name, method, path, body string }{
		{"unknown field", "POST", "/environments", `{"overrides":{},"dryrun":true}`},
		{"two values", "POST", "/environments", `{"overrides":{}}{}`},
		{"no json", "POST", "/environments", `overrides`},
		{"wrong type", "POST", "/environments", `{"lifetime":5}`},
		{"too large", "POST", "/environments", big},
		{"field on stop", "POST", "/environments/a/stop", `{"dryrun":true}`},
		{"unknown parameter", "DELETE", "/environments/a?dryrun=true&confirm=true", ""},
		{"bad flag", "DELETE", "/environments/a?confirm=yes!", ""},
		{"bad time", "GET", "/environments/a/logs?component=api&since=yesterday", ""},
		{"bad number", "GET", "/audit?limit=-1", ""},
		{"no revision", "POST", "/environments/a/rollback", `{}`},
		{"no pull request", "POST", "/environments/a/join", `{"repo":"api"}`},
		{"no number to leave", "POST", "/environments/a/leave", `{"repo":"api"}`},
		{"no name for the data", "POST", "/environments/a/save-data", `{}`},
		{"bad resume", "GET", "/events?after=x", ""},
	} {
		rec := f.do("admin", c.method, api.Base+c.path, c.body)
		if rec.Code != http.StatusUnprocessableEntity || reason(rec) != "invalid_request" {
			t.Errorf("%s: %d %.200s", c.name, rec.Code, rec.Body)
		}
	}
	req := httptest.NewRequest("POST", api.Base+"/environments", strings.NewReader(`{"overrides":{}}`))
	req.Header.Set("Authorization", "Bearer user")
	req.Header.Set("Content-Type", "text/plain")
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	if reason(rec) != "invalid_request" {
		t.Errorf("text/plain: %d", rec.Code)
	}
	if calls := f.ops.Calls(""); len(calls) != 0 {
		t.Errorf("operations ran: %v", calls)
	}
}

func TestErrorsCarryAHintAndHideCauses(t *testing.T) {
	f := setup(t)
	f.ops.Set("Describe", core.Wrap(core.ReasonDataResetRequired, errors.New("dial 10.0.0.7: secret"), "the databases are newer"))
	rec := f.do("user", "GET", api.Base+"/environments/a", "")
	var body struct {
		Error map[string]any `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if rec.Code != 409 || body.Error["message"] != "the databases are newer" || body.Error["hint"] == "" || len(body.Error["next_actions"].([]any)) != 2 {
		t.Errorf("%d %v", rec.Code, body)
	}
	if strings.Contains(rec.Body.String(), "10.0.0.7") {
		t.Error("the cause reached the caller")
	}
	f.ops.Set("Describe", errors.New("sql: secret table"))
	if rec := f.do("user", "GET", api.Base+"/environments/a", ""); rec.Code != 500 || strings.Contains(rec.Body.String(), "sql") {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	if rec := f.do("user", "GET", api.Base+"/nothing", ""); rec.Code != 404 || reason(rec) != "not_found" {
		t.Errorf("unknown path: %d %s", rec.Code, rec.Body)
	}
}

// A stopping server cancels its requests and still answers them.
func TestAnInterruptedRequestIsNoSuccess(t *testing.T) {
	f := setup(t)
	requests, end := context.WithCancel(t.Context())
	f.ops.Set("Create", func(apitest.Call) (core.ChangeResult, error) {
		end()
		return core.ChangeResult{}, context.Canceled
	})
	srv := httptest.NewUnstartedServer(f.h)
	srv.Config.BaseContext = func(net.Listener) context.Context { return requests }
	srv.Start()
	defer srv.Close()
	req, _ := http.NewRequest("POST", srv.URL+api.Base+"/environments", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer user")
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var body wire.ErrorBody
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil || res.StatusCode != 500 || !strings.Contains(body.Error.Message, "stopped") {
		t.Errorf("%d %+v, %v", res.StatusCode, body, err)
	}
}

func TestAnswersAreBounded(t *testing.T) {
	f := setup(t)
	f.do("user", "GET", api.Base+"/environments/a/logs?component=api", "")
	f.do("user", "GET", api.Base+"/environments/a/logs?component=api&tail=999999", "")
	calls := f.ops.Calls("Logs")
	if a, b := calls[0].Args[1].(core.LogsRequest).Tail, calls[1].Args[1].(core.LogsRequest).Tail; a != 200 || b != 5000 {
		t.Errorf("tail %d and %d", a, b)
	}
	f.do("user", "GET", api.Base+"/audit?limit=100000", "")
	if l := f.ops.Calls("Timeline")[0].Args[0].(core.AuditFilter).Limit; l != 500 {
		t.Errorf("limit %d", l)
	}
	f.do("user", "POST", api.Base+"/environments/a/wait", `{"timeout":"24h"}`)
	if d := f.ops.Calls("Wait")[0].Args[1].(core.WaitRequest).Timeout.D(); d != 5*time.Minute {
		t.Errorf("timeout %s", d)
	}

	var lines []core.LogLine
	for range 200 {
		lines = append(lines, core.LogLine{Text: strings.Repeat("x", 100<<10)})
	}
	lines = append(lines, core.LogLine{Text: "newest"})
	f.ops.Set("Logs", core.LogPage{Lines: lines})
	rec := f.do("user", "GET", api.Base+"/environments/a/logs?component=api", "")
	var page core.LogPage
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if rec.Body.Len() > 5<<20 || !page.Truncated || page.Lines[len(page.Lines)-1].Text != "newest" {
		t.Errorf("%d bytes, truncated %v", rec.Body.Len(), page.Truncated)
	}
	f.ops.Set("Logs", core.LogPage{Lines: []core.LogLine{{Text: "x" + strings.Repeat("ü", 40<<10)}}})
	if body := f.do("user", "GET", api.Base+"/environments/a/logs?component=api", "").Body.String(); !strings.Contains(body, "ü... (cut)") {
		t.Errorf("the line is cut to …%s", body[len(body)-80:])
	}
}

func TestEventStream(t *testing.T) {
	f := setup(t)
	f.ops.Set("Events", []core.Event{{Seq: 3, Message: "three"}, {Seq: 4, Message: "four\nlines"}, {Seq: 5}})
	f.ops.Set("Timeline", []core.Event{{Seq: 4}})
	srv := httptest.NewServer(f.h)
	defer srv.Close()

	first := func(path, lastID string) string {
		t.Helper()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+api.Base+path, nil)
		req.Header.Set("Authorization", "Bearer user")
		if lastID != "" {
			req.Header.Set("Last-Event-ID", lastID)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if ct := res.Header.Get("Content-Type"); ct != "text/event-stream" {
			t.Fatalf("content type %q", ct)
		}
		in := bufio.NewScanner(res.Body)
		for in.Scan() {
			if id, ok := strings.CutPrefix(in.Text(), "id: "); ok {
				in.Scan()
				return id + " " + in.Text()
			}
		}
		t.Fatal("the stream ended")
		return ""
	}
	for _, c := range []struct{ path, lastID, want string }{
		{"/environments/a/events?after=0", "", "3 "},
		{"/events?after=3", "", "4 "},
		{"/events?after=0", "4", "5 "}, // a reconnecting EventSource repeats the old address
		{"/events", "", "5 "},          // only what happens from now on
	} {
		if got := first(c.path, c.lastID); !strings.HasPrefix(got, c.want) || !strings.Contains(got, "data: {") {
			t.Errorf("%s with %q starts with %q", c.path, c.lastID, got)
		}
	}
	if env := f.ops.Calls("Events")[0].Args[0]; env != "a" {
		t.Errorf("environment %v", env)
	}
}

func TestJobReportIsADownload(t *testing.T) {
	f := setup(t)
	f.ops.Set("JobReport", apitest.Report{Name: "report.html", Content: []byte("<script>")})
	rec := f.do("user", "GET", api.Base+"/environments/a/jobs/1/report", "")
	h := rec.Header()
	if h.Get("Content-Type") != "application/octet-stream" || !strings.HasPrefix(h.Get("Content-Disposition"), "attachment") || h.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("headers %v", h)
	}
}

// A branch controls the files of a report, and they come from the hostname of the
// dashboard with its session.
func TestFilesOfAReport(t *testing.T) {
	f := setup(t)
	const png = "\x89PNG\r\n\x1a\n"
	for _, c := range []struct{ name, content, kind, disposition string }{
		{"shots/login.png", png, "image/png", `inline; filename=login.png`},
		{"a.jpg", "\xff\xd8\xff\xe0", "image/jpeg", `inline; filename=a.jpg`},
		{"a.gif", "GIF89a", "image/gif", `inline; filename=a.gif`},
		{"a.webp", "RIFF\x00\x00\x00\x00WEBPVP8 ", "image/webp", `inline; filename=a.webp`},
		{"a picture.txt", png, "image/png", `inline; filename="a picture.txt"`},
		{"login.png", "<script>alert(1)</script>", "application/octet-stream", `attachment; filename=login.png`},
		{"a.svg", `<svg xmlns="http://www.w3.org/2000/svg"><script/></svg>`, "application/octet-stream", `attachment; filename=a.svg`},
		{"page.html", "<!doctype html>", "application/octet-stream", `attachment; filename=page.html`},
		{"answer.pdf", "%PDF-1.7", "application/octet-stream", `attachment; filename=answer.pdf`},
		{`a"; filename=evil.exe`, "x", "application/octet-stream", `attachment; filename="a\"; filename=evil.exe"`},
		{"prüfung.txt", "x", "application/octet-stream", `attachment; filename*=utf-8''pr%C3%BCfung.txt`},
		{"empty", "", "application/octet-stream", `attachment; filename=empty`},
	} {
		f.ops.Set("ReportFile", []byte(c.content))
		rec := f.do("user", "GET", api.Base+"/environments/a/jobs/1/report/file?name="+url.QueryEscape(c.name), "")
		h := rec.Header()
		if rec.Code != 200 || rec.Body.String() != c.content || h.Get("Content-Type") != c.kind || h.Get("Content-Disposition") != c.disposition {
			t.Errorf("%s: %d %v", c.name, rec.Code, h)
		}
		if csp := h.Get("Content-Security-Policy"); h.Get("X-Content-Type-Options") != "nosniff" || !strings.HasPrefix(csp, "default-src 'none'") || !strings.HasSuffix(csp, "sandbox") {
			t.Errorf("%s: %v", c.name, h)
		}
		calls := f.ops.Calls("ReportFile")
		if got := calls[len(calls)-1].Args; got[2] != c.name {
			t.Errorf("asked for %q", got)
		}
	}
	if rec := f.do("user", "GET", api.Base+"/environments/a/jobs/1/report/file", ""); rec.Code != 422 {
		t.Errorf("without a name: %d", rec.Code)
	}
	if rec := f.do("", "GET", api.Base+"/environments/a/jobs/1/report/file?name=a", ""); rec.Code != 401 {
		t.Errorf("without a caller: %d", rec.Code)
	}
}

func TestPipelineReportsItsOwnRepositoryOnly(t *testing.T) {
	f := setup(t)
	commit := strings.Repeat("ab", 20)
	if rec := f.do("pipeline", "POST", api.Base+"/images", `{"repository":"web","commit":"`+commit+`"}`); rec.Code != 403 {
		t.Errorf("another repository: %d", rec.Code)
	}
	if rec := f.do("pipeline", "POST", api.Base+"/images", `{"repository":"api","commit":"main"}`); rec.Code != 422 {
		t.Errorf("not a commit: %d", rec.Code)
	}
	if rec := f.do("pipeline", "POST", api.Base+"/images", `{"repository":"api","commit":"`+commit+`","branch":"b","succeeded":true}`); rec.Code != 204 {
		t.Errorf("own repository: %d", rec.Code)
	}
	if len(f.hints) != 1 || f.hints[0] != (api.ImageHint{Repository: "api", Commit: core.Commit(commit), Branch: "b", Succeeded: true}) {
		t.Errorf("hints %+v", f.hints)
	}
}

func TestWebhooksAreLimited(t *testing.T) {
	f := setup(t)
	var limited bool
	for range 40 {
		switch rec := f.do("", "POST", api.Base+"/webhooks/git", "{}"); rec.Code {
		case 204:
		case 429:
			limited = true
		default:
			t.Fatalf("status %d", rec.Code)
		}
	}
	if !limited || f.pokes == 0 || f.pokes > 25 {
		t.Errorf("limited %v after %d polls", limited, f.pokes)
	}
}

func TestMe(t *testing.T) {
	f := setup(t)
	var me api.Me
	if err := json.Unmarshal(f.do("user", "GET", api.Base+"/me", "").Body.Bytes(), &me); err != nil {
		t.Fatal(err)
	}
	if me.Quota.Lifetime != core.Duration(time.Hour) || me.Identity.ID != users["user"].ID {
		t.Errorf("%+v", me)
	}
}

func TestSchemaDescribesRequests(t *testing.T) {
	f := setup(t)
	var s struct {
		Defs map[string]struct {
			Properties map[string]struct {
				Type any `json:"type"`
			} `json:"properties"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(f.do("agent", "GET", api.Base+"/schema", "").Body.Bytes(), &s); err != nil {
		t.Fatal(err)
	}
	if s.Defs["CreateRequest"].Properties["lifetime"].Type != "string" || s.Defs["Descriptor"].Properties["component"].Type != "string" || s.Defs["DrainRequest"].Properties["drain"].Type != "boolean" {
		t.Errorf("%+v", s.Defs)
	}
}

// The metrics name environments, repositories and hosts.
func TestMetricsAreForAdmins(t *testing.T) {
	f := setup(t)
	for token, want := range map[string]int{"": 401, "user": 403, "agent": 403, "pipeline": 403, "admin": 200} {
		if rec := f.do(token, "GET", "/metrics", ""); rec.Code != want || strings.Contains(rec.Body.String(), "metrics") != (want == 200) {
			t.Errorf("%q: %d %s", token, rec.Code, rec.Body)
		}
	}
}

func TestEveryAnswerHasSecurityHeaders(t *testing.T) {
	f := setup(t)
	for path, body := range map[string]string{"/": "dashboard", "/environments/a": "dashboard", "/healthz": "health", "/readyz": "ready", "/mcp": "mcp", "/runner/v1/connect": "runner", "/auth/login": "auth /auth/login"} {
		rec := f.do("", "GET", path, "")
		if rec.Body.String() != body {
			t.Errorf("%s is served by %q", path, rec.Body)
		}
		for _, h := range []string{"Content-Security-Policy", "X-Content-Type-Options", "X-Frame-Options", "Referrer-Policy", "Strict-Transport-Security"} {
			if rec.Header().Get(h) == "" {
				t.Errorf("%s has no %s", path, h)
			}
		}
	}
	if cors := f.do("user", "GET", api.Base+"/me", "", "Origin", "https://app-a.envs.example.test").Header().Get("Access-Control-Allow-Origin"); cors != "" {
		t.Errorf("another origin may read the API: %q", cors)
	}
}
