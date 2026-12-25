package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

const (
	ordersQueue = "orders"      // to the worker
	doneQueue   = "orders-done" // back from it
)

// job is what the worker gets. It needs nothing else to do its work.
type job struct {
	ID       string `json:"id"`
	Customer string `json:"customer"`
	Lines    []line `json:"lines"`
}

type queue struct {
	conn *amqp.Connection
	pub  *amqp.Channel
}

func openQueue(url string) (*queue, error) {
	conn, err := amqp.Dial(url)
	if err != nil {
		return nil, err
	}
	pub, err := conn.Channel()
	if err == nil {
		err = pub.Confirm(false)
	}
	for _, name := range []string{ordersQueue, doneQueue} {
		if err == nil {
			_, err = pub.QueueDeclare(name, true, false, false, false, nil)
		}
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	return &queue{conn, pub}, nil
}

func (q *queue) close() { q.conn.Close() }

// publish returns when the broker has the message.
func (q *queue) publish(ctx context.Context, j job) error {
	body, err := json.Marshal(j)
	if err != nil {
		return err
	}
	c, err := q.pub.PublishWithDeferredConfirmWithContext(ctx, "", ordersQueue, true, false,
		amqp.Publishing{ContentType: "application/json", DeliveryMode: amqp.Persistent, Body: body})
	if err != nil {
		return err
	}
	if ok, err := c.WaitContext(ctx); err != nil || !ok {
		return errors.Join(err, errors.New("the broker did not take the order"))
	}
	return nil
}

// consumeDone runs until the connection breaks. The process ends then and is
// started again, which is simpler than repairing channels.
func (q *queue) consumeDone(ctx context.Context, done func(context.Context, string) error) error {
	ch, err := q.conn.Channel()
	if err != nil {
		return err
	}
	msgs, err := ch.ConsumeWithContext(ctx, doneQueue, "", false, false, false, false, nil)
	if err != nil {
		return err
	}
	for m := range msgs {
		if err := done(ctx, string(m.Body)); err != nil {
			slog.Error("order not marked as processed", "order", string(m.Body), "error", err)
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
			_ = m.Nack(false, true)
			continue
		}
		_ = m.Ack(false)
	}
	if ctx.Err() != nil {
		return nil
	}
	return errors.New("the connection to RabbitMQ was lost")
}
