package order

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"

	"flight-booking/internal/inventory"
)

const (
	code     = "12345"
	anything = mock.Anything
)

var errDeclined = errors.New("declined")

func TestPaymentConfirmsOrder(t *testing.T) {
	h := newHarness(t)
	h.selectAt(time.Minute, "4A", "4B")
	paid := h.payAt(2*time.Minute, code)
	final, ended := h.run()

	paid.requireOK(t)
	require.Equal(t, StatusConfirmed, final.Status)
	require.Equal(t, []string{"4A", "4B"}, final.Seats)
	require.Nil(t, final.ExpiresAt)
	require.Equal(t, 1, final.PaymentAttempt)
	require.NotEmpty(t, final.Message)
	require.Equal(t, 2*time.Minute, ended)

	require.Equal(t, inventory.SeatSold, h.flights.seat("4A").Status)
	require.Equal(t, map[string]int64{me: 20000}, h.pay.charged)
	require.Equal(t, []string{me}, h.pay.notified)
	require.Equal(t, []string{code}, h.pay.codes)
}

func TestFailedAttemptIsRetried(t *testing.T) {
	h := newHarness(t)
	h.pay.validateErrors = []error{errDeclined, errDeclined}
	h.selectAt(time.Minute, "4A")
	paid := h.payAt(2*time.Minute, code)
	during := h.stateAt(2*time.Minute + 500*time.Millisecond)
	final, _ := h.run()

	paid.requireOK(t)
	require.Equal(t, StatusPaying, during.Status)
	require.Equal(t, 1, during.PaymentAttempt)
	require.Equal(t, 3, during.MaxPaymentAttempts)
	require.Equal(t, []string{"4A"}, during.Seats)
	require.Equal(t, StatusConfirmed, final.Status)
	require.Equal(t, 3, final.PaymentAttempt)
	require.Equal(t, []string{code, code, code}, h.pay.codes)
}

func TestOrderFailsAfterThreeAttempts(t *testing.T) {
	h := newHarness(t)
	h.pay.validateErrors = []error{errDeclined, errDeclined, errDeclined}
	h.selectAt(time.Minute, "4A")
	h.payAt(2*time.Minute, code)
	final, _ := h.run()

	require.Equal(t, StatusFailed, final.Status)
	require.Contains(t, final.Message, "3 attempts")
	require.Len(t, h.pay.codes, 3)
	require.Empty(t, h.pay.charged)
	require.Empty(t, h.pay.notified)
	require.Equal(t, inventory.SeatAvailable, h.flights.seat("4A").Status)
}

func TestTimeoutsCountAsAttempts(t *testing.T) {
	h := newHarness(t)
	timeout := temporal.NewTimeoutError(enums.TIMEOUT_TYPE_START_TO_CLOSE, nil)
	calls := 0

	h.env.OnActivity(activities.ValidatePayment, anything, anything, anything).Return(func(context.Context, string, string) error {
		calls++
		return timeout
	})
	h.selectAt(time.Minute, "4A")
	h.payAt(2*time.Minute, code)
	during := h.stateAt(2*time.Minute + 500*time.Millisecond)
	final, _ := h.run()

	require.Contains(t, during.Message, "timed out")
	require.Equal(t, StatusFailed, final.Status)
	require.Equal(t, 3, calls)
}

func TestEachAttemptHasTenSeconds(t *testing.T) {
	h := newHarness(t)
	h.pay.validateErrors = []error{errDeclined}

	var limits []time.Duration

	h.env.SetOnActivityStartedListener(func(info *activity.Info, _ context.Context, _ converter.EncodedValues) {
		if info.ActivityType.Name == "ValidatePayment" {
			limits = append(limits, info.StartToCloseTimeout)
		}
	})
	h.selectAt(time.Minute, "4A")
	h.payAt(2*time.Minute, code)
	h.run()
	require.Equal(t, []time.Duration{10 * time.Second, 10 * time.Second}, limits)
}

func TestMalformedCodeCostsNothing(t *testing.T) {
	h := newHarness(t)
	h.selectAt(time.Minute, "4A")

	var rejected []*outcome
	for i, bad := range []string{"", "1234", "123456", "12a45"} {
		rejected = append(rejected, h.payAt(2*time.Minute+time.Duration(i)*time.Second, bad))
	}

	state := h.stateAt(3 * time.Minute)
	_, ended := h.run()

	for _, result := range rejected {
		result.requireError(t, ErrTypeInvalidCode)
	}

	require.Equal(t, StatusHeld, state.Status)
	require.Zero(t, state.PaymentAttempt)
	require.Empty(t, h.pay.codes)
	require.Equal(t, 16*time.Minute, ended, "the timer must not restart")
}

func TestCannotPayWithoutSeats(t *testing.T) {
	h := newHarness(t)
	paid := h.payAt(time.Minute, code)
	h.run()
	paid.requireError(t, ErrTypeNoSeats)
	require.Empty(t, h.pay.codes)
}

func TestOrderIsLockedWhilePaying(t *testing.T) {
	h := newHarness(t)
	h.pay.validateErrors = []error{errDeclined}
	h.selectAt(time.Minute, "4A")
	h.payAt(2*time.Minute, code)
	secondPay := h.payAt(2*time.Minute+500*time.Millisecond, "99999")
	change := h.selectAt(2*time.Minute+500*time.Millisecond, "4B")
	final, _ := h.run()

	secondPay.requireError(t, ErrTypePaymentInProgress)
	change.requireError(t, ErrTypePaymentInProgress)
	require.Equal(t, StatusConfirmed, final.Status)
	require.Equal(t, []string{code, code}, h.pay.codes)
}

