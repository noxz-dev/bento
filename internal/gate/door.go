package gate

import (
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
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"bento/internal/core"
)

// The door of a service that can sleep is a container of its own. It has the
// name of the service, so callers always reach the door, and the service itself
// is known to the door alone. While the service does not run, the door leaves
// each request where it is: the caller waits, and nothing of the request is
// read, so nothing is lost and nothing is kept in memory.
//
// Two sides share the work. The runner alone starts and stops the container. It
// names the run that callers may reach, "" while there is none. The door alone
// decides who gets in. It says what it wants, and gives a run back only when
// nobody is inside and nobody can get in any more:
//
//	waking   callers wait until the named run is healthy
//	awake    callers pass
//	closing  nobody is inside, callers wait, the runner may end the run
//	asleep   there is no run, and nobody has asked for one
//
// Both sides say what is and not what changed, so either may start again at any
// moment. A door that starts knows no run. It lets nobody in before the runner
// has named one, because that run could be about to end.
const (
	// DoorEnv is the environment variable that holds a DoorConfig as JSON.
	DoorEnv = "BENTO_DOOR_CONFIG"
	// DoorPort is where the runner speaks with a door. Everything in the
	// environment reaches it, so nothing said there can do more than wake this one
	// service or let it sleep.
	DoorPort = 19001

	// runnerPatience is how long callers wait for a runner that does not act.
	runnerPatience = 5 * time.Minute
	doorCheckEvery = 50 * time.Millisecond
	doorCheckLimit = 5 * time.Second
	// dialPatience covers a port that opens a moment after the health check passes.
	// Nothing was sent yet, so trying again repeats nothing.
	dialPatience = 5 * time.Second
	// doorWait is how long the door keeps a question of the runner that has no answer yet.
	doorWait  = 20 * time.Second
	doorLeave = 5 * time.Second // for what is inside when the door itself is stopped

	// A service has room for few connections that it has not accepted yet, and the
	// kernel cuts the others. So those who waited go in one after another: this many
	// at once, and the next when the service answers one or after doorTurn.
	doorTurns = 8
	doorTurn  = 100 * time.Millisecond
)

// DoorConfig is what one door stands in front of.
type DoorConfig struct {
	Service string        `json:"service"` // for messages
	Behind  string        `json:"behind"`  // its container, by the name that only the door uses
	Ports   []int         `json:"ports"`
	Health  core.Health   `json:"health"`
	After   core.Duration `json:"after"` // without a request, the service may sleep
}

// Tell is what the runner says to a door.
type Tell struct {
	// Run is the run of the container that callers may reach. "" says that there
	// is none, or that it is being ended.
	Run string `json:"run"`
	// Close asks the door to give this run back, which it does only when nobody uses it.
	Close bool `json:"close,omitempty"`
}

// Wish is what a door answers.
type Wish string

const (
	WishNone   Wish = ""       // all is as it should be
	WishWake   Wish = "wake"   // somebody waits, and there is no run
	WishSleep  Wish = "sleep"  // nobody has used the run for long enough
	WishClosed Wish = "closed" // nobody can reach the run any more, so it may be ended
)

type phase int

const (
	waking phase = iota
	awake
	closing
	asleep
)

type door struct {
	cfg    DoorConfig
	dialer dialer
	inside func(netip.Addr) bool
	turns  chan struct{} // capacity doorTurns

	mu      sync.Mutex
	phase   phase
	run     string        // as the runner named it last
	named   bool          // the runner has named a run since waking began
	limit   time.Time     // callers wait no longer than this while waking or closing
	using   int           // requests that were let in and are not finished
	waiting int           // requests that wait
	quiet   time.Time     // when the last one finished
	news    chan struct{} // closed and replaced when phase, run or limit changes
}

// RunDoor serves a door until ctx ends, configured by one environment variable.
func RunDoor(ctx context.Context) error {
	var cfg DoorConfig
	if err := json.Unmarshal([]byte(os.Getenv(DoorEnv)), &cfg); err != nil {
		return fmt.Errorf("%s: %w; a runner starts the door and passes it", DoorEnv, err)
	}
	d := newDoor(cfg, dialer{lookup: systemLookup, dial: (&net.Dialer{}).DialContext}, attached)
	return d.serve(ctx, net.Listen)
}

