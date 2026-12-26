// Command e2e plays one customer through the gateway and checks that the order
// reached every store. It writes a JUnit report, with the answer that a failed
// check got beside it, and ends with code 1 when a check failed.
package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"shop.example/kit"
)

//go:embed VERSION
var version string

// reportDir is where Bento collects what a job leaves.
const reportDir = "/bento/report"

func main() {
	kit.Main("e2e", version, run)
}

func run(ctx context.Context) error {
	t := &tester{app: strings.TrimSuffix(kit.Env("APP_URL"), "/"), auth: strings.TrimSuffix(kit.Env("AUTH_URL"), "/")}
	t.http = &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	suite := t.run(ctx)
	if err := writeReport(suite); err != nil {
		return fmt.Errorf("write the report: %w", err)
	}
	if suite.Failures > 0 {
		return fmt.Errorf("%d of %d checks failed", suite.Failures, suite.Tests)
	}
	slog.Info("all checks passed", "checks", suite.Tests)
	return nil
}

type tester struct {
	app, auth string
	http      *http.Client
	token     string
	answer    []byte // the last one of the check that runs now

	order   map[string]any // the order as the API returned it
	options []struct {
		Field string `json:"field"`
		Label string `json:"label"`
		Cents int    `json:"cents"`
	}
}

type check struct {
	name       string
	fn         func(ctx context.Context) error
	afterOrder bool
}

func (t *tester) run(ctx context.Context) testSuite {
	suite := testSuite{Name: "shop"}
	start := time.Now()
	for _, c := range []check{
		{"a page without a session leads to the sign-in", t.pageNeedsSignIn, false},
		{"the API refuses a call without a session", t.apiNeedsSignIn, false},
		{"the sign-in does not return to a foreign site", t.noOpenRedirect, false},
		{"the test identity gets a token", t.signIn, false},
		{"the page loads and names the API", t.pageLoads, false},
		{"PostgreSQL: an order with every option is stored", t.placeOrder, false},
		{"RabbitMQ: the worker reports the order as processed", t.processed, true},
		{"MongoDB: the receipt has the right total", t.receipt, true},
		{"ClickHouse: the order has one event", t.event, true},
	} {
		began := time.Now()
		t.answer = nil
		var err error
		if c.afterOrder && t.order == nil {
			err = errors.New("there is no order to check")
		} else {
			err = c.fn(ctx)
		}
		result := testCase{Name: c.name, Class: "shop", Seconds: time.Since(began).Seconds()}
		if err != nil {
			result.Failure = &failure{Message: err.Error()}
			result.Output = t.keepAnswer(suite.Tests + 1)
			suite.Failures++
			slog.Error("failed", "check", c.name, "error", err)
		} else {
			slog.Info("passed", "check", c.name)
		}
		suite.Cases = append(suite.Cases, result)
		suite.Tests++
	}
	suite.Seconds = time.Since(start).Seconds()
	return suite
}

// keepAnswer writes the answer beside the report and returns the mark that tells
// Bento, and other readers of JUnit files, which test it belongs to. A suite with a
// browser does the same with a screenshot.
func (t *tester) keepAnswer(check int) string {
	if len(t.answer) == 0 {
		return ""
	}
	name := fmt.Sprintf("check-%d-answer.txt", check)
	if err := os.WriteFile(filepath.Join(reportDir, name), t.answer, 0o644); err != nil {
		slog.Error("keep the answer", "error", err)
		return ""
	}
	return "[[ATTACHMENT|" + name + "]]"
}

// do sends a request, with the token once there is one, and decodes a JSON answer into out.
func (t *tester) do(ctx context.Context, method, address string, body, out any) (*http.Response, error) {
	var content io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		content = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, address, content)
	if err != nil {
		return nil, err
	}
	if t.token != "" {
		req.Header.Set("Authorization", "Bearer "+t.token)
	}
	res, err := t.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	t.answer = raw
	if s, ok := out.(*string); ok {
		*s = string(raw)
	} else if out != nil {
		if res.StatusCode >= 300 {
			return res, fmt.Errorf("%s %s answered %d: %s", method, address, res.StatusCode, bytes.TrimSpace(raw))
		}
		return res, json.Unmarshal(raw, out)
	}
	return res, nil
}

func (t *tester) pageNeedsSignIn(ctx context.Context) error {
	res, err := t.do(ctx, "GET", t.app+"/", nil, nil)
	if err != nil {
		return err
	}
	to, err := url.Parse(res.Header.Get("Location"))
	if err != nil || res.StatusCode != http.StatusFound || to.Path != "/sign-in" || to.Query().Get("return_to") == "" {
		return fmt.Errorf("want a redirect to the sign-in, got %d to %q", res.StatusCode, res.Header.Get("Location"))
	}
	return nil
}

