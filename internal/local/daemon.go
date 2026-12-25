package local

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"bento/internal/api"
	"bento/internal/api/wire"
	"bento/internal/auth"
	"bento/internal/core"
	"bento/internal/runner"
)

const (
	lockFile   = "daemon.lock"
	addrFile   = "daemon.addr" // where the socket is
	portFile   = "port"        // the usual one
	logFile    = "daemon.log"
	maxLog     = 5 << 20
	maxSpec    = 64 << 20
	socketName = "daemon.sock"
	// A path in a Unix socket address has 104 bytes on macOS, with the final zero.
	maxSocket = 100
	idle      = 30 * time.Second // without any environment, for the first one to arrive
)

// status is what the process says about itself.
type status struct {
	Build string `json:"build"`
	Port  int    `json:"port"`
	Usual int    `json:"usual_port"` // the one that addresses had the first time
}

// buildID tells one build of the program from another.
func buildID() string {
	path, err := os.Executable()
	if err != nil {
		return ""
	}
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	return hash(strconv.FormatInt(info.Size(), 10), info.ModTime().UTC().Format(time.RFC3339Nano))[:16]
}

// daemon is the background process. It ends when the last environment is gone.
func daemon(ctx context.Context, h home, docker runner.Docker) error {
	release, err := h.lock(ctx, lockFile, false)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil // another one runs already, which is what was wanted
	}
	if err != nil {
		return err
	}
	defer release()
	log := slog.New(slog.NewTextHandler(newLogFile(os.Stderr, h.file(logFile), maxLog), nil))
	slog.SetDefault(log)
	build := buildID() // of the file as it is now; it may be replaced later
	s, err := h.settings()
	if err != nil {
		return err
	}
	own, err := h.ownSecrets()
	if err != nil {
		return err
	}
	defer own.Close()

	web, usual, err := h.listen(s)
	if err != nil {
		return err
	}
	defer web.Close()
	port := web.Addr().(*net.TCPAddr).Port
	socket, err := h.socket()
	if err != nil {
		return err
	}
	unix, err := net.Listen("unix", socket)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", socket, err)
	}
	defer h.dropSocket(socket)
	defer unix.Close()
	if err := errors.Join(os.Chmod(socket, 0o600), write(h.file(addrFile), []byte(socket))); err != nil {
		return err
	}

	ctx, end := context.WithCancel(ctx)
	defer end()
	f := &fleet{home: h, settings: s, port: port, person: person(), docker: docker, own: own.src, log: log, life: ctx, engines: map[string]*engine{}, empty: end}
	f.changing.Lock() // until everything from before is there
	opened := make(chan struct{})
	go func() {
		defer close(opened)
		defer f.changing.Unlock()
		if err := f.open(ctx); err != nil && ctx.Err() == nil {
			log.Error("read the environments", "error", err)
		}
	}()

	mux := http.NewServeMux()
	mux.Handle(api.Base+"/", api.New(api.Deps{Ops: f, Fixed: &f.person, Log: log}))
	mux.HandleFunc("GET /local/status", func(w http.ResponseWriter, r *http.Request) {
		wire.WriteJSON(w, http.StatusOK, status{Build: build, Port: port, Usual: usual})
	})
	mux.HandleFunc("GET /local/docker", func(w http.ResponseWriter, r *http.Request) {
		at, err := endpointOf(r.Context(), docker)
		if err != nil {
			log.Warn("Docker does not say which one it is", "error", err)
		}
		wire.WriteJSON(w, http.StatusOK, at)
	})
	mux.HandleFunc("POST /local/stop", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
		end()
	})
	mux.HandleFunc("PUT /local/environments/{name}", func(w http.ResponseWriter, r *http.Request) {
		var spec Spec
		err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSpec)).Decode(&spec)
		if err != nil {
			err = core.Wrap(core.ReasonInvalidRequest, err, "the description cannot be read")
		} else if err = core.ValidateEnvName(spec.Name); err == nil && spec.Name != r.PathValue("name") {
			err = core.Errorf(core.ReasonInvalidRequest, "the description is of %s", spec.Name)
		}
		var res core.ChangeResult
		if err == nil {
			// The work belongs to the environment, also when the command is interrupted.
			res, err = f.put(context.WithoutCancel(r.Context()), spec)
		}
		if err != nil {
			if _, known := errors.AsType[*core.Error](err); !known {
				// The API hides such texts from strangers. Here only this person asks.
				err = core.Errorf(core.ReasonInternal, "%s", err)
			}
			wire.WriteError(w, err)
			return
		}
		wire.WriteJSON(w, http.StatusOK, res)
	})

	requests, endRequests := context.WithCancel(context.WithoutCancel(ctx))
	defer endRequests()
	serverOf := func(handler http.Handler) *http.Server {
		return &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second,
			BaseContext: func(net.Listener) context.Context { return requests }, ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelDebug)}
	}
	ready := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-opened:
				next.ServeHTTP(w, r)
			case <-r.Context().Done():
				wire.WriteError(w, core.Errorf(core.ReasonInternal, "Bento stops on this machine"))
			}
		})
	}
	control, sites := serverOf(ready(mux)), serverOf(ready(http.HandlerFunc(f.site)))
	var wg sync.WaitGroup
	serveOn := func(s *http.Server, l net.Listener) {
		wg.Go(func() {
			if err := s.Serve(l); !errors.Is(err, http.ErrServerClosed) {
				log.Error("a listener ended", "address", l.Addr().String(), "error", err)
				end()
			}
		})
	}
	serveOn(control, unix)
	serveOn(sites, web)
	// Some programs try the IPv6 address of localhost only.
	if six, err := net.Listen("tcp6", net.JoinHostPort("::1", strconv.Itoa(port))); err == nil {
		serveOn(sites, six)
	} else if errors.Is(err, syscall.EADDRINUSE) {
		log.Warn("another program has the port on ::1; programs that try IPv6 first reach that one", "port", port)
	}
	log.Info("local environments are served", "port", port, "socket", socket, "pid", os.Getpid())

	wg.Go(func() {
		select {
		case <-ctx.Done():
		case <-time.After(idle):
			f.changing.Lock()
			defer f.changing.Unlock()
			if len(f.all()) == 0 {
				end()
			}
		}
	})
	<-ctx.Done()
	// No new command may count on this process, but the answers on their way go out.
	os.Remove(h.file(addrFile))
	closing, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	if control.Shutdown(closing) != nil {
		control.Close()
	}
	endRequests()
	sites.Close()
	for _, e := range f.all() {
		<-e.ended
	}
	wg.Wait()
	log.Info("the background process ends")
	return nil
}

