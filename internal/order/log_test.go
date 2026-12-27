package order

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"

	"flight-booking/internal/payment"
)

func TestOrderStoryIsLogged(t *testing.T) {
	h := newHarness(t)
	h.pay.validateErrors = []error{payment.ErrDeclined}
	h.selectAt(time.Minute, "4A")
	h.payAt(2*time.Minute, "73519")
	h.run()

	logs := h.logs.String()
	for _, want := range []string{
		`msg="order created"`, `msg="seats selected"`, `msg="payment started"`,
		`msg="payment attempt failed"`, "paymentAttempt=1", `msg="order ended"`, "status=confirmed",
	} {
		require.Contains(t, logs, want)
	}

	require.NotContains(t, logs, "73519", "payment codes must stay out of the logs")
}

func TestExpiryIsLogged(t *testing.T) {
	h := newHarness(t)
	h.selectAt(time.Minute, "4A")
	h.run()
	require.Contains(t, h.logs.String(), "status=expired")
}

// Temporal logs benign errors at debug, so real problems stand out.
func TestExpectedErrorsAreBenign(t *testing.T) {
	activities := &Activities{Payments: &fakePayments{validateErrors: []error{payment.ErrDeclined, errLostReply}}}

	var declined *temporal.ApplicationError
	require.ErrorAs(t, activities.ValidatePayment(t.Context(), me, code), &declined)
	require.Equal(t, temporal.ApplicationErrorCategoryBenign, declined.Category())
	require.ErrorIs(t, activities.ValidatePayment(t.Context(), me, code), errLostReply)
}
