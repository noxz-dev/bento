// Command worker processes orders. For each one it writes a receipt to MongoDB
// and an event to ClickHouse, then reports back over RabbitMQ.
package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	amqp "github.com/rabbitmq/amqp091-go"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"shop.example/kit"
)

//go:embed VERSION
var version string

const (
	ordersQueue = "orders"      // from the api
	doneQueue   = "orders-done" // back to it
)

type line struct {
	Label string `json:"label" bson:"label"`
	Cents int64  `json:"cents" bson:"cents"`
}

type job struct {
	ID       string `json:"id"`
	Customer string `json:"customer"`
	Lines    []line `json:"lines"`
}

type receipt struct {
	ID       string    `json:"id" bson:"_id"`
	Customer string    `json:"customer" bson:"customer"`
	Lines    []line    `json:"lines" bson:"lines"`
	Cents    int64     `json:"cents" bson:"cents"`
	Worker   string    `json:"worker" bson:"worker"` // version that wrote it
	At       time.Time `json:"at" bson:"at"`
}

type event struct {
	Name  string    `json:"event" ch:"name"`
	Cents int64     `json:"cents" ch:"cents"`
	At    time.Time `json:"at" ch:"at"`
}

type worker struct {
	receipts *mongo.Collection
	events   driver.Conn
	rabbit   *amqp.Connection
}

func main() {
	version = strings.TrimSpace(version)
	kit.Main("worker", version, run)
}

func run(ctx context.Context) error {
	w := &worker{}
	mongoURL := kit.Env("MONGODB_URL")
	database, err := databaseOf(mongoURL)
	if err != nil {
		return err
	}
	client, err := mongo.Connect(options.Client().ApplyURI(mongoURL))
	if err != nil {
		return err
	}
	defer client.Disconnect(context.WithoutCancel(ctx))
	if err := kit.Retry(ctx, "MongoDB", func(ctx context.Context) error { return client.Ping(ctx, nil) }); err != nil {
		return err
	}
	w.receipts = client.Database(database).Collection("receipts")

	opts, err := clickhouse.ParseDSN(kit.Env("CLICKHOUSE_URL"))
	if err != nil {
		return err
	}
	if w.events, err = clickhouse.Open(opts); err != nil {
		return err
	}
	defer w.events.Close()
	if err := kit.Retry(ctx, "ClickHouse", w.events.Ping); err != nil {
		return err
	}
	amqpURL := kit.Env("AMQP_URL")
	if err := kit.Retry(ctx, "RabbitMQ", func(context.Context) (err error) { w.rabbit, err = amqp.Dial(amqpURL); return err }); err != nil {
		return err
	}
	defer w.rabbit.Close()
	broken := make(chan error, 1)
	go func() { broken <- w.consume(ctx) }()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", kit.Healthy)
	mux.HandleFunc("GET /version", kit.Version("worker", version))
	mux.HandleFunc("GET /receipts/{id}", w.receipt)
	mux.HandleFunc("GET /events/{id}", w.eventsOf)
	return kit.Serve(ctx, mux, broken)
}

func databaseOf(url string) (string, error) {
	_, rest, _ := strings.Cut(url, "://")
	_, rest, _ = strings.Cut(rest, "/")
	name, _, _ := strings.Cut(rest, "?")
	if name == "" {
		return "", errors.New("MONGODB_URL names no database")
	}
	return name, nil
}

func (w *worker) consume(ctx context.Context) error {
	ch, err := w.rabbit.Channel()
	if err != nil {
		return err
	}
	for _, name := range []string{ordersQueue, doneQueue} {
		if _, err := ch.QueueDeclare(name, true, false, false, false, nil); err != nil {
			return err
		}
	}
	if err := ch.Qos(1, 0, false); err != nil {
		return err
	}
	msgs, err := ch.ConsumeWithContext(ctx, ordersQueue, "", false, false, false, false, nil)
	if err != nil {
		return err
	}
	for m := range msgs {
		var j job
		if err := json.Unmarshal(m.Body, &j); err != nil {
			slog.Error("message dropped, it is not an order", "error", err)
			_ = m.Reject(false)
			continue
		}
		err := w.process(ctx, j)
		if err == nil {
			err = ch.PublishWithContext(ctx, "", doneQueue, false, false,
				amqp.Publishing{ContentType: "text/plain", DeliveryMode: amqp.Persistent, Body: []byte(j.ID)})
		}
		if err != nil {
			slog.Error("order not processed, trying again", "order", j.ID, "error", err)
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
			_ = m.Nack(false, true)
			continue
		}
		slog.Info("order processed", "order", j.ID)
		_ = m.Ack(false)
	}
	if ctx.Err() != nil {
		return nil
	}
	return errors.New("the connection to RabbitMQ was lost")
}

// process may run twice for one order, because a message comes back when its
// acknowledgement is lost.
func (w *worker) process(ctx context.Context, j job) error {
	r := receipt{ID: j.ID, Customer: j.Customer, Lines: j.Lines, Worker: version, At: time.Now().UTC().Truncate(time.Millisecond)}
	for _, l := range j.Lines {
		r.Cents += l.Cents
	}
	if _, err := w.receipts.ReplaceOne(ctx, bson.M{"_id": r.ID}, r, options.Replace().SetUpsert(true)); err != nil {
		return err
	}
	if seen, err := w.find(ctx, j.ID); err != nil || len(seen) > 0 {
		return err
	}
	return w.events.Exec(ctx, "INSERT INTO order_events (order_id, name, customer, cents, at) VALUES (?, 'processed', ?, ?, ?)", j.ID, j.Customer, r.Cents, r.At)
}

func (w *worker) find(ctx context.Context, id string) ([]event, error) {
	list := []event{}
	err := w.events.Select(ctx, &list, "SELECT name, cents, at FROM order_events WHERE order_id = ? ORDER BY at", id)
	return list, err
}

func (w *worker) receipt(rw http.ResponseWriter, r *http.Request) {
	var out receipt
	err := w.receipts.FindOne(r.Context(), bson.M{"_id": r.PathValue("id")}).Decode(&out)
	switch {
	case errors.Is(err, mongo.ErrNoDocuments):
		kit.Fail(rw, http.StatusNotFound, "no receipt")
	case err != nil:
		slog.Error("receipt not read", "error", err)
		kit.Fail(rw, http.StatusInternalServerError, "MongoDB did not answer")
	default:
		kit.JSON(rw, http.StatusOK, out)
	}
}

func (w *worker) eventsOf(rw http.ResponseWriter, r *http.Request) {
	list, err := w.find(r.Context(), r.PathValue("id"))
	if err != nil {
		slog.Error("events not read", "error", err)
		kit.Fail(rw, http.StatusInternalServerError, "ClickHouse did not answer")
		return
	}
	kit.JSON(rw, http.StatusOK, list)
}
