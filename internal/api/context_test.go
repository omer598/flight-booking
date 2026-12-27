package api

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"

	"flight-booking/internal/booking"
	"flight-booking/internal/errs"
	"flight-booking/internal/inventory"
)

// The log gets the whole story; the customer gets only the original message.
func TestErrorContextIsLoggedButNotSent(t *testing.T) {
	taken := temporal.NewNonRetryableApplicationError("seats unavailable: 1A", inventory.ErrTypeSeatsUnavailable, nil, []string{"1A"})
	for want, err := range map[string]error{
		"seats unavailable: 1A": taken,
		"order not found":       booking.ErrOrderNotFound,
	} {
		t.Run(want, func(t *testing.T) {
			logs := captureLogs(t)
			_, body := call(t, &fakeBooking{err: errs.Wrapf(errs.Wrapf(err, "flight=LY1"), "order=o-7")},
				"PUT", orderPath+"/seats", `{"seats":["1A"]}`)
			require.Equal(t, want, body["error"].(map[string]any)["message"])
			require.Contains(t, logs.String(), "flight=LY1")
			require.Contains(t, logs.String(), "order=o-7")
			require.Contains(t, logs.String(), "context_test.go:")
		})
	}
}

func TestMalformedPaymentIsNotLogged(t *testing.T) {
	logs := captureLogs(t)
	call(t, &fakeBooking{}, "POST", orderPath+"/payment", `{"code":73519}`)
	require.Contains(t, logs.String(), "status=400")
	require.NotContains(t, logs.String(), "73519")
}
