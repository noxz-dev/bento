package gate

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// world is a gate whose ports are ephemeral, whose DNS is a table and whose
// dialer sends every address to one local server and records what was asked.
type world struct {
	t     *testing.T
	ports map[string]string // ":9000" -> "127.0.0.1:53211"
	dns   map[string][]string
	to    map[string]string // dialed address -> real address

	mu     sync.Mutex
	dialed []string
	out    bytes.Buffer
}

func start(t *testing.T, cfg Config, dns map[string][]string, to map[string]string) *world {
	t.Helper()
	w := &world{t: t, ports: map[string]string{}, dns: dns, to: to}
	g := &gate{
		cfg: cfg,
		listen: func(network, addr string) (net.Listener, error) {
			l, err := net.Listen(network, "127.0.0.1:0")
			if err == nil {
				w.ports[addr] = l.Addr().String()
			}
			return l, err
		},
		dialer: dialer{
			lookup: func(ctx context.Context, host string) ([]netip.Addr, error) {
				if a, err := netip.ParseAddr(host); err == nil {
					return []netip.Addr{a}, nil
				}
				var out []netip.Addr
				for _, s := range w.dns[host] {
					out = append(out, netip.MustParseAddr(s))
				}
				if out == nil {
					return nil, errors.New("no such host")
				}
				return out, nil
			},
			dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
				w.mu.Lock()
				w.dialed = append(w.dialed, addr)
				w.mu.Unlock()
				real, ok := w.to[addr]
				if !ok {
					return nil, errors.New("connection refused")
				}
				return (&net.Dialer{}).DialContext(ctx, network, real)
			},
		},
		inside: func(a netip.Addr) bool { return netip.MustParsePrefix("10.9.0.0/24").Contains(a) },
		out:    lockedWriter{&w.mu, &w.out},
	}
	up := make(chan struct{})
	n := 0
	list, err := g.services()
	if err != nil {
		t.Fatal(err)
	}
	inner := g.listen
	g.listen = func(network, addr string) (net.Listener, error) {
		l, err := inner(network, addr)
		if n++; n == len(list) {
			close(up)
		}
		return l, err
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- g.run(ctx) }()
	<-up
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("run: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("the gate did not stop with its context")
		}
	})
	return w
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func (w *world) output() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.out.String()
}

func (w *world) dials() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.dialed)
}

func (w *world) conn(port int) net.Conn {
	w.t.Helper()
	c, err := net.Dial("tcp", w.ports[":"+strconv.Itoa(port)])
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(func() { c.Close() })
	c.SetDeadline(time.Now().Add(10 * time.Second))
	return c
}

// echo answers what it received once the client has closed its write side.
func echo(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				b, _ := io.ReadAll(c)
				fmt.Fprintf(c, "got %s", b)
			}()
		}
	}()
	return l.Addr().String()
}

