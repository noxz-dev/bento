package gate

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"bento/internal/core"
)

// sleeper is a service behind a door, together with what a runner does for it:
// it has a container that starts and stops, and remembers which run it ends.
type sleeper struct {
	t       *testing.T
	d       *door
	addr    string // of the door
	handler http.HandlerFunc
	startup atomic.Int64 // how long a start takes
	sick    atomic.Bool  // the health check fails
	stopped atomic.Int32
	started atomic.Int32
	inside  atomic.Int32 // requests that the service works on

	control   string // of the door
	endRunner func()
	end       func() // of the door and its runner

	mu      sync.Mutex
	srv     *http.Server
	at      string
	run     string
	ending  string // the run that the runner has begun to end
	pauseAt string // where the next runner that comes along stays until it ends
	paused  bool
}

const doorAfter = 60 * time.Millisecond

func newSleeper(t *testing.T, handler http.HandlerFunc) *sleeper {
	t.Helper()
	s := &sleeper{t: t, handler: handler}
	s.startup.Store(int64(100 * time.Millisecond))
	s.open()
	return s
}

// open starts a door and its runner. The ones before have to be closed.
func (s *sleeper) open() {
	cfg := DoorConfig{Service: "api", Behind: "api-sleeper", Ports: []int{9090}, Health: core.Health{HTTP: "/healthz", Port: 9090, Timeout: core.Duration(time.Second)}, After: core.Duration(doorAfter)}
	table := dialer{
		lookup: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("10.9.0.7")}, nil
		},
		dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			s.mu.Lock()
			at := s.at
			s.mu.Unlock()
			if at == "" {
				return nil, errors.New("connection refused")
			}
			return (&net.Dialer{}).DialContext(ctx, network, at)
		},
	}
	d := newDoor(cfg, table, func(netip.Addr) bool { return true })
	ports := sync.Map{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	up := make(chan struct{}, 2)
	go func() {
		defer close(done)
		if err := d.serve(ctx, func(network, addr string) (net.Listener, error) {
			l, err := net.Listen(network, "127.0.0.1:0")
			if err == nil {
				ports.Store(addr, l.Addr().String())
			}
			up <- struct{}{}
			return l, err
		}); err != nil {
			s.t.Error(err)
		}
	}()
	<-up
	<-up
	at, _ := ports.Load(":9090")
	control, _ := ports.Load(":" + strconv.Itoa(DoorPort))
	s.d, s.addr, s.control = d, at.(string), control.(string)
	s.endRunner = s.runner()
	var once sync.Once
	s.end = func() { once.Do(func() { s.endRunner(); cancel(); <-done }) }
	s.t.Cleanup(func() { s.end(); s.stop() })
}

// holdRunner lets the runner stay at a point, as if it had ended there.
func (s *sleeper) holdRunner(point string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pauseAt, s.paused = point, false
}

func (s *sleeper) runnerHeld() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.paused
}

func (s *sleeper) nextRunner() {
	s.endRunner()
	s.holdRunner("")
	s.endRunner = s.runner()
}

// runner converges the container and the door until it is stopped. Whatever it
// has to remember is in s, so that a second one can take over at any moment.
func (s *sleeper) runner() (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	tell := func(t Tell) Wish {
		c, err := net.Dial("tcp", s.control)
		if err != nil {
			return WishNone
		}
		defer c.Close()
		w, _ := TellDoor(ctx, c, t)
		return w
	}
	at := func(where string) bool { // a point at which a runner may end
		s.mu.Lock()
		s.paused = s.pauseAt == where
		stay := s.paused
		s.mu.Unlock()
		if stay {
			<-ctx.Done()
		}
		return ctx.Err() == nil
	}
	go func() {
		defer close(done)
		for at("looking") {
			s.mu.Lock()
			run, ending := s.run, s.ending
			s.mu.Unlock()
			if run != "" && run == ending {
				if !at("stopping") {
					return
				}
				s.stop()
				run = ""
			}
			switch tell(Tell{Run: run}) {
			case WishWake:
				if at("starting") && run == "" {
					s.start()
				}
			case WishSleep:
				if tell(Tell{Run: run, Close: true}) == WishClosed && at("closed") {
					s.mu.Lock()
					s.ending = run
					s.mu.Unlock()
				}
			}
		}
	}()
	return func() { cancel(); <-done }
}