// Two clicks in the same instant both pass validation of the first state.
func TestDoubleClickPaysOnce(t *testing.T) {
	h := newHarness(t)
	h.selectAt(time.Minute, "4A")
	first := h.payAt(2*time.Minute, code)
	second := h.payAt(2*time.Minute, code)
	final, _ := h.run()

	first.requireOK(t)
	require.True(t, second.done)
	require.Error(t, second.err)
	require.Equal(t, StatusConfirmed, final.Status)
	require.Len(t, h.pay.codes, 1)
}

func TestHoldCannotExpireDuringPayment(t *testing.T) {
	h := newHarness(t)
	h.pay.validateErrors = []error{errDeclined}
	h.selectAt(time.Minute, "4A")
	h.payAt(16*time.Minute-500*time.Millisecond, code) // the retry comes after 16:00
	final, ended := h.run()

	require.Greater(t, ended, 16*time.Minute)
	require.Equal(t, StatusConfirmed, final.Status)
	require.Equal(t, inventory.SeatSold, h.flights.seat("4A").Status)
}

func TestPaymentWaitsForSeatChangeInProgress(t *testing.T) {
	h := newHarness(t)
	h.selectAt(time.Minute, "4A")
	h.at(90*time.Second, func() { h.flights.holdErrors = []error{errLostReply} })
	h.selectAt(2*time.Minute, "4A", "4B")
	paid := h.payAt(2*time.Minute+500*time.Millisecond, code)
	final, _ := h.run()

	paid.requireOK(t)
	require.Equal(t, []string{"4A", "4B"}, final.Seats)
	require.Equal(t, map[string]int64{me: 20000}, h.pay.charged)
}

func TestLostChargeReplyIsRetried(t *testing.T) {
	h := newHarness(t)
	h.pay.chargeErrors = []error{errLostReply, errLostReply, errLostReply, errLostReply}
	h.selectAt(time.Minute, "4A")
	h.payAt(2*time.Minute, code)
	final, _ := h.run()
	require.Equal(t, StatusConfirmed, final.Status)
	require.Len(t, h.pay.codes, 1, "charging again must not validate again")
}

func TestRefusedChargeFailsOrder(t *testing.T) {
	h := newHarness(t)
	h.pay.refuseCharge = true
	h.selectAt(time.Minute, "4A")
	h.payAt(2*time.Minute, code)
	final, _ := h.run()
	require.Equal(t, StatusFailed, final.Status)
	require.Equal(t, inventory.SeatAvailable, h.flights.seat("4A").Status)
}

// This should be impossible, but nobody may pay for seats they did not get.
func TestLostSeatsAreRefunded(t *testing.T) {
	h := newHarness(t)
	h.flights.loseSeats = true
	h.selectAt(time.Minute, "4A")
	h.payAt(2*time.Minute, code)
	final, _ := h.run()
	require.Equal(t, StatusFailed, final.Status)
	require.Equal(t, []string{me}, h.pay.refunded)
}

func TestFailedNotificationKeepsOrder(t *testing.T) {
	h := newHarness(t)
	h.pay.notifyErr = errors.New("mail server down")
	h.selectAt(time.Minute, "4A")
	h.payAt(2*time.Minute, code)
	final, _ := h.run()
	require.Equal(t, StatusConfirmed, final.Status)
	require.Equal(t, inventory.SeatSold, h.flights.seat("4A").Status)
}

func TestCancellingDuringPaymentLetsItFinish(t *testing.T) {
	h := newHarness(t)
	h.pay.validateErrors = []error{errDeclined}
	h.selectAt(time.Minute, "4A")
	h.payAt(2*time.Minute, code)
	h.at(2*time.Minute+500*time.Millisecond, h.env.CancelWorkflow)
	final, _ := h.run()
	require.Equal(t, StatusConfirmed, final.Status)
	require.Equal(t, inventory.SeatSold, h.flights.seat("4A").Status)
}

// The rules come with the order, so that a change of settings cannot disturb the
// replay of one that is already running.
func TestPaymentRulesComeWithOrder(t *testing.T) {
	h := newHarness(t)
	h.pay.validateErrors = []error{errDeclined, errDeclined, errDeclined}
	h.in.Payment = PaymentRules{MaxAttempts: 2, RetryPause: time.Minute}
	h.selectAt(time.Minute, "4A")
	h.payAt(2*time.Minute, code)
	between := h.stateAt(2*time.Minute + 30*time.Second)
	final, ended := h.run()

	require.Equal(t, 2, between.MaxPaymentAttempts)
	require.Contains(t, between.Message, "Attempt 1 of 2")
	require.Equal(t, StatusFailed, final.Status)
	require.Contains(t, final.Message, "2 attempts")
	require.Len(t, h.pay.codes, 2)
	require.Equal(t, 3*time.Minute, ended, "the pause between attempts")
}

func TestNewStateShowsRules(t *testing.T) {
	require.Equal(t, 3, NewState(Input{}).MaxPaymentAttempts)
	require.Equal(t, 5, NewState(Input{Payment: PaymentRules{MaxAttempts: 5}}).MaxPaymentAttempts)
}