func newDoor(cfg DoorConfig, dial dialer, inside func(netip.Addr) bool) *door {
	return &door{cfg: cfg, dialer: dial, inside: inside, turns: make(chan struct{}, doorTurns), limit: time.Now().Add(runnerPatience), news: make(chan struct{})}
}

func (d *door) serve(ctx context.Context, listen func(network, addr string) (net.Listener, error)) error {
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	servers := map[int]*http.Server{DoorPort: {Handler: http.HandlerFunc(d.control)}}
	for _, port := range d.cfg.Ports {
		servers[port] = &http.Server{
			Handler: d.pass(port), Protocols: protocols, DisableGeneralOptionsHandler: true,
			// The service has its own limits. The door has no limits in time, and in size
			// only what keeps one caller from filling its memory.
			MaxHeaderBytes: 16 << 20,
			HTTP2:          &http.HTTP2Config{MaxConcurrentStreams: 1 << 20, MaxReceiveBufferPerStream: 256 << 10, MaxReceiveBufferPerConnection: 4 << 20},
		}
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	listeners := map[int]net.Listener{}
	for port, srv := range servers {
		l, err := listen("tcp", ":"+strconv.Itoa(port))
		if err != nil {
			for _, open := range listeners {
				open.Close()
			}
			return fmt.Errorf("open port %d: %w", port, err)
		}
		listeners[port] = l
		srv.ErrorLog = log.New(io.Discard, "", 0)
	}
	var wg sync.WaitGroup
	wg.Go(func() { d.watch(ctx) })
	for port, srv := range servers {
		wg.Go(func() {
			if err := srv.Serve(listeners[port]); !errors.Is(err, http.ErrServerClosed) {
				cancel(fmt.Errorf("port %d: %w", port, err))
			}
		})
	}
	slog.Info("door is up", "service", d.cfg.Service, "ports", d.cfg.Ports)
	<-ctx.Done()
	d.end()
	leave, stop := context.WithTimeout(context.WithoutCancel(ctx), doorLeave)
	defer stop()
	for _, srv := range servers {
		wg.Go(func() {
			if srv.Shutdown(leave) != nil {
				srv.Close()
			}
		})
	}
	wg.Wait()
	if err := context.Cause(ctx); !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

// change needs d.mu. It tells everybody who waits to look again.
func (d *door) change(p phase) {
	d.phase = p
	close(d.news)
	d.news = make(chan struct{})
}

// wake needs d.mu.
func (d *door) wake() {
	d.named, d.limit = false, time.Now().Add(runnerPatience)
	d.change(waking)
}

// end sends away who waits, because the door itself is stopped.
func (d *door) end() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.limit = time.Time{}
	d.change(d.phase)
}

// enter returns when the service is awake, and counts the request until leave.
// held: it had to wait.
func (d *door) enter(ctx context.Context) (held bool, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.waiting++
	defer func() { d.waiting-- }()
	if d.phase == asleep {
		d.wake()
	}
	for d.phase != awake {
		held = true
		left := time.Until(d.limit)
		if left <= 0 {
			if d.named {
				return held, fmt.Errorf("%s was asleep and did not become healthy within %s", d.cfg.Service, d.cfg.Health.Timeout.D())
			}
			return held, fmt.Errorf("%s is asleep, and its host does not start it", d.cfg.Service)
		}
		news, late := d.news, time.NewTimer(left)
		d.mu.Unlock()
		select {
		case <-news:
		case <-late.C:
		case <-ctx.Done():
		}
		late.Stop()
		d.mu.Lock()
		if ctx.Err() != nil {
			return held, ctx.Err()
		}
	}
	d.using++
	return held, nil
}

// turn waits until one who was held may go in. done ends the turn.
func (d *door) turn(ctx context.Context) (done func(), err error) {
	select {
	case d.turns <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	done = sync.OnceFunc(func() { <-d.turns })
	time.AfterFunc(doorTurn, done)
	return done, nil
}

// answered calls done when the service begins to answer.
type answered struct {
	http.RoundTripper
	done func()
}

func (a answered) RoundTrip(r *http.Request) (*http.Response, error) {
	defer a.done()
	return a.RoundTripper.RoundTrip(r)
}

func (d *door) leave() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.using--
	d.quiet = time.Now()
}

// name takes the run that callers may reach.
func (d *door) name(run string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if run == d.run {
		return
	}
	d.run = run
	switch {
	case run == "" && d.phase == closing && d.waiting == 0:
		d.change(asleep)
		return
	case d.phase != waking:
		d.wake()
	}
	// Only the first run counts: one that crashes over and over does not get more time.
	if run != "" && !d.named {
		d.named, d.limit = true, time.Now().Add(d.cfg.Health.Timeout.D())
	}
	d.change(waking)
}

// idle needs d.mu. It is how long the run still has to stay unused before the
// service may sleep; 0 or less means now.
func (d *door) idle() time.Duration {
	if d.phase != awake || d.using > 0 || d.waiting > 0 {
		return d.cfg.After.D()
	}
	return d.cfg.After.D() - time.Since(d.quiet)
}

// giveBack closes the door for a run that nobody uses.
func (d *door) giveBack(run string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if run == "" || run != d.run {
		return false
	}
	if d.phase == awake && d.idle() <= 0 {
		d.limit, d.named = time.Now().Add(runnerPatience), false
		d.change(closing)
	}
	return d.phase == closing
}

// wish waits until the runner has something to do, but no longer than doorWait.
func (d *door) wish(ctx context.Context) Wish {
	until := time.Now().Add(doorWait)
	for {
		d.mu.Lock()
		p, run, news, idle := d.phase, d.run, d.news, d.idle()
		d.mu.Unlock()
		switch {
		case p == waking && run == "":
			return WishWake
		case p == closing, p == awake && idle <= 0:
			return WishSleep
		}
		left := time.Until(until)
		if left <= 0 {
			return WishNone
		}
		next := time.NewTimer(min(left, max(idle, time.Millisecond)))
		select {
		case <-news:
		case <-next.C:
		case <-ctx.Done():
			next.Stop()
			return WishNone
		}
		next.Stop()
	}
}

func (d *door) control(w http.ResponseWriter, r *http.Request) {
	var t Tell
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&t); err != nil || r.Method != http.MethodPost {
		http.Error(w, "bento door: only a runner calls this port", http.StatusBadRequest)
		return
	}
	var answer Wish
	if t.Close {
		if d.giveBack(t.Run) {
			answer = WishClosed
		}
	} else {
		d.name(t.Run)
		answer = d.wish(r.Context())
	}
	_ = json.NewEncoder(w).Encode(answer)
}

