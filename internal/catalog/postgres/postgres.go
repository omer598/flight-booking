// Package postgres keeps the flight catalog in a PostgreSQL database.
package postgres

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"flight-booking/internal/catalog"
	"flight-booking/internal/errs"
)

//go:embed schema.sql
var schema string

// setupLock is held while the tables are created, so that servers which start
// together do not all try.
const setupLock = 7_315_963

type Catalog struct {
	pool *pgxpool.Pool
}

// Open connects to the database. In a new database it creates the tables and
// fills them with the given flights; an existing catalog is left as it is.
func Open(ctx context.Context, url string, initial []catalog.Flight) (*Catalog, error) {
	// The errors here never show the URL, which may hold a password.
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, errs.Wrapf(err, "initial=%d", len(initial))
	}

	if err := setUp(ctx, pool, initial); err != nil {
		pool.Close()
		address := pool.Config().ConnConfig

		return nil, errs.Wrapf(err, "host=%s database=%s", address.Host, address.Database)
	}

	return &Catalog{pool: pool}, nil
}

func (this *Catalog) Close() { this.pool.Close() }

func setUp(ctx context.Context, pool *pgxpool.Pool, initial []catalog.Flight) error {
	createTables := func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", setupLock); err != nil {
			return errs.Wrapf(err, "lock=%d", setupLock)
		}

		var exists bool
		if err := tx.QueryRow(ctx, "SELECT to_regclass('flights') IS NOT NULL").Scan(&exists); err != nil {
			return errs.Wrapf(err, "table=flights")
		}

		if exists {
			return nil
		}

		if _, err := tx.Exec(ctx, schema); err != nil {
			return errs.Wrapf(err, "schema.sql")
		}

		for _, flight := range initial {
			if err := insert(ctx, tx, flight); err != nil {
				return errs.Wrapf(err, "flight=%s", flight.ID)
			}
		}

		return nil
	}
	err := pgx.BeginFunc(ctx, pool, createTables)

	return err
}

func insert(ctx context.Context, tx pgx.Tx, flight catalog.Flight) error {
	batch := &pgx.Batch{}
	batch.Queue("INSERT INTO flights (id, number, origin, destination, departure) VALUES ($1, $2, $3, $4, $5)",
		flight.ID, flight.Number, flight.From, flight.To, flight.Departure)

	for _, cabin := range flight.Cabins {
		batch.Queue("INSERT INTO cabins (flight_id, name, first_row, last_row, seat_price_cents) VALUES ($1, $2, $3, $4, $5)",
			flight.ID, cabin.Name, cabin.FirstRow, cabin.LastRow, cabin.SeatPriceCents)
	}

	for _, bag := range flight.Bags {
		batch.Queue("INSERT INTO bags (flight_id, id, name, price_cents, max_per_seat) VALUES ($1, $2, $3, $4, $5)",
			flight.ID, bag.ID, bag.Name, bag.PriceCents, bag.MaxPerSeat)
	}

	err := tx.SendBatch(ctx, batch).Close()

	return errs.Wrapf(err, "flight=%+v", flight)
}

// selectFlights reads each flight with its fares in one row. One statement sees
// one moment in time, so a price change is never read halfway. Flights that have
// departed, or have no seats yet, are not on sale.
const selectFlights = `
SELECT f.id, f.number, f.origin, f.destination, f.departure, c.cabins, b.bags
FROM flights f
CROSS JOIN LATERAL (
    SELECT json_agg(json_build_object('name', name, 'firstRow', first_row, 'lastRow', last_row,
        'seatPriceCents', seat_price_cents) ORDER BY first_row) AS cabins
    FROM cabins WHERE flight_id = f.id
) c
CROSS JOIN LATERAL (
    SELECT coalesce(json_agg(json_build_object('id', id, 'name', name, 'priceCents', price_cents,
        'maxPerSeat', max_per_seat) ORDER BY price_cents, id), '[]') AS bags
    FROM bags WHERE flight_id = f.id
) b
WHERE f.departure > now() AND c.cabins IS NOT NULL`

func (this *Catalog) Flights(ctx context.Context) ([]catalog.Flight, error) {
	flights, err := this.query(ctx, selectFlights+" ORDER BY f.departure, f.id")
	return flights, errs.Wrapf(err, "all flights")
}

func (this *Catalog) Flight(ctx context.Context, id string) (catalog.Flight, error) {
	if strings.ContainsRune(id, 0) { // PostgreSQL text cannot hold it
		return catalog.Flight{}, errs.Wrapf(catalog.ErrFlightNotFound, "flight=%q", id)
	}

	flights, err := this.query(ctx, selectFlights+" AND f.id = $1", id)
	if err != nil {
		return catalog.Flight{}, errs.Wrapf(err, "flight=%s", id)
	}

	if len(flights) == 0 {
		return catalog.Flight{}, errs.Wrapf(catalog.ErrFlightNotFound, "flight=%s", id)
	}

	return flights[0], nil
}

func (this *Catalog) query(ctx context.Context, sql string, args ...any) ([]catalog.Flight, error) {
	rows, _ := this.pool.Query(ctx, sql, args...) // CollectRows returns its error

	flights, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (catalog.Flight, error) {
		var f catalog.Flight

		err := row.Scan(&f.ID, &f.Number, &f.From, &f.To, &f.Departure, &f.Cabins, &f.Bags)
		f.Departure = f.Departure.UTC()

		return f, err
	})
	if err != nil && !errors.Is(err, context.DeadlineExceeded) {
		err = fmt.Errorf("%w: %w", catalog.ErrUnavailable, err)
	}

	return flights, errs.Wrapf(err, "args=%v", args)
}
