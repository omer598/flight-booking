// Package postgres keeps the payment provider's charges in a PostgreSQL
// database, where every worker sees them and no crash loses them.
package postgres

import (
	"context"
	_ "embed"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"flight-booking/internal/errs"
)

//go:embed schema.sql
var schema string

// setupLock is held while the table is created, since even IF NOT EXISTS fails
// when several workers start together.
const setupLock = 7_315_964

type Ledger struct {
	pool *pgxpool.Pool
}

// Open connects to the database and creates the table if it is missing.
func Open(ctx context.Context, url string) (*Ledger, error) {
	// The errors here never show the URL, which may hold a password.
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, errs.Wrapf(err, "connect")
	}

	if err := setUp(ctx, pool); err != nil {
		pool.Close()
		address := pool.Config().ConnConfig

		return nil, errs.Wrapf(err, "host=%s database=%s", address.Host, address.Database)
	}

	return &Ledger{pool: pool}, nil
}

func (this *Ledger) Close() { this.pool.Close() }

func setUp(ctx context.Context, pool *pgxpool.Pool) error {
	createTables := func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", setupLock); err != nil {
			return errs.Wrapf(err, "lock=%d", setupLock)
		}

		_, err := tx.Exec(ctx, schema)

		return errs.Wrapf(err, "schema.sql")
	}
	err := pgx.BeginFunc(ctx, pool, createTables)

	return err
}

// Charge takes the money. The order ID is the idempotency key, so repeating a
// charge for the same order does nothing, even after a refund.
func (this *Ledger) Charge(ctx context.Context, orderID string, cents int64) error {
	// If another worker is charging the same order, this waits for its outcome.
	result, err := this.pool.Exec(ctx,
		"INSERT INTO charges (order_id, cents) VALUES ($1, $2) ON CONFLICT (order_id) DO NOTHING", orderID, cents)
	if err != nil {
		return errs.Wrapf(err, "order=%s cents=%d", orderID, cents)
	}

	if result.RowsAffected() == 1 {
		return nil
	}

	var made int64
	if err := this.pool.QueryRow(ctx, "SELECT cents FROM charges WHERE order_id = $1", orderID).Scan(&made); err != nil {
		return errs.Wrapf(err, "order=%s cents=%d", orderID, cents)
	}

	if made != cents {
		differentPrice := fmt.Errorf("already charged %d cents", made)

		return errs.Wrapf(differentPrice, "order=%s cents=%d", orderID, cents)
	}

	return nil
}

// Refund gives the money back. Repeating it does nothing.
func (this *Ledger) Refund(ctx context.Context, orderID string) error {
	_, err := this.pool.Exec(ctx,
		"UPDATE charges SET refunded_at = now() WHERE order_id = $1 AND refunded_at IS NULL", orderID)

	return errs.Wrapf(err, "order=%s", orderID)
}