func (s *sleeper) start() {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		s.t.Error(err)
		return
	}
	healthyAt := time.Now().Add(time.Duration(s.startup.Load()))
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	srv := &http.Server{Protocols: protocols, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" && r.UserAgent() == "bento-health" {
			if s.sick.Load() || time.Now().Before(healthyAt) {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
			return
		}
		if time.Now().Before(healthyAt) {
			s.t.Error("a request came before the service was healthy")
		}
		s.inside.Add(1)
		defer s.inside.Add(-1)
		s.handler(w, r)
	})}
	go srv.Serve(l)
	n := s.started.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.srv, s.at, s.run = srv, l.Addr().String(), fmt.Sprintf("run %d", n)
}

// stop ends the container as Docker does: whatever it works on is lost.
func (s *sleeper) stop() {
	s.mu.Lock()
	srv := s.srv
	s.srv, s.at, s.run = nil, "", ""
	s.mu.Unlock()
	if srv == nil {
		return
	}
	if n := s.inside.Load(); n > 0 {
		s.t.Errorf("the service was stopped with %d requests in it", n)
	}
	srv.Close()
	s.stopped.Add(1)
}

func await(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for until := time.Now().Add(10 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(until) {
			t.Fatalf("waited too long until %s", what)
		}
	}
}

func (s *sleeper) in(p phase) bool {
	s.d.mu.Lock()
	defer s.d.mu.Unlock()
	return s.d.phase == p
}

func (s *sleeper) waits(n int) bool {
	s.d.mu.Lock()
	defer s.d.mu.Unlock()
	return s.d.waiting >= n
}

func (s *sleeper) rest() {
	s.t.Helper()
	await(s.t, "the service sleeps", func() bool { return s.in(asleep) })
}

func (s *sleeper) post(c *http.Client, body string) (string, error) {
	res, err := c.Post("http://"+s.addr+"/orders", "text/plain", strings.NewReader(body))
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("status %d: %s", res.StatusCode, raw)
	}
	return string(raw), err
}

// raw sends a request as it is written and returns what comes back until the end.
func raw(t *testing.T, addr, request string) string {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	io.WriteString(c, request)
	answer, err := io.ReadAll(c)
	if err != nil {
		t.Fatal(err)
	}
	return string(answer)
}

func TestARequestToASleepingServiceIsHeldAndAnsweredUnchanged(t *testing.T) {
	t.Parallel()
	var got struct {
		uri, host, body string
		header, trailer http.Header
	}
	s := newSleeper(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got.uri, got.host, got.body, got.header, got.trailer = r.RequestURI, r.Host, string(body), r.Header.Clone(), r.Trailer.Clone()
		w.Header()["Date"], w.Header()["Content-Type"] = nil, nil
		w.Header().Set("Link", "</a.css>; rel=preload")
		w.WriteHeader(http.StatusEarlyHints)
		w.Header().Set("X-Own", "yes")
		w.Header().Set("Trailer", "X-Sum")
		w.WriteHeader(http.StatusTeapot)
		io.WriteString(w, "<html>short and stout")
		w.Header().Set("X-Sum", "42")
	})
	s.rest()
	before := s.started.Load()
	answer := raw(t, s.addr, "POST /a%2Fb/ü|x?q=1;2&%zz HTTP/1.1\r\nHost: api:9090\r\nX-Forwarded-For: 1.2.3.4\r\nX-Forwarded-Proto: https\r\nForwarded: for=1.2.3.4\r\n"+
		"X-Twice: a\r\nX-Twice: b\r\nTrailer: X-End\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n5\r\nhello\r\n0\r\nX-End: done\r\n\r\n")
	if s.started.Load() != before+1 {
		t.Errorf("the service was started %d times", s.started.Load()-before)
	}
	if got.uri != "/a%2Fb/ü|x?q=1;2&%zz" || got.host != "api:9090" || got.body != "hello" || got.trailer.Get("X-End") != "done" {
		t.Errorf("the service got %+v", got)
	}
	want := http.Header{"X-Forwarded-For": {"1.2.3.4"}, "X-Forwarded-Proto": {"https"}, "Forwarded": {"for=1.2.3.4"}, "X-Twice": {"a", "b"}}
	if !maps.EqualFunc(got.header, want, slices.Equal) {
		t.Errorf("the service got the headers %v, want %v", got.header, want)
	}
	res := bufio.NewReader(strings.NewReader(answer))
	req, _ := http.NewRequest(http.MethodPost, "/", nil)
	early, err := http.ReadResponse(res, req)
	if err != nil || early.StatusCode != http.StatusEarlyHints || early.Header.Get("Link") == "" {
		t.Fatalf("the early answer is %v, %v", early, err)
	}
	last, err := http.ReadResponse(res, req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(last.Body)
	if last.StatusCode != http.StatusTeapot || string(body) != "<html>short and stout" || last.Trailer.Get("X-Sum") != "42" {
		t.Errorf("the answer is %v with %q", last, body)
	}
	if want := (http.Header{"X-Own": {"yes"}, "Link": {"</a.css>; rel=preload"}}); !maps.EqualFunc(last.Header, want, slices.Equal) {
		t.Errorf("the answer has the headers %v, want %v", last.Header, want)
	}
}

