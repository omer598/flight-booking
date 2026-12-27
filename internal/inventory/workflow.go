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
	if err := registerHandlers(ctx, &inv); err != nil {
		return errs.Wrapf(err, "seats=%d", len(inv.Seats))
	}

	// History grows with every update. When the server says it is getting long,
	// start over with an empty history and carry the seats across.
	historyIsLong := func() bool {
		return workflow.GetInfo(ctx).GetContinueAsNewSuggested() && workflow.AllHandlersFinished(ctx)
	}
	if err := workflow.Await(ctx, historyIsLong); err != nil {
		return err // a cancellation, which Temporal must see as it is
	}

	startOver := workflow.NewContinueAsNewError(ctx, FlightWorkflow, inv)

	return startOver
}

func registerHandlers(ctx workflow.Context, inv *Inventory) error {
	seats := func() ([]Seat, error) {
		return inv.Seats, nil
	}
	if err := workflow.SetQueryHandler(ctx, QuerySeats, seats); err != nil {
		return errs.Wrapf(err, "query=%s", QuerySeats)
	}

	// The validator turns away a doomed request before it is written to history.
	checkHold := func(req HoldRequest) error {
		err := inv.CheckHold(req.OrderID, req.Seats)

		return errs.Wrapf(toAppError(err), "order=%s seats=%v", req.OrderID, req.Seats)
	}
	hold := func(_ workflow.Context, req HoldRequest) error {
		err := inv.Hold(req.OrderID, req.Seats)

		return errs.Wrapf(toAppError(err), "order=%s seats=%v", req.OrderID, req.Seats)
	}
	holdOptions := workflow.UpdateHandlerOptions{Validator: checkHold}

	if err := workflow.SetUpdateHandlerWithOptions(ctx, UpdateHold, hold, holdOptions); err != nil {
		return errs.Wrapf(err, "update=%s", UpdateHold)
	}

	release := func(_ workflow.Context, orderID string) error {
		inv.Release(orderID)

		return nil
	}
	if err := workflow.SetUpdateHandler(ctx, UpdateRelease, release); err != nil {
		return errs.Wrapf(err, "update=%s", UpdateRelease)
	}

	confirm := func(_ workflow.Context, orderID string) error {
		err := inv.Confirm(orderID)

		return errs.Wrapf(toAppError(err), "order=%s", orderID)
	}
	if err := workflow.SetUpdateHandler(ctx, UpdateConfirm, confirm); err != nil {
		return errs.Wrapf(err, "update=%s", UpdateConfirm)
	}

	return nil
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
	options := temporal.ApplicationErrorOptions{
		NonRetryable: true, Category: temporal.ApplicationErrorCategoryBenign, Details: details,
	}
	appErr := temporal.NewApplicationErrorWithOptions(err.Error(), errType, options)

	return appErr
}
