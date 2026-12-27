package inventory

import (
	"errors"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"flight-booking/internal/errs"
)

const (
	TaskQueue = "flight-booking"

	UpdateHold    = "hold-seats"
	UpdateRelease = "release-seats"
	UpdateConfirm = "confirm-seats"
	QuerySeats    = "seats"
)

// Application error types that callers can match on.
const (
	ErrTypeSeatsUnavailable = "SeatsUnavailable"
	ErrTypeInvalidRequest   = "InvalidRequest"
	ErrTypeAlreadyConfirmed = "AlreadyConfirmed"
	ErrTypeNothingHeld      = "NothingHeld"
)

type HoldRequest struct {
	OrderID string   `json:"orderId"`
	Seats   []string `json:"seats"`
}

// WorkflowID returns the ID of the single workflow that owns a flight's seats.
func WorkflowID(flightID string) string { return "flight-" + flightID }

// FlightWorkflow is a long-running entity workflow owning one flight's seats.
// The handlers below never block, so each one runs to completion before the
// next starts, and two orders can never both win the same seat.
//
// It knows nothing about hold timeouts: each order owns its own timer and asks
// for a release when it expires.
func FlightWorkflow(ctx workflow.Context, inv Inventory) error {
	if err := workflow.SetQueryHandler(ctx, QuerySeats, func() ([]Seat, error) {
		return inv.Seats, nil
	}); err != nil {
		return errs.Wrapf(err, "query=%s", QuerySeats)
	}

	// The validator turns away a doomed request before it is written to history.
	if err := workflow.SetUpdateHandlerWithOptions(ctx, UpdateHold,
		func(_ workflow.Context, req HoldRequest) error {
			return errs.Wrapf(toAppError(inv.Hold(req.OrderID, req.Seats)), "order=%s seats=%v", req.OrderID, req.Seats)
		},
		workflow.UpdateHandlerOptions{
			Validator: func(req HoldRequest) error {
				return errs.Wrapf(toAppError(inv.CheckHold(req.OrderID, req.Seats)), "order=%s seats=%v", req.OrderID, req.Seats)
			},
		},
	); err != nil {
		return errs.Wrapf(err, "update=%s", UpdateHold)
	}

	if err := workflow.SetUpdateHandler(ctx, UpdateRelease,
		func(_ workflow.Context, orderID string) error {
			inv.Release(orderID)
			return nil
		},
	); err != nil {
		return errs.Wrapf(err, "update=%s", UpdateRelease)
	}

	if err := workflow.SetUpdateHandler(ctx, UpdateConfirm,
		func(_ workflow.Context, orderID string) error {
			return errs.Wrapf(toAppError(inv.Confirm(orderID)), "order=%s", orderID)
		},
	); err != nil {
		return errs.Wrapf(err, "update=%s", UpdateConfirm)
	}

	// History grows with every update. When the server says it is getting long,
	// start over with an empty history and carry the seats across.
	if err := workflow.Await(ctx, func() bool {
		return workflow.GetInfo(ctx).GetContinueAsNewSuggested() && workflow.AllHandlersFinished(ctx)
	}); err != nil {
		return err // a cancellation, which Temporal must see as it is
	}
	return workflow.NewContinueAsNewError(ctx, FlightWorkflow, inv)
}

// toAppError gives domain errors a stable type that survives the trip to the
// client. They are final answers, so retrying them is pointless.
func toAppError(err error) error {
	var unavailable *SeatsUnavailableError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &unavailable):
		return benign(err, ErrTypeSeatsUnavailable, unavailable.Seats)
	case errors.Is(err, ErrAlreadyConfirmed):
		return benign(err, ErrTypeAlreadyConfirmed)
	case errors.Is(err, ErrNothingHeld):
		return benign(err, ErrTypeNothingHeld)
	default:
		return benign(err, ErrTypeInvalidRequest)
	}
}

// benign errors are expected in normal use, so Temporal does not log them as
// failures.
func benign(err error, errType string, details ...any) error {
	return temporal.NewApplicationErrorWithOptions(err.Error(), errType, temporal.ApplicationErrorOptions{
		NonRetryable: true, Category: temporal.ApplicationErrorCategoryBenign, Details: details,
	})
}
