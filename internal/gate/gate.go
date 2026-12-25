package gate

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"bento/internal/core"
)

// FromEnv reads the configuration the runner put into the container.
func FromEnv() (Config, error) {
	var c Config
	raw := os.Getenv(ConfigEnv)
	if raw == "" {
		return c, fmt.Errorf("%s is not set; a runner starts the gate and passes it", ConfigEnv)
	}
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		return c, fmt.Errorf("%s: %w", ConfigEnv, err)
	}
	return c, nil
}

// Run serves the gate until ctx ends. It fails when a port cannot be opened.
func Run(ctx context.Context, cfg Config) error {
	g := &gate{
		cfg:    cfg,
		listen: net.Listen,
		dialer: dialer{lookup: systemLookup, dial: (&net.Dialer{}).DialContext},
		inside: attached,
		out:    os.Stdout,
	}
	return g.run(ctx)
}

type gate struct {
	cfg    Config
	listen func(network, addr string) (net.Listener, error)
	dialer dialer
	inside func(netip.Addr) bool
	tunnel *tunnel

	outMu sync.Mutex
	out   io.Writer
}

type service struct {
	port  int
	serve func(ctx context.Context, l net.Listener) error
}

func (g *gate) services() ([]service, error) {
	g.tunnel = newTunnel(g.cfg.TunnelKey)
	list := []service{
		{IngressPort, g.accept(g.ingress)},
		{ProxyPort, g.http(http.HandlerFunc(g.proxy))},
	}
	for _, f := range g.cfg.Forwards {
		host, portText, err := net.SplitHostPort(f.Upstream)
		port, perr := strconv.ParseUint(portText, 10, 16)
		if err != nil || perr != nil {
			return nil, fmt.Errorf("forward %s: upstream %q is not host:port", f.Name, f.Upstream)
		}
		list = append(list, service{f.Port, g.accept(func(ctx context.Context, c net.Conn) {
			up, err := g.forward(ctx, f, host, int(port))
			if err != nil {
				g.failed(host, int(port), err)
				return
			}
			Splice(c, c, up)
		})})
	}
	byPort := map[int]map[string]http.Handler{}
	for _, s := range g.cfg.Shared {
		u, err := url.Parse(s.Upstream)
		if err != nil || u.Host == "" {
			return nil, fmt.Errorf("shared service %s: upstream %q is not a URL", s.Name, s.Upstream)
		}
		if byPort[s.Port] == nil {
			byPort[s.Port] = map[string]http.Handler{}
		}
		if byPort[s.Port][normalHost(s.Name)], err = refuse(s.Refuse, g.shared(s, u)); err != nil {
			return nil, fmt.Errorf("shared service %s: %w", s.Name, err)
		}
	}
	for port, hosts := range byPort {
		list = append(list, service{port, g.http(byHost(hosts))})
	}
	seen := map[int]bool{}
	for _, s := range list {
		if seen[s.port] {
			return nil, fmt.Errorf("port %d is used twice", s.port)
		}
		seen[s.port] = true
	}
	return list, nil
}

func (g *gate) forward(ctx context.Context, f Forward, host string, port int) (net.Conn, error) {
	if f.Tunnel {
		return g.tunnel.dial(ctx, f.Name, f.Port)
	}
	return g.dialer.connect(ctx, host, port, outside(f.Private), "a public address")
}