func TestIngress(t *testing.T) {
	w := start(t, Config{Ingress: []Target{{"api", 3000}, {"down", 3000}, {"stray", 3000}}},
		map[string][]string{"api": {"10.9.0.2"}, "stray": {"192.168.1.9"}},
		map[string]string{"10.9.0.2:3000": echo(t), "192.168.1.9:3000": echo(t)})

	c := w.conn(IngressPort)
	if err := Connect(c, "api", 3000); err != nil {
		t.Fatal(err)
	}
	io.WriteString(c, "hello")
	c.(*net.TCPConn).CloseWrite()
	if b, err := io.ReadAll(c); err != nil || string(b) != "got hello" {
		t.Errorf("after a half-close: %q, %v", b, err)
	}

	for _, tc := range []struct {
		name, service string
		port          int
	}{
		{"a port that is not exposed", "api", 22},
		{"a service that is not exposed", "db", 3000},
		{"a service that is not running", "down", 3000},
		{"a name that resolves outside the environment", "stray", 3000},
	} {
		if err := Connect(w.conn(IngressPort), tc.service, tc.port); err == nil {
			t.Errorf("%s was connected", tc.name)
		} else if _, ok := errors.AsType[*ConnectError](err); !ok {
			t.Errorf("%s: %v is not a refusal", tc.name, err)
		} else if tc.service == "stray" && !strings.Contains(err.Error(), "not on a network of this environment") {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	for _, d := range w.dials() {
		if strings.HasPrefix(d, "192.168.") {
			t.Error("the gate dialed an address outside the environment for a stream")
		}
	}
}

func TestIngressDataSentWithTheFirstLine(t *testing.T) {
	w := start(t, Config{Ingress: []Target{{"api", 3000}}},
		map[string][]string{"api": {"10.9.0.2"}}, map[string]string{"10.9.0.2:3000": echo(t)})
	c := w.conn(IngressPort)
	io.WriteString(c, "CONNECT api 3000\nearly")
	c.(*net.TCPConn).CloseWrite()
	if b, _ := io.ReadAll(c); string(b) != "OK\ngot early" {
		t.Errorf("got %q", b)
	}
}

func TestForward(t *testing.T) {
	w := start(t, Config{Forwards: []Forward{
		{Name: "postgres", Port: 5432, Upstream: "db.internal:15432", Private: true},
		{Name: "smtp", Port: 2525, Upstream: "mail.example.com:25"},
	}}, map[string][]string{"db.internal": {"172.17.0.1"}, "mail.example.com": {"10.0.0.8"}},
		map[string]string{"172.17.0.1:15432": echo(t), "10.0.0.8:25": echo(t)})

	c := w.conn(5432)
	io.WriteString(c, "query")
	c.(*net.TCPConn).CloseWrite()
	if b, _ := io.ReadAll(c); string(b) != "got query" {
		t.Errorf("forward answered %q", b)
	}

	if b, _ := io.ReadAll(w.conn(2525)); len(b) != 0 {
		t.Errorf("a public forward reached a private address: %q", b)
	}
	if !strings.Contains(w.output(), `{"bento":"refused","host":"mail.example.com","port":25}`+"\n") {
		t.Errorf("refusal is not logged: %q", w.output())
	}
}

// tiredListener runs out of file descriptors once, after its first connection.
type tiredListener struct {
	net.Listener
	calls int
}

func (l *tiredListener) Accept() (net.Conn, error) {
	if l.calls++; l.calls == 2 {
		return nil, &net.OpError{Op: "accept", Err: os.NewSyscallError("accept", syscall.EMFILE)}
	}
	return l.Listener.Accept()
}

func TestAnAcceptErrorDoesNotCloseThePort(t *testing.T) {
	w := &world{t: t}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	w.ports = map[string]string{":5432": l.Addr().String()}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		new(gate).accept(func(_ context.Context, c net.Conn) { io.Copy(c, c) })(ctx, &tiredListener{Listener: l})
	}()
	for _, name := range []string{"first", "second"} { // the first stays open
		c := w.conn(5432)
		io.WriteString(c, name)
		b := make([]byte, len(name))
		if _, err := io.ReadFull(c, b); string(b) != name {
			t.Errorf("the %s connection got %q, %v", name, b, err)
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("the port did not close with its context")
	}
}

func proxyClient(w *world) *http.Client {
	return &http.Client{Transport: &http.Transport{
		Proxy:             http.ProxyURL(&url.URL{Scheme: "http", Host: w.ports[":"+strconv.Itoa(ProxyPort)]}),
		DisableKeepAlives: true,
	}}
}

func TestEgressHTTP(t *testing.T) {
	var seen []string
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Host+" "+r.Header.Get("Proxy-Authorization"))
		io.WriteString(w, "web")
	}))
	defer web.Close()
	addr := web.Listener.Addr().String()
	w := start(t, Config{Egress: []Allow{
		{Host: "api.example.com", Port: 80}, {Host: "*.cdn.example.com", Port: 80}, {Host: "rebound.example.com", Port: 80},
		{Host: "intranet.example.com", Port: 8080, Private: true}, {Host: "9.9.9.9", Port: 80},
	}}, map[string][]string{
		"api.example.com": {"93.184.216.34"}, "a.cdn.example.com": {"93.184.216.35"}, "cdn.example.com": {"93.184.216.35"},
		"rebound.example.com": {"127.0.0.1", "169.254.169.254", "::ffff:10.0.0.1", "100.64.0.1", "fd00::1", "::1"}, "intranet.example.com": {"10.1.1.1"},
		"evil.example.com": {"93.184.216.36"},
	}, map[string]string{
		"93.184.216.34:80": addr, "93.184.216.35:80": addr, "10.1.1.1:8080": addr, "9.9.9.9:80": addr,
		"127.0.0.1:80": addr, "10.0.0.1:80": addr, "93.184.216.36:80": addr,
	})
	client := proxyClient(w)
	for _, tc := range []struct {
		url  string
		code int
	}{
		{"http://api.example.com/x", 200},
		{"http://API.example.com./x", 200},
		{"http://a.cdn.example.com/", 200},
		{"http://cdn.example.com/", 403},
		{"http://intranet.example.com:8080/", 200},
		{"http://intranet.example.com/", 403},
		{"http://9.9.9.9/", 200},
		{"http://evil.example.com/", 403},
		{"http://rebound.example.com/", 403},
		{"http://api.example.com:8443/", 403},
	} {
		req, _ := http.NewRequest("GET", tc.url, nil)
		req.Header.Set("Proxy-Authorization", "secret")
		resp, err := client.Do(req)
		if err != nil {
			t.Errorf("%s: %v", tc.url, err)
			continue
		}
		resp.Body.Close()
		if resp.StatusCode != tc.code {
			t.Errorf("%s: status %d, want %d", tc.url, resp.StatusCode, tc.code)
		}
	}
	for _, s := range seen {
		if strings.Contains(s, "secret") {
			t.Error("proxy credentials were passed on")
		}
	}
	for _, want := range []string{
		`{"bento":"refused","host":"evil.example.com","port":80}`,
		`{"bento":"refused","host":"rebound.example.com","port":80}`,
		`{"bento":"refused","host":"intranet.example.com","port":80}`,
	} {
		if !strings.Contains(w.output(), want+"\n") {
			t.Errorf("missing log line %s", want)
		}
	}
	for _, d := range w.dials() {
		a := netip.MustParseAddrPort(d)
		if !public(a.Addr()) && d != "10.1.1.1:8080" {
			t.Errorf("dialed %s", d)
		}
	}
}