func (t *tester) apiNeedsSignIn(ctx context.Context) error {
	return t.wantStatus(ctx, t.app+"/api/orders", http.StatusUnauthorized)
}

func (t *tester) noOpenRedirect(ctx context.Context) error {
	return t.wantStatus(ctx, t.auth+"/sign-in?return_to="+url.QueryEscape("https://attacker.example/"), http.StatusBadRequest)
}

func (t *tester) wantStatus(ctx context.Context, address string, want int) error {
	res, err := t.do(ctx, "GET", address, nil, nil)
	if err == nil && res.StatusCode != want {
		err = fmt.Errorf("want status %d, got %d", want, res.StatusCode)
	}
	return err
}

func (t *tester) signIn(ctx context.Context) error {
	var answer struct {
		Token string `json:"token"`
	}
	if _, err := t.do(ctx, "GET", t.auth+"/test-token", nil, &answer); err != nil {
		return err
	}
	if answer.Token == "" {
		return errors.New("the answer holds no token")
	}
	t.token = answer.Token
	return nil
}

func (t *tester) pageLoads(ctx context.Context) error {
	var page string
	res, err := t.do(ctx, "GET", t.app+"/", nil, &page)
	if err != nil {
		return err
	}
	if res.StatusCode != http.StatusOK || !strings.Contains(page, "<title>Example shop") {
		return fmt.Errorf("want the shop's page, got status %d", res.StatusCode)
	}
	var api struct {
		Version string `json:"version"`
	}
	_, err = t.do(ctx, "GET", t.app+"/api/version", nil, &api)
	slog.Info("versions", "api", api.Version)
	return err
}

func (t *tester) placeOrder(ctx context.Context) error {
	if _, err := t.do(ctx, "GET", t.app+"/api/options", nil, &t.options); err != nil {
		return err
	}
	body := map[string]any{"product": "teapot", "quantity": 2, "cents": -1} // the price is not the customer's to set
	want := 2 * 2400
	for _, o := range t.options {
		body[o.Field] = true
		want += o.Cents
	}
	var order map[string]any
	if _, err := t.do(ctx, "POST", t.app+"/api/orders", body, &order); err != nil {
		return err
	}
	var stored map[string]any
	if _, err := t.do(ctx, "GET", fmt.Sprintf("%s/api/orders/%v", t.app, order["id"]), nil, &stored); err != nil {
		return err
	}
	for _, o := range t.options {
		if stored[o.Field] != true {
			return fmt.Errorf("the option %q is not stored", o.Label)
		}
	}
	if stored["cents"] != float64(want) {
		return fmt.Errorf("the order costs %v, want %d", stored["cents"], want)
	}
	t.order = stored
	return nil
}

func (t *tester) address(suffix string) string {
	return fmt.Sprintf("%s/api/orders/%v%s", t.app, t.order["id"], suffix)
}

func (t *tester) processed(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		var now map[string]any
		if _, err := t.do(ctx, "GET", t.address(""), nil, &now); err != nil {
			return err
		}
		if now["status"] == "processed" {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the order is still %v after 30 seconds", now["status"])
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (t *tester) receipt(ctx context.Context) error {
	var r struct {
		Cents float64 `json:"cents"`
		Lines []any   `json:"lines"`
	}
	if _, err := t.do(ctx, "GET", t.address("/receipt"), nil, &r); err != nil {
		return err
	}
	if r.Cents != t.order["cents"] || len(r.Lines) != 1+len(t.options) {
		return fmt.Errorf("the receipt has %d lines and %v cents, the order costs %v", len(r.Lines), r.Cents, t.order["cents"])
	}
	return nil
}

func (t *tester) event(ctx context.Context) error {
	var events []map[string]any
	if _, err := t.do(ctx, "GET", t.address("/events"), nil, &events); err != nil {
		return err
	}
	if len(events) != 1 || events[0]["event"] != "processed" || events[0]["cents"] != t.order["cents"] {
		return fmt.Errorf("want one event for the order, got %v", events)
	}
	return nil
}

type testSuite struct {
	XMLName  xml.Name   `xml:"testsuite"`
	Name     string     `xml:"name,attr"`
	Tests    int        `xml:"tests,attr"`
	Failures int        `xml:"failures,attr"`
	Seconds  float64    `xml:"time,attr"`
	Cases    []testCase `xml:"testcase"`
}

type testCase struct {
	Name    string   `xml:"name,attr"`
	Class   string   `xml:"classname,attr"`
	Seconds float64  `xml:"time,attr"`
	Failure *failure `xml:"failure"`
	Output  string   `xml:"system-out,omitempty"`
}

type failure struct {
	Message string `xml:"message,attr"`
}

func writeReport(s testSuite) error {
	raw, err := xml.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(reportDir, "junit.xml"), append([]byte(xml.Header), raw...), 0o644)
}