func TestAnUploadIsNotReadWhileTheServiceSleeps(t *testing.T) {
	const size = 64 << 20
	sum := func(r io.Reader) string { h := sha256.New(); io.Copy(h, r); return fmt.Sprintf("%x", h.Sum(nil)) }
	s := newSleeper(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, sum(r.Body)) })
	s.rest()
	s.startup.Store(int64(700 * time.Millisecond))
	var sent atomic.Int64
	content := bytes.Repeat([]byte("0123456789abcdef"), size/16)
	var before, during runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	answer := make(chan string, 1)
	go func() {
		res, err := http.Post("http://"+s.addr+"/up", "application/octet-stream", io.TeeReader(bytes.NewReader(content), writerFunc(func(p []byte) (int, error) { sent.Add(int64(len(p))); return len(p), nil })))
		if err != nil {
			answer <- err.Error()
			return
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		answer <- string(raw)
	}()
	await(t, "the upload is held", func() bool { return s.waits(1) })
	time.Sleep(300 * time.Millisecond)
	if !s.in(waking) {
		t.Fatal("the service was awake too early for this test")
	}
	runtime.ReadMemStats(&during)
	if n := sent.Load(); n > size/4 {
		t.Errorf("%d bytes left the caller while the service slept", n)
	}
	if grown := int64(during.HeapAlloc) - int64(before.HeapAlloc); grown > 8<<20 {
		t.Errorf("the heap grew by %d bytes while the upload was held", grown)
	}
	if got := <-answer; got != sum(bytes.NewReader(content)) {
		t.Errorf("the service got something else: %s", got)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestManyRequestsAtOnceWakeTheServiceOnce(t *testing.T) {
	t.Parallel()
	var orders sync.Map
	s := newSleeper(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if _, again := orders.LoadOrStore(string(body), true); again {
			t.Errorf("%s arrived twice", body)
		}
		w.Write(body)
	})
	s.rest()
	before := s.started.Load()
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 200}}
	defer client.CloseIdleConnections()
	var wg sync.WaitGroup
	// macOS has room for 128 callers that the door has not accepted yet.
	for n := range 100 {
		wg.Go(func() {
			if got, err := s.post(client, strconv.Itoa(n)); err != nil || got != strconv.Itoa(n) {
				t.Errorf("request %d: %q, %v", n, got, err)
			}
		})
	}
	wg.Wait()
	if n := s.started.Load() - before; n != 1 {
		t.Errorf("the service was started %d times", n)
	}
}

