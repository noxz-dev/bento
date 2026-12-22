package main

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type order struct {
	ID        string    `json:"id" db:"id"`
	Customer  string    `json:"customer" db:"customer"`
	Product   string    `json:"product" db:"product"`
	Quantity  int       `json:"quantity" db:"quantity"`
	Cents     int       `json:"cents" db:"cents"`
	Status    string    `json:"status" db:"status"`
	GiftWrap  bool      `json:"gift_wrap" db:"gift_wrap"`
	CreatedAt time.Time `json:"created_at" db:"created_at"`
}

// option is an extra a customer can choose. The page draws one checkbox for
// each and sends it back as a true field of the order.
type option struct {
	Field string `json:"field"`
	Label string `json:"label"`
	Cents int    `json:"cents"`
}

const giftWrapCents = 250

var options = []option{{Field: "gift_wrap", Label: "Gift wrapping", Cents: giftWrapCents}}

// line is one position of the receipt.
type line struct {
	Label string `json:"label"`
	Cents int    `json:"cents"`
}

// extras are the receipt lines beside the product.
func (o order) extras() []line {
	if o.GiftWrap {
		return []line{{"Gift wrapping", giftWrapCents}}
	}
	return nil
}

const orderColumns = "id::text, customer, product, quantity, cents, status, gift_wrap, created_at"

func insertOrder(ctx context.Context, db *pgxpool.Pool, o order) (order, error) {
	rows, _ := db.Query(ctx, `INSERT INTO orders (customer, product, quantity, cents, status, gift_wrap, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING `+orderColumns,
		o.Customer, o.Product, o.Quantity, o.Cents, o.Status, o.GiftWrap, o.CreatedAt)
	return pgx.CollectExactlyOneRow(rows, pgx.RowToStructByName[order])
}

func findOrders(ctx context.Context, db *pgxpool.Pool, where string, args ...any) ([]order, error) {
	rows, _ := db.Query(ctx, "SELECT "+orderColumns+" FROM orders WHERE "+where, args...)
	return pgx.CollectRows(rows, pgx.RowToStructByName[order])
}
