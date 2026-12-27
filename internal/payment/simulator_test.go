package payment

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flight-booking/internal/safe"
)

func TestValidCode(t *testing.T) {
	for code, want := range map[string]bool{
		"12345": true, "00000": true,
		"": false, "1234": false, "123456": false, "12a45": false,
		"12 45": false, "-1234": false, "1234\n": false, "١٢٣٤٥": false,
	} {
		require.Equal(t, want, ValidCode(code), "%q", code)
	}
}

func TestFailureRate(t *testing.T) {
	count := func(rate float64) int {
		simulator := &Simulator{FailureRate: rate}
		failures := 0

		for range 20000 {
			if simulator.Validate(t.Context(), "12345") != nil {
				failures++
			}
		}

		return failures
	}
	require.Zero(t, count(0))
	require.Equal(t, 20000, count(1))
	require.InDelta(t, 3000, count(0.15), 400) // about 8 standard deviations
}

func TestValidateStopsWhenOutOfTime(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()

	simulator := &Simulator{Delay: time.Hour}
	require.ErrorIs(t, simulator.Validate(ctx, "12345"), context.DeadlineExceeded)
}

func TestValidateRejectsMalformedCode(t *testing.T) {
	require.Error(t, (&Simulator{}).Validate(t.Context(), "abc"))
}

func TestChargeHappensOncePerOrder(t *testing.T) {
	ledger := &Memory{}

	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			assert.NoError(t, safe.Call(func() error { return ledger.Charge(context.Background(), "a", 500) }))
		})
	}

	wg.Wait()
	require.NoError(t, ledger.Charge(t.Context(), "b", 700))
	require.EqualValues(t, 500, ledger.Charged("a"))
	require.EqualValues(t, 700, ledger.Charged("b"))
	require.Zero(t, ledger.Charged("c"))
	require.Error(t, ledger.Charge(t.Context(), "a", 501), "same order, different amount")
}

func TestRefund(t *testing.T) {
	ledger := &Memory{}
	require.NoError(t, ledger.Charge(t.Context(), "a", 500))

	for range 2 {
		require.NoError(t, ledger.Refund(t.Context(), "a"))
	}

	require.Zero(t, ledger.Charged("a"))
}