func TestAKeptConnectionSurvivesTheSleep(t *testing.T) {
	t.Parallel()
	s := newSleeper(t, func(w http.ResponseWriter, r *http.Request) { io.Copy(w, r.Body) })
	dials := 0
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		dials++
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}}}
	defer client.CloseIdleConnections()
	for n := range 5 {
		s.rest()
		if got, err := s.post(client, strconv.Itoa(n)); err != nil || got != strconv.Itoa(n) {
			t.Fatalf("request %d: %q, %v", n, got, err)
		}
	}
	if dials != 1 || s.stopped.Load() < 5 {
		t.Errorf("the caller connected %d times over %d sleeps", dials, s.stopped.Load())
	}
}

// The runner ends at every point of falling asleep and of waking up, a request
// arrives, and another runner takes over.
func TestARunnerThatEndsAtAnyPointLosesNoRequest(t *testing.T) {
	t.Parallel()
	for _, point := range []string{"looking", "starting", "closed", "stopping"} {
		t.Run(point, func(t *testing.T) {
			var orders atomic.Int32
			s := newSleeper(t, func(w http.ResponseWriter, r *http.Request) { orders.Add(1); io.Copy(w, r.Body) })
			for n := range 3 {
				answer := make(chan error, 1)
				ask := func() {
					got, err := s.post(http.DefaultClient, strconv.Itoa(n))
					if err == nil && got != strconv.Itoa(n) {
						err = fmt.Errorf("got %q", got)
					}
					answer <- err
				}
				if point == "closed" || point == "stopping" {
					await(t, "the service is awake or sleeps", func() bool { return s.in(awake) || s.in(asleep) })
					s.holdRunner(point)
					if s.in(asleep) { // it has to be awake to fall asleep
						s.post(http.DefaultClient, "first")
						orders.Add(-1)
					}
					await(t, "the runner is there", s.runnerHeld)
					go ask()
				} else {
					s.rest()
					s.holdRunner(point)
					go ask()
					await(t, "the runner is there", s.runnerHeld)
				}
				await(t, "the request is held", func() bool { return s.waits(1) })
				s.nextRunner()
				select {
				case err := <-answer:
					if err != nil {
						t.Errorf("round %d: %v", n, err)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("the caller is held for ever")
				}
			}
			if orders.Load() != 3 {
				t.Errorf("the service got %d requests, want 3", orders.Load())
			}
		})
	}
}

// A new door does not know whether the run that it sees is about to end.
func TestADoorThatStartsAgainWaitsForTheRunner(t *testing.T) {
	t.Parallel()
	for _, point := range []string{"", "closed", "stopping"} {
		var orders atomic.Int32
		s := newSleeper(t, func(w http.ResponseWriter, r *http.Request) { orders.Add(1); io.Copy(w, r.Body) })
		await(t, "the service is awake", func() bool { return s.in(awake) || s.in(asleep) })
		s.holdRunner(point)
		if point != "" {
			await(t, "the runner is there", s.runnerHeld)
		}
		s.end()
		s.holdRunner("looking")
		s.open()
		answer := make(chan error, 1)
		go func() { _, err := s.post(http.DefaultClient, "x"); answer <- err }()
		await(t, "the request is held", func() bool { return s.waits(1) })
		time.Sleep(2 * doorCheckEvery)
		if orders.Load() != 0 {
			t.Errorf("at %q, a request passed a door that no runner had spoken to", point)
		}
		s.nextRunner()
		if err := <-answer; err != nil || orders.Load() != 1 {
			t.Errorf("at %q: %v, and the service got %d requests", point, err, orders.Load())
		}
	}
}

func TestRequestsWhileItFallsAsleepAllArrive(t *testing.T) {
	t.Parallel()
	var got sync.Map
	s := newSleeper(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		n, _ := got.LoadOrStore(string(body), new(atomic.Int32))
		n.(*atomic.Int32).Add(1)
		w.Write(body)
	})
	s.startup.Store(0)
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 8}}
	defer client.CloseIdleConnections()
	for round := range 40 {
		// The service is let go doorAfter after the last answer. The eight callers
		// arrive before, at and after that moment.
		time.Sleep(doorAfter - 5*time.Millisecond)
		var wg sync.WaitGroup
		for caller := range 8 {
			wg.Go(func() {
				time.Sleep(time.Duration(round%10+caller) * time.Millisecond)
				id := fmt.Sprintf("%d/%d", round, caller)
				if answer, err := s.post(client, id); err != nil || answer != id {
					t.Errorf("%s: %q, %v", id, answer, err)
				}
			})
		}
		wg.Wait()
	}
	total := 0
	got.Range(func(id, n any) bool {
		if total++; n.(*atomic.Int32).Load() != 1 {
			t.Errorf("%s arrived %d times", id, n.(*atomic.Int32).Load())
		}
		return true
	})
	if total != 320 || s.stopped.Load() == 0 {
		t.Errorf("%d requests arrived, over %d sleeps", total, s.stopped.Load())
	}
}

