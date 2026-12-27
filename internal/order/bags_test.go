package order

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"flight-booking/internal/inventory"
)

func TestSeatsCostWhatTheirCabinCosts(t *testing.T) {
	h := newHarness(t)
	h.selectAt(time.Second, "4A", "5C")
	state := h.stateAt(time.Minute)
	h.run()
	require.EqualValues(t, 17000, state.TotalCents)
	require.Equal(t, testFares, state.Fares, "the customer sees the prices of this order")
}

// Holding a seat that has no price would sell it for nothing.
func TestSeatWithoutPriceIsNeverHeld(t *testing.T) {
	h := newHarness(t)
	h.flights.inv = inventory.New([]string{"4A", "9A"})
	refused := h.selectAt(time.Second, "4A", "9A")
	state := h.stateAt(time.Minute)
	h.run()
	refused.requireError(t, inventory.ErrTypeInvalidRequest)
	require.Equal(t, StatusCreated, state.Status)
	require.Empty(t, h.flights.requestIDs)
}

func TestBagsAreAddedAndCharged(t *testing.T) {
	h := newHarness(t)
	h.selectAt(time.Second, "4A", "4B")
	added := h.bagsAt(time.Minute, map[string]int{"cabin": 0, "checked": 3})
	state := h.stateAt(2 * time.Minute)
	h.payAt(3*time.Minute, "12345")
	final, _ := h.run()

	added.requireOK(t)
	require.Equal(t, map[string]int{"checked": 3}, state.Bags)
	require.EqualValues(t, 32000, state.TotalCents)
	require.Equal(t, StatusConfirmed, final.Status)
	require.Equal(t, map[string]int{"checked": 3}, final.Bags)
	require.EqualValues(t, 32000, h.pay.charged[me])
}

func TestBagsReplaceEarlierBags(t *testing.T) {
	h := newHarness(t)
	h.selectAt(time.Second, "4A")
	h.bagsAt(time.Minute, map[string]int{"checked": 2})
	h.bagsAt(2*time.Minute, map[string]int{"cabin": 1})
	replaced := h.stateAt(3 * time.Minute)
	h.bagsAt(4*time.Minute, map[string]int{})
	removed := h.stateAt(5 * time.Minute)
	h.run()
	require.Equal(t, map[string]int{"cabin": 1}, replaced.Bags)
	require.EqualValues(t, 12500, replaced.TotalCents)
	require.Empty(t, removed.Bags)
	require.EqualValues(t, 10000, removed.TotalCents)
}

// The spec restarts the timer for seats only. Bags must not extend a hold.
func TestBagsDoNotRestartTimer(t *testing.T) {
	h := newHarness(t)
	h.selectAt(time.Minute, "4A")
	h.bagsAt(10*time.Minute, map[string]int{"cabin": 1})
	final, ended := h.run()
	require.Equal(t, 16*time.Minute, ended)
	require.Equal(t, StatusExpired, final.Status)
	require.Empty(t, final.Bags)
	require.Zero(t, final.TotalCents)
}

func TestBagsAreRefused(t *testing.T) {
	h := newHarness(t)
	early := h.bagsAt(time.Second, map[string]int{"cabin": 1})
	h.selectAt(time.Minute, "4A")
	h.bagsAt(2*time.Minute, map[string]int{"cabin": 1})
	tooMany := h.bagsAt(3*time.Minute, map[string]int{"checked": 3})
	unknown := h.bagsAt(3*time.Minute, map[string]int{"piano": 1})
	negative := h.bagsAt(3*time.Minute, map[string]int{"checked": -1})
	state := h.stateAt(4 * time.Minute)
	h.payAt(5*time.Minute, "12345")
	paying := h.bagsAt(5*time.Minute, map[string]int{})
	h.run()

	early.requireError(t, ErrTypeNoSeats)

	for _, refused := range []*outcome{tooMany, unknown, negative} {
		refused.requireError(t, inventory.ErrTypeInvalidRequest)
	}

	paying.requireError(t, ErrTypePaymentInProgress)
	require.Equal(t, map[string]int{"cabin": 1}, state.Bags, "a refusal must change nothing")
}

func TestFewerSeatsKeepFewerBags(t *testing.T) {
	h := newHarness(t)
	h.selectAt(time.Second, "4A", "4B")
	h.bagsAt(time.Minute, map[string]int{"cabin": 2, "checked": 1})
	h.selectAt(2*time.Minute, "4A")
	fewer := h.stateAt(3 * time.Minute)
	h.selectAt(4*time.Minute, "4A", "4B")
	more := h.stateAt(5 * time.Minute)
	h.selectAt(6 * time.Minute)
	none := h.stateAt(7 * time.Minute)
	h.run()

	require.Equal(t, map[string]int{"cabin": 1, "checked": 1}, fewer.Bags)
	require.EqualValues(t, 16500, fewer.TotalCents)
	require.Contains(t, fewer.Message, "bags were removed")
	require.Equal(t, fewer.Bags, more.Bags)
	require.NotContains(t, more.Message, "bags")
	require.Empty(t, none.Bags)
	require.Zero(t, none.TotalCents)
}
