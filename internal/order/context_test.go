package order

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"flight-booking/internal/errs"
	"flight-booking/internal/inventory"
	"flight-booking/internal/payment"
)

func TestRejectionNamesPlaceAndArguments(t *testing.T) {
	h := newHarness(t)
	require.NoError(t, h.flights.inv.Hold(other, []string{"5C"}))
	failed := h.selectAt(time.Minute, "5C", "4A")
	h.run()

	failed.requireError(t, inventory.ErrTypeSeatsUnavailable)

	for _, want := range []string{
		"order.(*order).selectSeats (workflow.go:", "order.(*Activities).HoldSeats (activities.go:",
		"order=" + me, "flight=LY1", "seats=[5C 4A]",
	} {
		require.ErrorContains(t, failed.err, want)
	}

	require.Equal(t, "seats unavailable: 5C", errs.Root(failed.err).Message())
	require.Len(t, h.flights.requestIDs, 1, "a rejected hold must not be retried")
}

func TestPaymentErrorsHideTheCode(t *testing.T) {
	h := newHarness(t)
	h.pay.validateErrors = []error{payment.ErrDeclined}
	malformed := h.payAt(30*time.Second, "7351x")
	noSeats := h.payAt(40*time.Second, "73519")
	h.selectAt(time.Minute, "4A")
	h.payAt(2*time.Minute, "73519")
	h.run()

	malformed.requireError(t, ErrTypeInvalidCode)
	noSeats.requireError(t, ErrTypeNoSeats)
	require.ErrorContains(t, noSeats.err, "order="+me)
	require.NotContains(t, malformed.err.Error()+noSeats.err.Error(), "7351")
	require.Contains(t, h.logs.String(), "order.(*Activities).ValidatePayment")
	require.NotContains(t, h.logs.String(), "73519")
}