func TestASlowAnswerKeepsTheServiceAwake(t *testing.T) {
	t.Parallel()
	s := newSleeper(t, func(w http.ResponseWriter, r *http.Request) {
		for n := range 4 {
			fmt.Fprintf(w, "part %d\n", n)
			http.NewResponseController(w).Flush()
			time.Sleep(3 * doorAfter)
		}
	})
	res, err := http.Get("http://" + s.addr + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	began, lines := time.Now(), bufio.NewScanner(res.Body)
	for n := 0; lines.Scan(); n++ {
		if lines.Text() != fmt.Sprintf("part %d", n) {
			t.Errorf("line %d is %q", n, lines.Text())
		}
		if n == 0 && time.Since(began) > 2*doorAfter {
			t.Error("the first part waited for the others")
		}
	}
	if lines.Err() != nil || s.stopped.Load() != 0 {
		t.Errorf("%v, after %d stops", lines.Err(), s.stopped.Load())
	}
	s.rest()
}

func TestAnAnswerMayBeginBeforeTheRequestEnds(t *testing.T) {
	t.Parallel()
	s := newSleeper(t, func(w http.ResponseWriter, r *http.Request) {
		http.NewResponseController(w).EnableFullDuplex()
		in := bufio.NewReader(r.Body)
		for {
			line, err := in.ReadString('\n')
			io.WriteString(w, strings.ToUpper(line))
			http.NewResponseController(w).Flush()
			if err != nil {
				return
			}
		}
	})
	r, w := io.Pipe()
	res, err := http.Post("http://"+s.addr+"/talk", "text/plain", io.MultiReader(strings.NewReader("hello\n"), r))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	out := bufio.NewReader(res.Body)
	for _, word := range []string{"hello", "are", "you", "there"} {
		if word != "hello" {
			io.WriteString(w, word+"\n")
		}
		if line, err := out.ReadString('\n'); err != nil || line != strings.ToUpper(word)+"\n" {
			t.Fatalf("%q, %v", line, err)
		}
	}
	w.Close()
}

func TestAnUpgradedConnectionKeepsTheServiceAwake(t *testing.T) {
	t.Parallel()
	s := newSleeper(t, func(w http.ResponseWriter, r *http.Request) {
		c, buf, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer c.Close()
		io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: "+r.Header.Get("Upgrade")+"\r\nConnection: Upgrade\r\n\r\n")
		io.Copy(c, buf)
	})
	s.rest()
	c, err := net.Dial("tcp", s.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	io.WriteString(c, "GET /ws HTTP/1.1\r\nHost: api\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
	in := bufio.NewReader(c)
	if res, err := http.ReadResponse(in, nil); err != nil || res.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("%v, %v", res, err)
	}
	stops := s.stopped.Load()
	for range 3 {
		time.Sleep(3 * doorAfter)
		io.WriteString(c, "ping\n")
		if line, err := in.ReadString('\n'); err != nil || line != "ping\n" {
			t.Fatalf("%q, %v", line, err)
		}
	}
	if s.stopped.Load() != stops {
		t.Error("the service slept with an open WebSocket")
	}
	c.Close()
	s.rest()
}

func TestGRPCWorksThroughTheDoor(t *testing.T) {
	t.Parallel()
	s := newSleeper(t, func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 || r.Header.Get("Te") != "trailers" {
			t.Errorf("the service got %s with TE %q", r.Proto, r.Header.Get("Te"))
		}
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/grpc")
		w.Write(body)
		w.Header().Set(http.TrailerPrefix+"Grpc-Status", "0")
	})
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	client := &http.Client{Transport: &http.Transport{Protocols: protocols}}
	defer client.CloseIdleConnections()
	for range 3 {
		s.rest()
		var wg sync.WaitGroup
		for n := range 30 {
			wg.Go(func() {
				body := strings.Repeat(strconv.Itoa(n)+" ", 60_000) // more than one window
				req, _ := http.NewRequest(http.MethodPost, "http://"+s.addr+"/shop.Orders/Create", strings.NewReader(body))
				req.Header.Set("Te", "trailers")
				res, err := client.Do(req)
				if err != nil {
					t.Error(err)
					return
				}
				defer res.Body.Close()
				got, err := io.ReadAll(res.Body)
				if err != nil || string(got) != body || res.Trailer.Get("Grpc-Status") != "0" {
					t.Errorf("%d bytes, trailers %v, %v", len(got), res.Trailer, err)
				}
			})
		}
		wg.Wait()
	}
}

func TestAServiceThatDoesNotGetHealthyIsReported(t *testing.T) {
	t.Parallel()
	s := newSleeper(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "well") })
	s.rest()
	s.sick.Store(true)
	began := time.Now()
	_, err := s.post(http.DefaultClient, "x")
	if err == nil || !strings.Contains(err.Error(), "status 503: bento: api was asleep and did not become healthy within 1s") {
		t.Fatalf("got %v", err)
	}
	if took := time.Since(began); took < time.Second || took > 5*time.Second {
		t.Errorf("the caller waited for %s", took)
	}
	s.sick.Store(false)
	await(t, "the service answers", func() bool { got, _ := s.post(http.DefaultClient, "x"); return got == "well" })
}