// TellDoor speaks with the door at the other end of c, once. The answer to a
// run that is only named may take as long as doorWait.
func TellDoor(ctx context.Context, c net.Conn, t Tell) (Wish, error) {
	raw, err := json.Marshal(t)
	if err != nil {
		return WishNone, err
	}
	client := http.Client{Timeout: 2 * doorWait, Transport: &http.Transport{
		DialContext: func(context.Context, string, string) (net.Conn, error) { return c, nil }, DisableKeepAlives: true,
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://door", strings.NewReader(string(raw)))
	if err != nil {
		return WishNone, err
	}
	res, err := client.Do(req)
	if err != nil {
		return WishNone, err
	}
	defer res.Body.Close()
	var answer Wish
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<10)).Decode(&answer); err != nil {
		return WishNone, fmt.Errorf("the door sent no answer: %w", err)
	}
	return answer, nil
}

// watch checks the named run while callers wait for it, and lets them in.
func (d *door) watch(ctx context.Context) {
	for ctx.Err() == nil {
		d.mu.Lock()
		run, news := d.run, d.news
		check := d.phase == waking && run != ""
		d.mu.Unlock()
		if !check {
			select {
			case <-news:
			case <-ctx.Done():
			}
			continue
		}
		if d.healthy(ctx) {
			d.mu.Lock()
			if d.phase == waking && d.run == run {
				d.quiet = time.Now()
				d.change(awake)
			}
			d.mu.Unlock()
			continue
		}
		select {
		case <-news:
		case <-time.After(doorCheckEvery):
		case <-ctx.Done():
		}
	}
}

func (d *door) healthy(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, doorCheckLimit)
	defer cancel()
	up, err := d.connect(ctx, d.cfg.Health.Port, 0, 1)
	if err != nil {
		return false
	}
	defer up.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.upstream(d.cfg.Health.Port)+d.cfg.Health.HTTP, nil)
	if err != nil {
		return false
	}
	req.Header.Set("User-Agent", "bento-health")
	res, err := up.RoundTrip(req)
	return err == nil && res.StatusCode < 400
}