func TestEgressConnect(t *testing.T) {
	web := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "tls") }))
	defer web.Close()
	w := start(t, Config{Egress: []Allow{{Host: "example.com", Port: 443}}},
		map[string][]string{"example.com": {"93.184.216.34"}},
		map[string]string{"93.184.216.34:443": web.Listener.Addr().String()})
	client := proxyClient(w)
	tc := web.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	client.Transport.(*http.Transport).TLSClientConfig = tc
	resp, err := client.Get("https://example.com/")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	if string(b) != "tls" {
		t.Errorf("got %q", b)
	}
	if _, err := client.Get("https://other.example.com/"); err == nil {
		t.Error("CONNECT to a host outside the list succeeded")
	}
	if !strings.Contains(w.output(), `{"bento":"refused","host":"other.example.com","port":443}`) {
		t.Errorf("refusal is not logged: %q", w.output())
	}
}

func TestProxyIsNotAWebServer(t *testing.T) {
	w := start(t, Config{}, nil, nil)
	resp, err := http.Get("http://" + w.ports[":"+strconv.Itoa(ProxyPort)] + "/")
	if err != nil {
		t.Fatal(err)
	}
	if resp.Body.Close(); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status %d", resp.StatusCode)
	}
}

// Each refused name becomes a log line and a record at control.
func TestAHostNameThatCannotExist(t *testing.T) {
	w := start(t, Config{}, nil, nil)
	for _, host := range []string{strings.Repeat("a", 254), strings.Repeat("a", 100_000)} {
		c := w.conn(ProxyPort)
		fmt.Fprintf(c, "GET http://%s/ HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n", host)
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		if resp.Body.Close(); resp.StatusCode != http.StatusBadRequest || len(body) > 1000 {
			t.Errorf("a name of %d bytes: status %d with %d bytes", len(host), resp.StatusCode, len(body))
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.out.Len() > 0 {
		t.Errorf("%d bytes were logged", w.out.Len())
	}
}

func TestSharedServices(t *testing.T) {
	answer := func(name string) *httptest.Server {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, "%s %s %v", name, r.URL.Path, r.Header.Values("X-Bento-Environment"))
			for k := range r.Header {
				if strings.Contains(k, "_") {
					fmt.Fprintf(w, " leaked %s", k)
				}
			}
		}))
		t.Cleanup(s.Close)
		return s
	}
	auth, mail := answer("auth"), answer("mail")
	w := start(t, Config{Env: "login", Shared: []Shared{
		{Name: "auth", Port: 4000, Upstream: auth.URL + "/base"}, {Name: "mail", Port: 4000, Upstream: mail.URL},
	}}, nil, nil)

	get := func(host string) (int, string) {
		c := w.conn(4000)
		fmt.Fprintf(c, "GET /me HTTP/1.1\r\nHost: %s\r\nX-Bento-Environment: other\r\nx_bento_environment: other\r\nConnection: close, X-Bento-Environment\r\n\r\n", host)
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if _, b := get("auth:4000"); b != "auth /base/me [login]" {
		t.Errorf("auth got %q", b)
	}
	if _, b := get("mail"); b != "mail /me [login]" {
		t.Errorf("mail got %q", b)
	}
	if code, _ := get("other"); code != http.StatusNotFound {
		t.Errorf("unknown shared service: status %d", code)
	}
}