func (g *gate) run(ctx context.Context) error {
	list, err := g.services()
	if err != nil {
		return err
	}
	listeners := make([]net.Listener, len(list))
	for i, s := range list {
		l, err := g.listen("tcp", ":"+strconv.Itoa(s.port))
		if err != nil {
			for _, open := range listeners[:i] {
				open.Close()
			}
			return fmt.Errorf("open port %d: %w", s.port, err)
		}
		listeners[i] = l
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
	for i, s := range list {
		wg.Go(func() {
			if err := s.serve(ctx, listeners[i]); err != nil && ctx.Err() == nil {
				cancel(fmt.Errorf("port %d: %w", s.port, err))
			}
		})
	}
	slog.Info("gate is up", "env", g.cfg.Env, "ports", len(list))
	wg.Wait()
	if err := context.Cause(ctx); !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

// accept runs handle for each connection and closes them all when ctx ends.
func (g *gate) accept(handle func(ctx context.Context, c net.Conn)) func(context.Context, net.Listener) error {
	return func(ctx context.Context, l net.Listener) error {
		stop := context.AfterFunc(ctx, func() { l.Close() })
		defer stop()
		var wg sync.WaitGroup
		defer wg.Wait()
		var delay time.Duration
		for {
			c, err := l.Accept()
			if errors.Is(err, net.ErrClosed) {
				return err
			}
			if err != nil { // such as too many open files, which passes
				delay = min(max(5*time.Millisecond, 2*delay), time.Second)
				slog.Warn("accept failed", "addr", l.Addr(), "error", err)
				time.Sleep(delay)
				continue
			}
			delay = 0
			wg.Go(func() {
				defer c.Close()
				stop := context.AfterFunc(ctx, func() { c.Close() })
				defer stop()
				handle(ctx, c)
			})
		}
	}
}

func (g *gate) http(h http.Handler) func(context.Context, net.Listener) error {
	return func(ctx context.Context, l net.Listener) error {
		srv := &http.Server{
			Handler:           h,
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       2 * time.Minute,
			BaseContext:       func(net.Listener) context.Context { return ctx },
			ErrorLog:          log.New(io.Discard, "", 0),
		}
		stop := context.AfterFunc(ctx, func() { srv.Close() })
		defer stop()
		return srv.Serve(l)
	}
}

// ingress answers one stream of the runner: "CONNECT <service> <port>", or
// "TUNNEL <key>".
func (g *gate) ingress(ctx context.Context, c net.Conn) {
	c.SetReadDeadline(time.Now().Add(dialTimeout))
	r := bufio.NewReaderSize(c, 1024)
	line, err := r.ReadSlice('\n')
	if err != nil {
		return
	}
	c.SetReadDeadline(time.Time{})
	f := strings.Fields(string(line))
	if len(f) == 2 && f[0] == "TUNNEL" {
		g.tunnel.park(ctx, c, f[1])
		return
	}
	up, err := g.target(ctx, f)
	if err != nil {
		fmt.Fprintf(c, "ERR %s\n", oneLine(err))
		return
	}
	if _, err := io.WriteString(c, "OK\n"); err != nil {
		up.Close()
		return
	}
	Splice(c, r, up)
}

// Connect asks the gate at the other end of c for a service. After a nil error
// c is a raw connection to it.
func Connect(c net.Conn, service string, port int) error {
	if _, err := fmt.Fprintf(c, "CONNECT %s %d\n", service, port); err != nil {
		return err
	}
	return answer(c)
}

func answer(c net.Conn) error {
	line, err := readLine(c)
	if err != nil {
		return err
	}
	if msg, failed := strings.CutPrefix(line, "ERR "); failed {
		return &ConnectError{msg}
	} else if line != "OK" {
		return fmt.Errorf("gate sent %q", line)
	}
	return nil
}

// readLine reads byte by byte: what follows the line belongs to the service.
func readLine(c net.Conn) (string, error) {
	var line []byte
	for b := make([]byte, 1); ; {
		if _, err := io.ReadFull(c, b); err != nil {
			return "", fmt.Errorf("gate did not answer: %w", err)
		}
		if b[0] == '\n' {
			return string(line), nil
		}
		if line = append(line, b[0]); len(line) > 1024 {
			return "", errors.New("gate sent an endless line")
		}
	}
}

// ConnectError is the gate's own refusal, as opposed to a broken connection to it.
type ConnectError struct{ Message string }

func (e *ConnectError) Error() string { return e.Message }

func (g *gate) target(ctx context.Context, f []string) (net.Conn, error) {
	if len(f) != 3 || f[0] != "CONNECT" {
		return nil, errors.New("want CONNECT <service> <port>")
	}
	port, err := strconv.Atoi(f[2])
	if err != nil {
		return nil, fmt.Errorf("port %q is not a number", f[2])
	}
	for _, t := range g.cfg.Ingress {
		if t.Service == f[1] && t.Port == port {
			return g.dialer.connect(ctx, t.Service, t.Port, g.inside, "on a network of this environment")
		}
	}
	return nil, fmt.Errorf("%s:%d is not exposed", f[1], port)
}

// proxy is the outbound HTTP proxy.
func (g *gate) proxy(w http.ResponseWriter, r *http.Request) {
	target := r.Host
	defaultPort := 443
	if r.Method != http.MethodConnect {
		if r.URL.Scheme != "http" || r.URL.Host == "" {
			http.Error(w, "bento gate: this is an HTTP proxy; send an absolute http:// URL or CONNECT", http.StatusBadRequest)
			return
		}
		target, defaultPort = r.URL.Host, 80
	}
	host, port, err := splitTarget(target, defaultPort)
	if err != nil {
		http.Error(w, "bento gate: "+err.Error(), http.StatusBadRequest)
		return
	}
	allow, ok := g.allowed(host, port)
	if !ok {
		g.refused(host, port)
		http.Error(w, fmt.Sprintf("bento gate: %s:%d is not in the egress list of this component's descriptor", host, port), http.StatusForbidden)
		return
	}
	connect := func(ctx context.Context) (net.Conn, error) {
		return g.dialer.connect(ctx, host, port, outside(allow.Private), "a public address")
	}
	if r.Method == http.MethodConnect {
		up, err := connect(r.Context())
		if err != nil {
			g.proxyError(w, host, port, err)
			return
		}
		c, buf, err := http.NewResponseController(w).Hijack()
		if err != nil {
			up.Close()
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer c.Close()
		stop := context.AfterFunc(r.Context(), func() { c.Close(); up.Close() })
		defer stop()
		if _, err := io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
			up.Close()
			return
		}
		Splice(c, buf.Reader, up)
		return
	}
	// One transport per request: a pooled connection would outlive the check of its address.
	tr := &http.Transport{
		DialContext:       func(ctx context.Context, _, _ string) (net.Conn, error) { return connect(ctx) },
		DisableKeepAlives: true, DisableCompression: true,
	}
	defer tr.CloseIdleConnections()
	(&httputil.ReverseProxy{
		Transport:     tr,
		FlushInterval: -1,
		ErrorLog:      log.New(io.Discard, "", 0),
		Rewrite:       func(p *httputil.ProxyRequest) { p.Out.Host = "" },
		ErrorHandler:  func(w http.ResponseWriter, _ *http.Request, err error) { g.proxyError(w, host, port, err) },
	}).ServeHTTP(w, r)
}

func (g *gate) proxyError(w http.ResponseWriter, host string, port int, err error) {
	g.failed(host, port, err)
	code := http.StatusBadGateway
	if _, ok := errors.AsType[*refusedError](err); ok {
		code = http.StatusForbidden
	}
	http.Error(w, "bento gate: "+err.Error(), code)
}

func (g *gate) allowed(host string, port int) (Allow, bool) {
	var found Allow
	ok := false
	for _, a := range g.cfg.Egress {
		if a.allows(host, port) {
			found, ok = a, true
			if a.Private {
				break
			}
		}
	}
	return found, ok
}

func splitTarget(target string, defaultPort int) (string, int, error) {
	host, portText, err := net.SplitHostPort(target)
	if err != nil {
		host, portText = strings.Trim(target, "[]"), strconv.Itoa(defaultPort)
	}
	if len(host) > 253 { // longer than DNS allows; a refused name is logged
		return "", 0, fmt.Errorf("a host name of %d bytes cannot exist", len(host))
	}
	port, err := strconv.ParseUint(portText, 10, 16)
	if err != nil || host == "" || port == 0 {
		return "", 0, fmt.Errorf("%q is not host:port", target)
	}
	return normalHost(host), int(port), nil
}

func (g *gate) shared(s Shared, upstream *url.URL) http.Handler {
	dial := (&net.Dialer{Timeout: dialTimeout}).DialContext
	if s.Tunnel {
		dial = func(ctx context.Context, _, _ string) (net.Conn, error) { return g.tunnel.dial(ctx, s.Name, s.Port) }
	}
	return &httputil.ReverseProxy{
		Transport: &http.Transport{
			DialContext:         dial,
			MaxIdleConnsPerHost: 8, IdleConnTimeout: time.Minute, DisableCompression: true,
		},
		FlushInterval: -1,
		ErrorLog:      log.New(io.Discard, "", 0),
		Rewrite: func(p *httputil.ProxyRequest) {
			p.SetURL(upstream)
			for name := range p.Out.Header {
				// Some frameworks read X_Bento_Environment as the same header, and
				// some take the path from the other two.
				switch strings.ToLower(strings.ReplaceAll(name, "_", "-")) {
				case strings.ToLower(core.EnvHeader), "x-original-url", "x-rewrite-url":
					delete(p.Out.Header, name)
				}
			}
			// An upgrade to HTTP/2 would give the caller a connection on which the
			// gate sees neither paths nor headers.
			if up := p.Out.Header.Get("Upgrade"); up != "" && !strings.EqualFold(up, "websocket") {
				p.Out.Header.Del("Upgrade")
				p.Out.Header.Del("Connection")
			}
			// ReverseProxy removes these two. A sign-in service needs them to send a
			// person back to the environment. They are claims of the caller, as its body is.
			for _, name := range []string{"X-Forwarded-Host", "X-Forwarded-Proto"} {
				if v := p.In.Header.Values(name); len(v) > 0 {
					p.Out.Header[name] = v
				}
			}
			p.Out.Header.Set(core.EnvHeader, g.cfg.Env)
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			slog.Warn("shared service failed", "upstream", upstream.Host, "error", err)
			http.Error(w, "bento gate: the shared service does not answer", http.StatusBadGateway)
		},
	}
}

func byHost(hosts map[string]http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		h, ok := hosts[normalHost(host)]
		if !ok {
			http.Error(w, fmt.Sprintf("bento gate: no shared service named %q", host), http.StatusNotFound)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// refused writes the line the control service counts.
func (g *gate) refused(host string, port int) {
	b, _ := json.Marshal(struct {
		Bento string `json:"bento"`
		Host  string `json:"host"`
		Port  int    `json:"port"`
	}{"refused", host, port})
	g.outMu.Lock()
	defer g.outMu.Unlock()
	g.out.Write(append(b, '\n'))
}

func (g *gate) failed(host string, port int, err error) {
	if _, ok := errors.AsType[*refusedError](err); ok {
		g.refused(host, port)
		return
	}
	slog.Warn("outbound connection failed", "host", host, "port", port, "error", err)
}

// halfClosedIdle ends a connection whose one direction is finished and whose
// other direction has gone quiet, so an abandoned peer does not hold it open.
const halfClosedIdle = time.Minute

// Splice copies both ways between client (read through r) and up, closes each
// write side when its source ends, and returns when both are done.
func Splice(client net.Conn, r io.Reader, up net.Conn) {
	defer up.Close()
	defer client.Close()
	done := make(chan error, 2)
	quiet := make(chan struct{}, 1)
	go func() { done <- copyHalf(up, r, quiet) }()
	go func() { done <- copyHalf(client, up, quiet) }()
	if <-done != nil {
		client.Close()
		up.Close()
		<-done
		return
	}
	idle := time.NewTimer(halfClosedIdle)
	defer idle.Stop()
	for {
		select {
		case <-done:
			return
		case <-quiet:
			idle.Reset(halfClosedIdle)
		case <-idle.C:
			client.Close()
			up.Close()
			<-done
			return
		}
	}
}

func copyHalf(dst net.Conn, src io.Reader, activity chan<- struct{}) error {
	_, err := io.Copy(dst, &activityReader{src, activity})
	if err != nil {
		return err
	}
	if hc, ok := dst.(interface{ CloseWrite() error }); ok {
		return hc.CloseWrite()
	}
	return dst.Close()
}

type activityReader struct {
	io.Reader
	activity chan<- struct{}
}

func (a *activityReader) Read(p []byte) (int, error) {
	n, err := a.Reader.Read(p)
	select {
	case a.activity <- struct{}{}:
	default:
	}
	return n, err
}