func TestARequestIsNeverSentTwice(t *testing.T) {
	t.Parallel()
	var got atomic.Int32
	s := newSleeper(t, func(w http.ResponseWriter, r *http.Request) {
		if got.Add(1); r.URL.Path == "/cut" {
			c, _, _ := http.NewResponseController(w).Hijack()
			c.Close()
		}
	})
	for _, path := range []string{"/", "/cut", "/", "/cut"} {
		if res, err := http.Get("http://" + s.addr + path); err == nil {
			res.Body.Close()
		}
	}
	if got.Load() != 4 {
		t.Errorf("the service got %d requests, want 4", got.Load())
	}
	await(t, "the service has noticed the cut", func() bool { return s.inside.Load() == 0 })
}

func TestTheControlPortEndsNoRunThatIsInUse(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	s := newSleeper(t, func(w http.ResponseWriter, r *http.Request) { <-release })
	answer := make(chan error, 1)
	go func() { _, err := s.post(http.DefaultClient, ""); answer <- err }()
	await(t, "the request is inside", func() bool { return s.inside.Load() == 1 })
	time.Sleep(2 * doorAfter)
	for _, run := range []string{"", "another", "run 1"} {
		if s.d.giveBack(run) {
			t.Errorf("the door gave %q back while a request was inside", run)
		}
	}
	close(release)
	if err := <-answer; err != nil {
		t.Error(err)
	}
}

// Those who waited must not run the service over: it may have room for a few
// connections only, and it is slowest right after its start.
func TestThoseWhoWaitedGoInAFewAtATime(t *testing.T) {
	t.Parallel()
	var now, most atomic.Int32
	s := newSleeper(t, func(w http.ResponseWriter, r *http.Request) {
		if n := now.Add(1); n > most.Load() {
			most.Store(n)
		}
		time.Sleep(5 * time.Millisecond)
		now.Add(-1)
	})
	s.rest()
	var wg sync.WaitGroup
	for range 60 {
		wg.Go(func() {
			if _, err := s.post(http.DefaultClient, ""); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := most.Load(); n > 2*doorTurns {
		t.Errorf("%d went in together", n)
	}
}