// site hands a request to the environment its host name belongs to. Nothing else
// is served on the TCP port, least of all the API.
func (f *fleet) site(w http.ResponseWriter, r *http.Request) {
	host := auth.Hostname(r)
	for _, e := range f.all() {
		if e.serves(host) {
			e.system.Proxy.ServeHTTP(w, r)
			return
		}
	}
	http.Error(w, "Bento runs no local environment with the address "+strconv.Quote(host)+". bento local ls lists the addresses.", http.StatusNotFound)
}

// person is who the environments belong to.
func person() core.Identity {
	id := core.Identity{Kind: core.IdentityUser, ID: "local", Admin: true}
	if u, err := user.Current(); err == nil && u.Username != "" {
		id.ID, id.Name = strings.ToLower(u.Username), u.Name
	}
	return id
}

// listen opens the port of all local environments. It stays the same from one
// start to the next, because addresses with it are in the environments' settings
// and in lists of sign-in services. While another program has it, a different one
// is used, and usual stays what it was.
func (h home) listen(s settings) (l net.Listener, usual int, err error) {
	on := func(port int) (net.Listener, error) {
		return net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	}
	if s.Port != 0 {
		l, err := on(s.Port)
		if err != nil {
			return nil, 0, fmt.Errorf("port %d from %s cannot be used: %w", s.Port, h.file("config.yaml"), err)
		}
		return l, s.Port, nil
	}
	if raw, err := os.ReadFile(h.file(portFile)); err == nil {
		usual, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
	}
	for _, port := range []int{cmp.Or(usual, defaultPort), defaultPort, 0} {
		if l, err = on(port); err != nil {
			continue
		}
		got := l.Addr().(*net.TCPAddr).Port
		if usual != 0 {
			return l, usual, nil
		}
		return l, got, write(h.file(portFile), []byte(strconv.Itoa(got)))
	}
	return nil, 0, fmt.Errorf("listen on 127.0.0.1: %w", err)
}

// socket returns the path for the socket, in a directory only this person can
// enter. Whoever has the lock removes what a crash left there.
func (h home) socket() (string, error) {
	path := h.file(socketName)
	if len(path) > maxSocket {
		dir := filepath.Join("/tmp", fmt.Sprintf("bento-%d-%s", os.Getuid(), hash(string(h))[:8]))
		if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return "", err
		}
		if err := ownDir(dir); err != nil {
			return "", err
		}
		path = filepath.Join(dir, socketName)
	}
	if err := os.Chmod(string(h), 0o700); err != nil {
		return "", err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	return path, nil
}

func (h home) dropSocket(path string) {
	os.Remove(path)
	if dir := filepath.Dir(path); dir != string(h) {
		os.Remove(dir)
	}
}

// logFileWriter keeps the log from growing without end. The process that starts
// this one opens the file for appending, so it can be emptied while it is open.
type logFileWriter struct {
	out  io.Writer
	path string
	size int64
	most int64
}

func newLogFile(out io.Writer, path string, most int64) *logFileWriter {
	w := &logFileWriter{out: out, path: path, most: most}
	if info, err := os.Stat(path); err == nil {
		w.size = info.Size()
	}
	return w
}

// Write is called by a log handler, one record after another.
func (w *logFileWriter) Write(p []byte) (int, error) {
	if w.size > w.most {
		if raw, err := os.ReadFile(w.path); err == nil && write(w.path+".1", raw) == nil && os.Truncate(w.path, 0) == nil {
			w.size = 0
		}
	}
	n, err := w.out.Write(p)
	w.size += int64(n)
	return n, err
}

// lastWords is the end of the log, for a process that did not start.
func (h home) lastWords() string {
	f, err := os.Open(h.file(logFile))
	if err != nil {
		return ""
	}
	defer f.Close()
	var last string
	for lines := bufio.NewScanner(f); lines.Scan(); {
		if t := strings.TrimSpace(lines.Text()); t != "" {
			last = t
		}
	}
	return last
}
