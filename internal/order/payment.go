package order

import (
	"fmt"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"flight-booking/internal/errs"
	"flight-booking/internal/payment"
)

// startPayment accepts a payment code and returns at once. The main workflow
// then runs the payment, and the customer follows it through the state.
func (this *order) startPayment(ctx workflow.Context, code string) (State, error) {
	// A seat change may be in progress; pay for its outcome.
	ctx, _ = workflow.NewDisconnectedContext(ctx)
	arrived := workflow.Now(ctx)
	_ = this.lock.Lock(ctx)
	defer this.lock.Unlock()

	if err := this.checkPayable(code, arrived); err != nil {
		return State{}, errs.Wrapf(err, "order=%s status=%s", this.in.OrderID, this.state.Status)
	}

	this.paymentCode = code
	this.state.Status = StatusPaying // also stops the timer
	this.state.ExpiresAt = nil
	this.state.Message = "Checking your payment code."
	workflow.GetLogger(ctx).Info("payment started", "cents", this.state.TotalCents)

	return this.state, nil
}

func (this *order) checkPayable(code string, arrived time.Time) error {
	if !payment.ValidCode(code) {
		return newError(ErrTypeInvalidCode, payment.ErrInvalidCode.Error())
	}

	if err := this.checkOpenAt(arrived); err != nil {
		return err
	}

	if this.state.Status == StatusCreated {
		return newError(ErrTypeNoSeats, "choose seats before paying")
	}

	return nil
}

// pay runs an accepted payment to its end. From here on, the seats stay held
// until the payment has either succeeded or failed.
func (this *order) pay(ctx workflow.Context) {
	if !this.validatePayment(ctx) {
		message := fmt.Sprintf("Payment failed after %s. You were not charged, and your seats were released.",
			attempts(this.in.Payment.MaxAttempts))
		this.close(ctx, StatusFailed, message)

		return
	}

	// The provider and the flight both ignore repeats, so these are retried
	// until they succeed or are refused for good.
	reliable := untilAnswered(ctx)

	charge := workflow.ExecuteActivity(reliable, activities.ChargePayment, this.in.OrderID, this.state.TotalCents)
	if err := charge.Get(ctx, nil); err != nil {
		workflow.GetLogger(ctx).Warn("charge refused", "error", err)
		this.close(ctx, StatusFailed, "Your payment was refused. You were not charged, and your seats were released.")

		return
	}

	confirmation := workflow.ExecuteActivity(reliable, activities.ConfirmSeats, this.in.FlightID, this.in.OrderID)
	if err := confirmation.Get(ctx, nil); err != nil {
		workflow.GetLogger(ctx).Error("paid seats could not be confirmed", "error", err)

		refund := workflow.ExecuteActivity(reliable, activities.RefundPayment, this.in.OrderID)
		if err := refund.Get(ctx, nil); err != nil {
			workflow.GetLogger(ctx).Error("refund failed", "error", err)
		}

		this.close(ctx, StatusFailed, "Your seats could not be confirmed, so your payment was refunded.")

		return
	}

	this.state.Status = StatusConfirmed
	this.state.Message = "Your booking is confirmed. Have a good flight!"

	// The booking stands even if the message cannot be sent.
	fewAttempts := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 10 * time.Second,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 5},
	})

	message := workflow.ExecuteActivity(fewAttempts, activities.SendConfirmation,
		this.in.OrderID, this.state.Seats, this.state.TotalCents)
	if err := message.Get(ctx, nil); err != nil {
		workflow.GetLogger(ctx).Warn("confirmation was not sent", "error", err)
	}
}

// validatePayment checks the code, trying as often as the rules allow. The
// loop is here, and not in a RetryPolicy, because Temporal hides the retries of
// an activity from its workflow, and the customer should see each attempt.
func (this *order) validatePayment(ctx workflow.Context) bool {
	rules := this.in.Payment
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: rules.ValidationTimeout,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 1},
	})

	for attempt := 1; ; attempt++ {
		this.state.PaymentAttempt = attempt

		validation := workflow.ExecuteActivity(ctx, activities.ValidatePayment, this.in.OrderID, this.paymentCode)

		err := validation.Get(ctx, nil)
		if err == nil {
			return true
		}

		workflow.GetLogger(ctx).Warn("payment attempt failed", "paymentAttempt", attempt, "error", err)

		if attempt == rules.MaxAttempts {
			return false
		}

		reason := "was declined"
		if temporal.IsTimeoutError(err) {
			reason = "timed out"
		}

		this.state.Message = fmt.Sprintf("Attempt %d of %d %s. Trying again.", attempt, rules.MaxAttempts, reason)
		_ = workflow.Sleep(ctx, rules.RetryPause)
	}
}

func attempts(n int) string {
	if n == 1 {
		return "1 attempt"
	}

	return fmt.Sprintf("%d attempts", n)
}
