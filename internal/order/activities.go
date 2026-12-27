package order

import (
	"context"
	"errors"

	"go.temporal.io/sdk/activity"

	"flight-booking/internal/errs"
	"flight-booking/internal/payment"
)

// Flights changes the seats an order has on a flight. requestID is the same on
// every retry of a request, so that a retry can be recognized as a repeat.
type Flights interface {
	Hold(ctx context.Context, requestID, flightID, orderID string, seats []string) error
	Release(ctx context.Context, requestID, flightID, orderID string) error
	Confirm(ctx context.Context, requestID, flightID, orderID string) error
}

// Payments is the payment provider. Charge and Refund act at most once per
// order, however often they are called.
type Payments interface {
	Validate(ctx context.Context, code string) error
	Charge(ctx context.Context, orderID string, cents int64) error
	Refund(ctx context.Context, orderID string) error
}

type Notifier interface {
	SendConfirmation(ctx context.Context, orderID string, seats []string, cents int64) error
}

type Activities struct {
	Flights  Flights
	Payments Payments
	Notifier Notifier
}

func (this *Activities) HoldSeats(ctx context.Context, flightID, orderID string, seats []string) error {
	err := this.Flights.Hold(ctx, requestID(ctx), flightID, orderID, seats)
	return errs.Wrapf(err, "flight=%s order=%s seats=%v", flightID, orderID, seats)
}

func (this *Activities) ReleaseSeats(ctx context.Context, flightID, orderID string) error {
	err := this.Flights.Release(ctx, requestID(ctx), flightID, orderID)
	return errs.Wrapf(err, "flight=%s order=%s", flightID, orderID)
}

func (this *Activities) ConfirmSeats(ctx context.Context, flightID, orderID string) error {
	err := this.Flights.Confirm(ctx, requestID(ctx), flightID, orderID)
	return errs.Wrapf(err, "flight=%s order=%s", flightID, orderID)
}

// ValidatePayment leaves the code out of its errors, which are logged and stored.
func (this *Activities) ValidatePayment(ctx context.Context, orderID, code string) error {
	err := this.Payments.Validate(ctx, code)
	if errors.Is(err, payment.ErrDeclined) {
		err = newError(ErrTypePaymentDeclined, err.Error())
	}

	return errs.Wrapf(err, "order=%s", orderID)
}

func (this *Activities) ChargePayment(ctx context.Context, orderID string, cents int64) error {
	err := this.Payments.Charge(ctx, orderID, cents)

	return errs.Wrapf(err, "order=%s cents=%d", orderID, cents)
}

func (this *Activities) RefundPayment(ctx context.Context, orderID string) error {
	err := this.Payments.Refund(ctx, orderID)

	return errs.Wrapf(err, "order=%s", orderID)
}

func (this *Activities) SendConfirmation(ctx context.Context, orderID string, seats []string, cents int64) error {
	err := this.Notifier.SendConfirmation(ctx, orderID, seats, cents)
	return errs.Wrapf(err, "order=%s seats=%v cents=%d", orderID, seats, cents)
}

func requestID(ctx context.Context) string {
	info := activity.GetInfo(ctx)
	return info.WorkflowExecution.RunID + "/" + info.ActivityID
}
