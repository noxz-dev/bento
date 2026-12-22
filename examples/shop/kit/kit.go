// Package kit is the shop's own small Go library. In a real company it would be
// a module in the internal proxy; here every example repository is built beside it.
package kit

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

// Main sets up logging, runs fn until a signal ends its context, and turns an
// error into exit code 1.
func Main(name, version string, fn func(ctx context.Context) error) {
	level := slog.LevelInfo
	if os.Getenv("LOG_LEVEL") != "" {
		_ = level.UnmarshalText([]byte(os.Getenv("LOG_LEVEL")))
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: level})).With("service", name))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	slog.Info("starting", "version", version)
	if err := fn(ctx); err != nil {
		slog.Error("stopped", "error", err)
		os.Exit(1)
	}
}

// Env returns a required variable. Without it the process ends, because a
// service with half a configuration is harder to debug than none.
func Env(name string) string {
	v := os.Getenv(name)
	if v == "" {
		slog.Error("a required variable is missing", "name", name)
		os.Exit(1)
	}
	return v
}

func EnvOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

// Retry repeats fn until it works. Databases may start after the services.
func Retry(ctx context.Context, what string, fn func(ctx context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for {
		attempt, stop := context.WithTimeout(ctx, 5*time.Second)
		err := fn(attempt)
		stop()
		if err == nil {
			slog.Info("connected", "to", what)
			return nil
		}
		slog.Warn("not reachable yet", "what", what, "error", err)
		select {
		case <-ctx.Done():
			return errors.Join(errors.New("gave up waiting for "+what), err)
		case <-time.After(time.Second):
		}
	}
}

// Serve answers on port 8080, or PORT, until ctx ends or a value arrives on broken.
func Serve(ctx context.Context, h http.Handler, broken <-chan error) error {
	srv := &http.Server{Addr: ":" + EnvOr("PORT", "8080"), Handler: logged(h), ReadHeaderTimeout: 10 * time.Second}
	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	slog.Info("listening", "address", srv.Addr)
	var err error
	select {
	case err = <-failed:
		return err
	case err = <-broken:
	case <-ctx.Done():
	}
	grace, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return errors.Join(err, srv.Shutdown(grace))
}

func logged(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			h.ServeHTTP(w, r)
			return
		}
		start, rec := time.Now(), &recorder{ResponseWriter: w, status: http.StatusOK}
		h.ServeHTTP(rec, r)
		slog.Info("request", "method", r.Method, "path", r.URL.Path, "status", rec.status, "ms", time.Since(start).Milliseconds())
	})
}

type recorder struct {
	http.ResponseWriter
	status int
}

func (r *recorder) WriteHeader(code int) { r.status = code; r.ResponseWriter.WriteHeader(code) }

func JSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func Fail(w http.ResponseWriter, status int, message string) {
	JSON(w, status, map[string]string{"error": message})
}

// Healthy answers GET /healthz. Connections are made before Serve is called, so
// a process that answers is ready.
func Healthy(w http.ResponseWriter, _ *http.Request) {
	JSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// Version answers GET /version with the content of the repository's VERSION file.
func Version(service, version string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		JSON(w, http.StatusOK, map[string]string{"service": service, "version": strings.TrimSpace(version)})
	}
}
