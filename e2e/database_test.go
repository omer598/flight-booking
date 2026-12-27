//go:build e2eTest

package e2e

import (
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/testsuite"

	"flight-booking/internal/pgtest"
)

// TestDatabase changes the catalog under a running system, then takes the
// database away.
func TestDatabase(t *testing.T) {
	t.Parallel()
	database := pgtest.Start(t)
	url := database.NewDatabase(t, "flights")
	s := newStack(t, testsuite.DevServerOptions{}, "DATABASE_URL="+url)
	c := newCustomer(t, startBrowser(t), s)
	c.see("#flight-list", "Tel Aviv to London")

	pgtest.Exec(t, url, `
		INSERT INTO flights VALUES ('X1', '<b>Haifa</b>', 'Rome', now() + interval '1 day');
		INSERT INTO cabins VALUES ('X1', 'First', 1, 1, 100000), ('X1', 'Economy', 12, 13, 5050);
		INSERT INTO bags VALUES ('X1', 'surf "board"', 'Surfboard', 1234, 1)`)
	c.eval(`location.reload()`)
	c.see("#flight-list", "<b>Haifa</b> to Rome")
	c.see("#flight-list", "Seats from $50.50")
	c.openFlight("X1")
	c.take("12A")
	c.click(`#bag-list button[aria-label="Add Surfboard"]`)
	c.see("#total", "$62.84")

	// The open order keeps its price; the next customer pays the new one.
	pgtest.Exec(t, url, `UPDATE cabins SET seat_price_cents = 9900 WHERE flight_id = 'X1' AND name = 'Economy'`)
	c.take("12B")
	c.see("#total", "$113.34")
	require.Equal(t, 9900, s.call(t, "GET", s.newOrder(t, "X1", "13A"), "", 200).TotalCents)

	database.Refuse(t, "flights")
	require.Equal(t, "Unavailable", s.call(t, "POST", "/api/orders", `{"flightId":"X1"}`, 503).Error.Code)
	require.Equal(t, "Unavailable", s.call(t, "GET", "/api/flights", "", 503).Error.Code)
	c.eval(`location.reload()`)
	c.see("#route", "Flight X1")
	c.seeSeat("12B", "yours")

	// A charge that cannot be recorded is not made. It waits for the database.
	c.pay("12345")
	s.worker.waitForLog(t, "ChargePayment")
	require.Equal(t, "paying", s.call(t, "GET", c.path(), "", 200).Status)
	database.Accept(t, "flights")
	c.see("#status", "Confirmed")
	require.Equal(t, 11334, pgtest.Count(t, url, "SELECT sum(cents) FROM charges WHERE refunded_at IS NULL"))
	c.see("#total", "$113.34")
	database.Kill(t)
	c.click("#again")
	c.see("#alert", "unavailable right now")
}

// TestWorkerDiesWhileCharging kills the worker after the money was taken, but
// before it could tell Temporal. Another worker then repeats the charge, and the
// customer must still pay only once.
func TestWorkerDiesWhileCharging(t *testing.T) {
	t.Parallel()
	url := pgtest.Start(t).NewDatabase(t, "charges")
	s := newStack(t, testsuite.DevServerOptions{}, "DATABASE_URL="+url)
	s.worker.waitForLog(t, "Started Worker")
	pgtest.Exec(t, url, `
		CREATE TABLE audit (order_id text, cents bigint);
		CREATE FUNCTION slow_audit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
			INSERT INTO audit VALUES (NEW.order_id, NEW.cents);
			PERFORM pg_sleep(2);
			RETURN NULL;
		END $$;
		CREATE TRIGGER slow_audit AFTER INSERT ON charges FOR EACH ROW EXECUTE FUNCTION slow_audit()`)
	order := s.newOrder(t, "LY315", "10A")
	s.call(t, "POST", order+"/payment", goodCode, 202)
	require.Eventually(t, func() bool {
		return pgtest.Count(t, url, "SELECT count(*) FROM pg_stat_activity WHERE wait_event = 'PgSleep'") == 1
	}, 10*time.Second, 20*time.Millisecond, "no charge began")
	s.worker.end(t, syscall.SIGKILL)
	require.Eventually(t, func() bool { return pgtest.Count(t, url, "SELECT count(*) FROM charges") == 1 },
		10*time.Second, 50*time.Millisecond, "the charge was lost with the worker")

	s.startWorker(t)
	s.waitFor(t, order, "confirmed")
	require.Equal(t, 24900, pgtest.Count(t, url, "SELECT sum(cents) FROM audit"))
}
