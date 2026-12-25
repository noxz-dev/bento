// Command api takes orders. It stores them in PostgreSQL, hands them to the
// worker over RabbitMQ, and learns the same way when they are done.
package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"shop.example/kit"
)

//go:embed VERSION
var version string

type server struct {
	db     *pgxpool.Pool
	queue  *queue
	auth   *kit.Verifier
	worker string
}

func main() {
	kit.Main("api", version, run)
}

func run(ctx context.Context) error {
	s := &server{worker: kit.Env("WORKER_URL"), auth: &kit.Verifier{URL: kit.Env("AUTH_URL") + "/.well-known/jwks.json"}}
	databaseURL, amqpURL := kit.Env("DATABASE_URL"), kit.Env("AMQP_URL")
	var err error
	if s.db, err = pgxpool.New(ctx, databaseURL); err != nil {
		return err
	}
	defer s.db.Close()
	if err := kit.Retry(ctx, "PostgreSQL", s.db.Ping); err != nil {
		return err
	}
	if err := kit.Retry(ctx, "RabbitMQ", func(context.Context) (err error) { s.queue, err = openQueue(amqpURL); return err }); err != nil {
		return err
	}
	defer s.queue.close()
	broken := make(chan error, 1)
	go func() { broken <- s.queue.consumeDone(ctx, s.done) }()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", kit.Healthy)
	mux.HandleFunc("GET /version", kit.Version("api", version))
	mux.HandleFunc("GET /me", s.signedIn(func(w http.ResponseWriter, _ *http.Request, c kit.Claims) { kit.JSON(w, http.StatusOK, c) }))
	mux.HandleFunc("GET /products", s.signedIn(s.products))
	mux.HandleFunc("GET /options", s.signedIn(func(w http.ResponseWriter, _ *http.Request, _ kit.Claims) { kit.JSON(w, http.StatusOK, options) }))
	mux.HandleFunc("GET /orders", s.signedIn(s.listOrders))
	mux.HandleFunc("POST /orders", s.signedIn(s.placeOrder))
	mux.HandleFunc("GET /orders/{id}", s.signedIn(s.order))
	mux.HandleFunc("GET /orders/{id}/receipt", s.signedIn(s.fromWorker("/receipts/")))
	mux.HandleFunc("GET /orders/{id}/events", s.signedIn(s.fromWorker("/events/")))
	return kit.Serve(ctx, mux, broken)
}

// signedIn accepts only internal tokens. The gateway puts them on every request
// it passes on, so a request around the gateway gets nothing.
func (s *server) signedIn(next func(http.ResponseWriter, *http.Request, kit.Claims)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, err := s.auth.Verify(r.Context(), r.Header.Get("X-Internal-Token"))
		if err != nil {
			slog.Warn("request refused", "path", r.URL.Path, "error", err)
			if errors.Is(err, kit.ErrNoKeys) {
				kit.Fail(w, http.StatusServiceUnavailable, "the sign-in cannot be checked now")
				return
			}
			kit.Fail(w, http.StatusUnauthorized, "no valid internal token")
			return
		}
		next(w, r, c)
	}
}

func (s *server) products(w http.ResponseWriter, r *http.Request, _ kit.Claims) {
	type product struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		Cents int    `json:"cents"`
	}
	rows, _ := s.db.Query(r.Context(), "SELECT id, name, cents FROM products ORDER BY name")
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[product])
	answer(w, list, err)
}

func (s *server) listOrders(w http.ResponseWriter, r *http.Request, c kit.Claims) {
	list, err := findOrders(r.Context(), s.db, "customer = $1 ORDER BY created_at DESC LIMIT 20", c.Email)
	answer(w, list, err)
}

func (s *server) order(w http.ResponseWriter, r *http.Request, c kit.Claims) {
	if o, ok := s.find(w, r, c); ok {
		kit.JSON(w, http.StatusOK, o)
	}
}

// find reads the order in the path. Without one it has answered the request.
func (s *server) find(w http.ResponseWriter, r *http.Request, c kit.Claims) (order, bool) {
	list, err := findOrders(r.Context(), s.db, "id::text = $1 AND customer = $2", r.PathValue("id"), c.Email)
	if err != nil {
		answer(w, nil, err)
		return order{}, false
	}
	if len(list) == 0 {
		kit.Fail(w, http.StatusNotFound, "no such order")
		return order{}, false
	}
	return list[0], true
}

func (s *server) placeOrder(w http.ResponseWriter, r *http.Request, c kit.Claims) {
	var o order
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&o); err != nil || o.Quantity < 1 || o.Quantity > 100 {
		kit.Fail(w, http.StatusBadRequest, "want a product and a quantity from 1 to 100")
		return
	}
	var name string
	var cents int
	err := s.db.QueryRow(r.Context(), "SELECT name, cents FROM products WHERE id = $1", o.Product).Scan(&name, &cents)
	if errors.Is(err, pgx.ErrNoRows) {
		kit.Fail(w, http.StatusBadRequest, "no such product")
		return
	}
	if err != nil {
		answer(w, nil, err)
		return
	}
	o.Customer, o.Cents, o.Status, o.CreatedAt = c.Email, 0, "pending", time.Now().UTC()
	lines := append([]line{{name, cents * o.Quantity}}, o.extras()...)
	for _, l := range lines {
		o.Cents += l.Cents
	}
	if o, err = insertOrder(r.Context(), s.db, o); err != nil {
		answer(w, nil, err)
		return
	}
	// The order is stored, so it goes on when the customer leaves.
	ctx := context.WithoutCancel(r.Context())
	sending, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := s.queue.publish(sending, job{ID: o.ID, Customer: o.Customer, Lines: lines}); err != nil {
		answer(w, nil, errors.Join(err, s.failed(ctx, o.ID)))
		return
	}
	slog.Info("order placed", "order", o.ID, "cents", o.Cents)
	kit.JSON(w, http.StatusCreated, o)
}

func (s *server) done(ctx context.Context, id string) error {
	_, err := s.db.Exec(ctx, "UPDATE orders SET status = 'processed' WHERE id = $1", id)
	return err
}

// failed ends an order that did not reach the worker. If it did after all, done
// comes first or corrects the status.
func (s *server) failed(ctx context.Context, id string) error {
	_, err := s.db.Exec(ctx, "UPDATE orders SET status = 'failed' WHERE id = $1 AND status = 'pending'", id)
	return err
}

// fromWorker answers with what the worker wrote to its own stores.
func (s *server) fromWorker(path string) func(http.ResponseWriter, *http.Request, kit.Claims) {
	return func(w http.ResponseWriter, r *http.Request, c kit.Claims) {
		o, ok := s.find(w, r, c)
		if !ok {
			return
		}
		var out json.RawMessage
		err := kit.GetJSON(r.Context(), s.worker+path+o.ID, &out)
		if status, ok := errors.AsType[*kit.StatusError](err); ok && status.Status == http.StatusNotFound {
			kit.Fail(w, http.StatusNotFound, "not processed yet")
			return
		}
		answer(w, out, err)
	}
}

func answer(w http.ResponseWriter, v any, err error) {
	if err != nil {
		slog.Error("request failed", "error", err)
		kit.Fail(w, http.StatusInternalServerError, "the shop cannot do this now")
		return
	}
	kit.JSON(w, http.StatusOK, v)
}