// A shared sign-in service builds the address a person returns to from these headers.
func TestSharedServicesSeeTheAddressOfTheVisitor(t *testing.T) {
	got := make(chan http.Header, 1)
	up := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got <- r.Header }))
	defer up.Close()
	w := start(t, Config{Env: "login", Shared: []Shared{{Name: "auth", Port: 4000, Upstream: up.URL}}}, nil, nil)
	c := w.conn(4000)
	fmt.Fprint(c, "GET /start HTTP/1.1\r\nHost: auth\r\nX-Forwarded-Host: app-login.envs.example.test\r\nX-Forwarded-Proto: https\r\nX-Forwarded-For: 6.6.6.6\r\nConnection: close\r\n\r\n")
	if _, err := http.ReadResponse(bufio.NewReader(c), nil); err != nil {
		t.Fatal(err)
	}
	h := <-got
	for name, want := range map[string]string{"X-Forwarded-Host": "app-login.envs.example.test", "X-Forwarded-Proto": "https", "X-Forwarded-For": ""} {
		if v := h.Get(name); v != want {
			t.Errorf("%s: got %q, want %q", name, v, want)
		}
	}
}

// The service behind may read a path more loosely than the gate, and trusts the
// environment header on these paths.
func TestPathsOnlyControlMayCall(t *testing.T) {
	var mu sync.Mutex
	var got []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, r.RequestURI)
		if r.Header.Get("Upgrade") == "h2c" || r.Header.Get("X-Original-Url") != "" || r.Header.Get("X-Rewrite-Url") != "" {
			t.Errorf("%s arrived with %v", r.RequestURI, r.Header)
		}
	}))
	defer up.Close()
	w := start(t, Config{Env: "login", Shared: []Shared{
		{Name: "auth", Port: 4000, Upstream: up.URL + "/base", Refuse: []string{"/Bento/env-hook", "/redeem/"}},
		{Name: "mail", Port: 4000, Upstream: up.URL},
	}}, nil, nil)
	call := func(host, target string, header ...string) (code int, arrived bool) {
		t.Helper()
		mu.Lock()
		got = nil
		mu.Unlock()
		c := w.conn(4000)
		fmt.Fprintf(c, "POST %s HTTP/1.1\r\nHost: %s\r\nContent-Length: 0\r\n%s\r\n", target, host, strings.Join(append(header, ""), "\r\n"))
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatalf("%s: %v", target, err)
		}
		c.Close()
		mu.Lock()
		defer mu.Unlock()
		return resp.StatusCode, len(got) > 0
	}
	for _, target := range []string{
		"/bento/env-hook", "/bento/env-hook?a=b", "/bento/env-hook/", "/bento/env-hook/x", "/bento/env-hook.json", "/redeem", "/REDEEM",
		"/BENTO/Env-Hook", "/bento/%65nv-hook", "/bento%2fenv-hook", "/bento%2Fenv-hook", "/bento/%2565nv-hook", "/bento%252fenv-hook",
		"//bento/env-hook", "/bento//env-hook", "/bento/./env-hook", "/x/../bento/env-hook", "/x/%2e%2e/bento/env-hook", "/x/..%2fbento/env-hook",
		"/../base/bento/env-hook", "/bento/env-hook//..", "/bento/env-hook/x/..",
		"/bento\\env-hook", "/bento%5cenv-hook", "/x/..;/bento/env-hook", "/bento;v=1/env-hook", "/bento/env-hook;v=1", "/bento/env-hook%3b",
		"/bento/env-hook%3fx", "/bento/env-hook%23x", "/bento/env-hook%00", "/bento/env-hook%20", "/bento/env-hook%0a", "/bento%c0%afenv-hook",
		"http://auth/bento/env-hook", "http://auth//bento/env-hook", "x:/bento/env-hook", "x:bento/env-hook", "/\u212a/../redeem", "/bento/env-hoo\u212a",
	} {
		if code, arrived := call("auth", target); arrived || code != http.StatusForbidden && code != http.StatusBadRequest {
			t.Errorf("%s: status %d, arrived %v", target, code, arrived)
		}
	}
	for _, target := range []string{
		"/", "/bento", "/bento/env-hooks", "/bento/sign-in?next=/bento/env-hook", "/users/a%2Fb", "/x/redeem", "/files/a;v=1", "/a//b", "/100%25", "/caf%C3%A9",
	} {
		if code, arrived := call("auth", target); !arrived || code != http.StatusOK {
			t.Errorf("%s: status %d, arrived %v", target, code, arrived)
		}
	}
	if code, arrived := call("mail", "/x/../bento/env-hook"); !arrived || code != http.StatusOK {
		t.Errorf("a service that refuses nothing: status %d, arrived %v", code, arrived)
	}
	// Other ways to name a path, or to get behind the gate with a raw connection.
	call("auth", "/", "X-Original-URL: /bento/env-hook", "X-Rewrite-URL: /bento/env-hook")
	call("auth", "/", "Connection: Upgrade, HTTP2-Settings", "Upgrade: h2c", "HTTP2-Settings: AAMAAABkAAQAAP__")
}

func TestConfigErrors(t *testing.T) {
	for name, cfg := range map[string]Config{
		"two uses of one port":        {Forwards: []Forward{{Name: "a", Port: 5432, Upstream: "a:1"}, {Name: "b", Port: 5432, Upstream: "b:1"}}},
		"a port the gate uses":        {Forwards: []Forward{{Name: "a", Port: ProxyPort, Upstream: "a:1"}}},
		"an upstream with no port":    {Forwards: []Forward{{Name: "a", Port: 1, Upstream: "a"}}},
		"a shared service URL":        {Shared: []Shared{{Name: "a", Port: 1, Upstream: "a:1"}}},
		"a path that has no one form": {Shared: []Shared{{Name: "a", Port: 1, Upstream: "http://a:1", Refuse: []string{"/x/../hook"}}}},
	} {
		if _, err := (&gate{cfg: cfg}).services(); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
