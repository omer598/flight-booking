//go:build IntegrationTests

package postgres

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"flight-booking/internal/catalog"
	"flight-booking/internal/pgtest"
	"flight-booking/internal/safe"
)

func open(t *testing.T, url string, initial ...catalog.Flight) *Catalog {
	t.Helper()
	c, err := Open(t.Context(), url, initial)
	require.NoError(t, err)
	t.Cleanup(c.Close)
	return c
}

func ids(t *testing.T, c *Catalog) []string {
	t.Helper()
	flights, err := c.Flights(t.Context())
	require.NoError(t, err)
	var ids []string
	for _, flight := range flights {
		ids = append(ids, flight.ID)
	}
	return ids
}

func TestIntegration(t *testing.T) {
	server := pgtest.Start(t)
	for name, test := range map[string]func(*testing.T, string){
		"demo":        testDemo,
		"reopening":   testReopening,
		"many":        testManyServersStartTogether,
		"on_sale":     testOnlyFlightsOnSale,
		"live":        testChangesShowAtOnce,
		"constraints": testConstraints,
		"strange_ids": testStrangeIDs,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			test(t, server.NewDatabase(t, name))
		})
	}
}

// What was written must come back whole: every cabin, bag, price and time.
func testDemo(t *testing.T, url string) {
	c := open(t, url, catalog.Demo()...)
	flights, err := c.Flights(t.Context())
	require.NoError(t, err)
	require.Equal(t, []catalog.Flight(catalog.Demo()), flights)
	flight, err := c.Flight(t.Context(), "AF963")
	require.NoError(t, err)
	require.Equal(t, catalog.Demo()[1], flight)
}

func testReopening(t *testing.T, url string) {
	open(t, url, catalog.Demo()...)
	pgtest.Exec(t, url, "DELETE FROM flights WHERE id = 'LY315'")
	require.Equal(t, []string{"AF963", "A3927"}, ids(t, open(t, url, catalog.Demo()...)), "a deleted flight came back")
	pgtest.Exec(t, url, "DELETE FROM flights")
	require.Empty(t, ids(t, open(t, url, catalog.Demo()...)), "an empty catalog was filled again")
}

func testManyServersStartTogether(t *testing.T, url string) {
	results := make([]error, 8)
	var wg sync.WaitGroup
	for i := range results {
		wg.Go(func() {
			results[i] = safe.Call(func() error {
				c, err := Open(t.Context(), url, catalog.Demo())
				if err == nil {
					c.Close()
				}
				return err
			})
		})
	}
	wg.Wait()
	require.NoError(t, errors.Join(results...))
	require.Len(t, ids(t, open(t, url)), 3)
}

func testOnlyFlightsOnSale(t *testing.T, url string) {
	c := open(t, url)
	require.Empty(t, ids(t, c))
	pgtest.Exec(t, url, `
		INSERT INTO flights VALUES
			('LATER', 'A', 'B', now() + interval '2 days'), ('SOONER', 'A', 'B', now() + interval '1 day'),
			('GONE', 'A', 'B', now() - interval '1 minute'), ('NOSEATS', 'A', 'B', now() + interval '1 day');
		INSERT INTO cabins SELECT id, 'Economy', 1, 5, 100 FROM flights WHERE id <> 'NOSEATS'`)
	require.Equal(t, []string{"SOONER", "LATER"}, ids(t, c))
	for _, id := range []string{"GONE", "NOSEATS", "nope", "later"} {
		_, err := c.Flight(t.Context(), id)
		require.ErrorIs(t, err, catalog.ErrFlightNotFound, id)
	}
	flight, err := c.Flight(t.Context(), "SOONER")
	require.NoError(t, err)
	require.Equal(t, []catalog.Bag{}, flight.Bags, "JSON clients expect a list")
}

func testChangesShowAtOnce(t *testing.T, url string) {
	c := open(t, url, catalog.Demo()...)
	pgtest.Exec(t, url, "UPDATE cabins SET seat_price_cents = 1 WHERE flight_id = 'LY315' AND name = 'Business'")
	flight, err := c.Flight(t.Context(), "LY315")
	require.NoError(t, err)
	price, _ := flight.SeatPrice("1A")
	require.EqualValues(t, 1, price)
}

func testConstraints(t *testing.T, url string) {
	open(t, url, catalog.Demo()...)
	conn, err := pgx.Connect(t.Context(), url)
	require.NoError(t, err)
	defer conn.Close(context.Background())
	for sql, code := range map[string]string{
		"INSERT INTO cabins VALUES ('LY315', 'Twice', 10, 12, 1)":     "23P01", // overlaps economy
		"INSERT INTO cabins VALUES ('LY315', 'Backwards', 20, 19, 1)": "23514",
		"INSERT INTO cabins VALUES ('LY315', 'Row 0', 0, 0, 1)":       "23514",
		"INSERT INTO cabins VALUES ('LY315', 'Paid', 20, 21, -1)":     "23514",
		"INSERT INTO cabins VALUES ('nope', 'Economy', 1, 2, 1)":      "23503",
		"INSERT INTO bags VALUES ('LY315', 'b', 'Bag', -1, 1)":        "23514",
		"INSERT INTO bags VALUES ('LY315', 'b', 'Bag', 1, 0)":         "23514",
		"INSERT INTO bags VALUES ('LY315', 'cabin', 'Bag', 1, 1)":     "23505",
	} {
		_, err := conn.Exec(t.Context(), sql)
		var refused *pgconn.PgError
		require.ErrorAs(t, err, &refused, sql)
		require.Equal(t, code, refused.Code, sql)
	}
	_, err = conn.Exec(t.Context(), "INSERT INTO cabins VALUES ('LY315', 'Rear', 11, 12, 1), ('AF963', 'Rear', 9, 9, 1)")
	require.NoError(t, err)
}

func testStrangeIDs(t *testing.T, url string) {
	c := open(t, url, catalog.Demo()...)
	for _, id := range []string{"", "\x00", "LY315\x00", "' OR '1'='1", "'; DROP TABLE flights; --", "✈", strings.Repeat("x", 1<<16)} {
		_, err := c.Flight(t.Context(), id)
		require.ErrorIs(t, err, catalog.ErrFlightNotFound)
	}
	require.Len(t, ids(t, c), 3)
}

func TestIntegrationOutage(t *testing.T) {
	server := pgtest.Start(t)
	url := server.NewDatabase(t, "outage")
	c := open(t, url, catalog.Demo()...)
	server.Kill(t)
	_, err := c.Flight(t.Context(), "LY315")
	require.ErrorIs(t, err, catalog.ErrUnavailable)
	require.NotErrorIs(t, err, catalog.ErrFlightNotFound)
	_, err = c.Flights(t.Context())
	require.ErrorIs(t, err, catalog.ErrUnavailable)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, err = Open(ctx, url, nil)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "test@")
}

func TestIntegrationBadURL(t *testing.T) {
	for _, url := range []string{"postgres://u:secret@localhost:port/db", "secret", "postgres://u:secret@localhost/db?sslmode=secret"} {
		_, err := Open(t.Context(), url, slices.Clone(catalog.Demo()))
		require.Error(t, err)
		require.NotContains(t, strings.ReplaceAll(err.Error(), "sslmode", ""), ":secret@", "the password reached the log")
	}
}
