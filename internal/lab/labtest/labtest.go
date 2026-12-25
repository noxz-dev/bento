// Package labtest has what the tests on real Docker share: the bento program they
// build, and a browser in which a person signs in.
package labtest

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"bento/internal/urls"
)

// Build makes the bento program. The version names the gate image, which must not
// be the one of another Bento on this machine.
func Build(ctx context.Context, out, version string, env ...string) error {
	cmd := exec.CommandContext(ctx, "go", "build", "-trimpath", "-ldflags", "-s -w -X bento/internal/cli.Version="+version, "-o", out, "bento/cmd/bento")
	cmd.Env = append(append(cmd.Environ(), "CGO_ENABLED=0"), env...)
	if raw, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("build bento: %w\n%s", err, raw)
	}
	return nil
}

// ConfigDir is where bento keeps the settings of a person with this home directory.
func ConfigDir(home string) string {
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Application Support", "bento")
	}
	return filepath.Join(home, ".config", "bento")
}

// Token is what bento login stored for a person.
func Token(t *testing.T, home, server string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(ConfigDir(home), "credentials.json"))
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		Servers map[string]struct {
			Token string `json:"token"`
		} `json:"servers"`
	}
	if err := json.Unmarshal(raw, &c); err != nil || c.Servers[server].Token == "" {
		t.Fatalf("bento login stored no token (%v)", err)
	}
	return c.Servers[server].Token
}

// Browser keeps cookies and finds names below .localhost, like a real one.
func Browser(jar http.CookieJar) *http.Client {
	return &http.Client{Timeout: 30 * time.Second, Transport: urls.Transport, Jar: jar}
}

var (
	urlRE    = regexp.MustCompile(`http://\S+`)
	actionRE = regexp.MustCompile(`<form[^>]*action="([^"]+)"`)
	inputRE  = regexp.MustCompile(`<input[^>]*>`)
	nameRE   = regexp.MustCompile(`\bname="([^"]*)"`)
	valueRE  = regexp.MustCompile(`\bvalue="([^"]*)"`)
)

// SignIn opens the admin link in a new browser, which it returns, and signs the
// command line in there. link is the output of bento admin-link, and login is
// bento login --no-browser.
func SignIn(t *testing.T, server, link string, login *exec.Cmd) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	web := Browser(jar)
	submit(t, web, server, urlRE.FindString(link))
	stderr, err := login.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := login.Start(); err != nil {
		t.Fatal(err)
	}
	said := ""
	for buf := make([]byte, 4096); urlRE.FindString(said) == "" || !strings.HasSuffix(said, "\n"); {
		n, err := stderr.Read(buf)
		said += string(buf[:n])
		if err != nil {
			t.Fatalf("bento login printed no address: %v\n%s", err, said)
		}
	}
	submit(t, web, server, urlRE.FindString(said))
	if err := login.Wait(); err != nil {
		t.Fatalf("bento login: %v", err)
	}
	return web
}

// Form opens an address and finds the form there: where the page is, what it
// says, and where the form goes.
func Form(t *testing.T, web *http.Client, address string) (at *url.URL, page []byte, target string) {
	t.Helper()
	res, err := web.Get(address)
	if err != nil {
		t.Fatal(err)
	}
	page, err = io.ReadAll(res.Body)
	res.Body.Close()
	at = res.Request.URL
	action := actionRE.FindSubmatch(page)
	if err != nil || action == nil {
		t.Fatalf("no form at %s (status %d, %v):\n%s", at.Redacted(), res.StatusCode, err, page)
	}
	to, err := at.Parse(html.UnescapeString(string(action[1])))
	if err != nil {
		t.Fatal(err)
	}
	return at, page, to.String()
}

// submit opens a page and sends its form, as a person who presses the button.
func submit(t *testing.T, web *http.Client, server, address string) {
	t.Helper()
	_, page, target := Form(t, web, address)
	form := url.Values{}
	for _, tag := range inputRE.FindAll(page, -1) {
		if name := nameRE.FindSubmatch(tag); name != nil {
			value := ""
			if v := valueRE.FindSubmatch(tag); v != nil {
				value = html.UnescapeString(string(v[1]))
			}
			form.Set(string(name[1]), value)
		}
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, target, strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", server)
	res, err := web.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("the sign-in form was answered with status %d", res.StatusCode)
	}
}
