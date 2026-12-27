package api

import (
	"context"
	"errors"
	"net/http"

	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"

	"flight-booking/internal/booking"
	"flight-booking/internal/catalog"
	"flight-booking/internal/errs"
	"flight-booking/internal/inventory"
	"flight-booking/internal/order"
)

// problem is the error body that clients receive.
type problem struct {
	status  int
	Code    string   `json:"code"`
	Message string   `json:"message"`
	Seats   []string `json:"seats,omitempty"` // the seats that were taken
}

func (this *problem) Error() string { return this.Message }

func badRequest(message string) error {
	invalid := &problem{status: http.StatusBadRequest, Code: inventory.ErrTypeInvalidRequest, Message: message}

	return invalid
}

// statusByType lists the workflow errors that are safe to show to customers.
var statusByType = map[string]int{
	inventory.ErrTypeInvalidRequest:   http.StatusBadRequest,
	inventory.ErrTypeSeatsUnavailable: http.StatusConflict,
	order.ErrTypeInvalidCode:          http.StatusBadRequest,
	order.ErrTypeFlightNotFound:       http.StatusNotFound,
	order.ErrTypeNoSeats:              http.StatusConflict,
	order.ErrTypeOrderClosed:          http.StatusConflict,
	order.ErrTypePaymentInProgress:    http.StatusConflict,
}

// toProblem keeps only what a customer may see. The context that errs.Wrapf added
// is for the log.
func toProblem(err error) *problem {
	var (
		known         *problem
		root          = errs.Root(err)
		updateTimeout *client.WorkflowUpdateServiceTimeoutOrCanceledError
		deadline      *serviceerror.DeadlineExceeded
		unavailable   *serviceerror.Unavailable
		noWorker      *serviceerror.FailedPrecondition
	)

	switch {
	case errors.As(err, &known):
		return known
	case errors.Is(err, booking.ErrOrderNotFound):
		orderNotFound := &problem{status: http.StatusNotFound, Code: "OrderNotFound", Message: booking.ErrOrderNotFound.Error()}

		return orderNotFound
	case errors.Is(err, catalog.ErrFlightNotFound):
		flightNotFound := &problem{status: http.StatusNotFound, Code: order.ErrTypeFlightNotFound, Message: catalog.ErrFlightNotFound.Error()}

		return flightNotFound
	case root != nil && statusByType[root.Type()] != 0:
		refused := &problem{status: statusByType[root.Type()], Code: root.Type(), Message: root.Message()}
		if root.Type() == inventory.ErrTypeSeatsUnavailable {
			_ = root.Details(&refused.Seats) // the message still names the seats
		}

		return refused
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &updateTimeout), errors.As(err, &deadline):
		timeout := &problem{
			status: http.StatusGatewayTimeout, Code: "Timeout",
			Message: "This is taking longer than usual. Your request may still go through.",
		}

		return timeout
	case errors.Is(err, catalog.ErrUnavailable), errors.As(err, &unavailable), errors.As(err, &noWorker):
		notAvailable := &problem{
			status: http.StatusServiceUnavailable, Code: "Unavailable",
			Message: "Booking is unavailable right now. Please try again.",
		}

		return notAvailable
	default:
		internal := &problem{status: http.StatusInternalServerError, Code: "Internal", Message: "Something went wrong."}

		return internal
	}
}