func (d *door) upstream(port int) string {
	return "http://" + net.JoinHostPort(d.cfg.Behind, strconv.Itoa(port))
}

// connect opens a connection for one request. A pool would not do: the service
// can close a kept connection at the moment a request goes out on it. That
// request is then lost, or is sent again without knowing whether the service had
// read it, which is what http.Transport does.
func (d *door) connect(ctx context.Context, port int, patience time.Duration, protoMajor int) (*http.ClientConn, error) {
	t := &http.Transport{
		Protocols: new(http.Protocols), DisableCompression: true, MaxResponseHeaderBytes: 16 << 20,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return d.dialer.connect(ctx, d.cfg.Behind, port, d.inside, "on a network of this environment")
		},
	}
	if protoMajor == 2 { // as the caller speaks, so that gRPC works
		t.Protocols.SetUnencryptedHTTP2(true)
	} else {
		t.Protocols.SetHTTP1(true)
	}
	for until := time.Now().Add(patience); ; {
		c, err := t.NewClientConn(ctx, "http", net.JoinHostPort(d.cfg.Behind, strconv.Itoa(port)))
		if err == nil || ctx.Err() != nil || time.Now().After(until) {
			return c, err
		}
		select {
		case <-ctx.Done():
		case <-time.After(doorCheckEvery):
		}
	}
}

// pass answers callers on one port with what the service answers.
func (d *door) pass(port int) http.Handler {
	pool := &buffers{}
	silent := func(w http.ResponseWriter, r *http.Request, err error) {
		if r.Context().Err() == nil {
			slog.Warn("the service did not answer", "service", d.cfg.Service, "port", port, "error", err)
		}
		http.Error(w, "bento: "+d.cfg.Service+" does not answer", http.StatusBadGateway)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		held, err := d.enter(r.Context())
		if err != nil {
			http.Error(w, "bento: "+err.Error(), http.StatusServiceUnavailable)
			return
		}
		defer d.leave()
		done := func() {}
		if held {
			if done, err = d.turn(r.Context()); err != nil {
				return // the caller has left
			}
		}
		up, err := d.connect(r.Context(), port, dialPatience, r.ProtoMajor)
		if err != nil {
			silent(w, r, err)
			return
		}
		defer up.Close()
		// Otherwise the server reads the rest of the request itself as soon as the
		// service begins to answer, and the service would miss it. HTTP/2 has no such rule.
		_ = http.NewResponseController(w).EnableFullDuplex()
		(&httputil.ReverseProxy{
			Transport:     answered{up, done},
			Rewrite:       func(p *httputil.ProxyRequest) { d.unchanged(p, port) },
			FlushInterval: -1,
			BufferPool:    pool,
			ErrorLog:      log.New(io.Discard, "", 0),
			ErrorHandler:  silent,
		}).ServeHTTP(plainWriter{w}, r)
	})
}

// unchanged takes back what ReverseProxy does to a request.
func (d *door) unchanged(p *httputil.ProxyRequest, port int) {
	p.Out.URL.Scheme, p.Out.URL.Host = "http", net.JoinHostPort(d.cfg.Behind, strconv.Itoa(port))
	p.Out.URL.RawQuery = p.In.URL.RawQuery
	// The path as it was written: a parsed one can come out with other escapes.
	if path, _, _ := strings.Cut(p.In.RequestURI, "?"); path == "*" || strings.HasPrefix(path, "/") && !strings.HasPrefix(path, "//") {
		p.Out.URL.Opaque = path
	}
	for _, name := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"} {
		if v, ok := p.In.Header[name]; ok {
			p.Out.Header[name] = slices.Clone(v)
		}
	}
	p.Out.Trailer = p.In.Trailer // filled when the body has been read
}

// plainWriter keeps the server from adding headers that the service left out.
type plainWriter struct{ http.ResponseWriter }

func (w plainWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w plainWriter) WriteHeader(code int) {
	for _, name := range []string{"Date", "Content-Type"} {
		if h := w.Header(); h[name] == nil {
			h[name] = nil
		}
	}
	w.ResponseWriter.WriteHeader(code)
}

type buffers struct{ pool sync.Pool }

func (b *buffers) Get() []byte {
	if p, ok := b.pool.Get().(*[]byte); ok {
		return *p
	}
	return make([]byte, 32<<10)
}
func (b *buffers) Put(p []byte) { b.pool.Put(&p) }
