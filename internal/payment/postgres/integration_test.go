//go:build IntegrationTests

package postgres

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"flight-booking/internal/pgtest"
	"flight-booking/internal/safe"
)

func open(t *testing.T, url string) *Ledger {
	t.Helper()
	ledger, err := Open(t.Context(), url)
	require.NoError(t, err)
	t.Cleanup(ledger.Close)

	return ledger
}

func TestIntegration(t *testing.T) {
	server := pgtest.Start(t)
	for name, test := range map[string]func(*testing.T, string){
		"restart":  testRestart,
		"together": testWorkersTogether,
		"refund":   testRefund,
		"amounts":  testAmounts,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			test(t, server.NewDatabase(t, name))
		})
	}
}

// A worker charges and dies before it can tell. The next one must not charge again.
func testRestart(t *testing.T, url string) {
	first := open(t, url)
	require.NoError(t, first.Charge(t.Context(), "a", 500))
	first.Close()
	require.NoError(t, open(t, url).Charge(t.Context(), "a", 500))
	require.Equal(t, 1, pgtest.Count(t, url, "SELECT count(*) FROM charges WHERE cents = 500 AND refunded_at IS NULL"))
}

// Workers start in a new database at the same moment, and all charge the same orders.
func testWorkersTogether(t *testing.T, url string) {
	results := make([]error, 8)

	var wg sync.WaitGroup
	for i := range results {
		wg.Go(func() {
			results[i] = safe.Call(func() error {
				ledger, err := Open(t.Context(), url)
				if err != nil {
					return err
				}
				defer ledger.Close()

				return errors.Join(ledger.Charge(t.Context(), "a", 500), ledger.Charge(t.Context(), "b", 700))
			})
		})
	}

	wg.Wait()
	require.NoError(t, errors.Join(results...))
	require.Equal(t, 1200, pgtest.Count(t, url, "SELECT sum(cents) FROM charges"))
}

func testRefund(t *testing.T, url string) {
	const refunded = "SELECT count(*) FROM charges WHERE refunded_at IS NOT NULL"

	ledger := open(t, url)
	require.NoError(t, ledger.Refund(t.Context(), "a"), "nothing to refund")
	require.NoError(t, ledger.Charge(t.Context(), "a", 500))
	require.NoError(t, ledger.Charge(t.Context(), "b", 500))

	for range 2 {
		require.NoError(t, ledger.Refund(t.Context(), "a"))
	}

	require.Equal(t, 1, pgtest.Count(t, url, refunded), "only this order")
	require.NoError(t, ledger.Charge(t.Context(), "a", 500), "a late repeat of the charge")
	require.Equal(t, 1, pgtest.Count(t, url, refunded), "the repeat undid the refund")
}

func testAmounts(t *testing.T, url string) {
	ledger := open(t, url)
	require.NoError(t, ledger.Charge(t.Context(), "free", 0))
	require.NoError(t, ledger.Charge(t.Context(), "a", 500))
	require.ErrorContains(t, ledger.Charge(t.Context(), "a", 501), "already charged 500 cents")
	require.Error(t, ledger.Charge(t.Context(), "b", -1))
	require.Error(t, ledger.Charge(t.Context(), "", 500))
	require.Equal(t, 500, pgtest.Count(t, url, "SELECT sum(cents) FROM charges"))
}

func TestIntegrationOutage(t *testing.T) {
	server := pgtest.Start(t)
	url := server.NewDatabase(t, "outage")
	ledger := open(t, url)
	server.Kill(t)
	require.Error(t, ledger.Charge(t.Context(), "a", 500), "a charge that was not recorded must be tried again")
	require.Error(t, ledger.Refund(t.Context(), "a"))

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	_, err := Open(ctx, url)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "test@")
}

func TestIntegrationBadURL(t *testing.T) {
	_, err := Open(t.Context(), "postgres://u:secret@localhost:port/db")
	require.Error(t, err)
	require.NotContains(t, err.Error(), "secret")
}
