package order

import (
	"cmp"
	"context"
	"errors"
	"sync"

	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"

	"flight-booking/internal/errs"
	"flight-booking/internal/inventory"
)

// TemporalFlights reaches flights through their workflows. The Go SDK cannot
// send an update from one workflow to another, so orders do it in an activity.
type TemporalFlights struct {
	Client client.Client

	// MaxUpdates is how many updates go to a flight at once; the rest queue here.
	// DefaultUpdatesPerFlight when zero. Temporal refuses more than 10 waiting
	// updates to one workflow, and the SDK then backs off for longer each time, so
	// an unlucky customer could wait for seconds while the flight is idle.
	MaxUpdates int

	places sync.Map // flight ID -> chan struct{}, which holds the updates under way
}

func (this *TemporalFlights) Hold(ctx context.Context, requestID, flightID, orderID string, seats []string) error {
	return this.update(ctx, requestID, flightID, inventory.UpdateHold,
		inventory.HoldRequest{OrderID: orderID, Seats: seats})
}

func (this *TemporalFlights) Release(ctx context.Context, requestID, flightID, orderID string) error {
	return this.update(ctx, requestID, flightID, inventory.UpdateRelease, orderID)
}

func (this *TemporalFlights) Confirm(ctx context.Context, requestID, flightID, orderID string) error {
	return this.update(ctx, requestID, flightID, inventory.UpdateConfirm, orderID)
}

func (this *TemporalFlights) update(ctx context.Context, requestID, flightID, name string, arg any) error {
	leave, err := this.enter(ctx, flightID)
	if err != nil {
		return errs.Wrapf(err, "request=%s flight=%s update=%s", requestID, flightID, name)
	}
	defer leave()
	err = this.send(ctx, client.UpdateWorkflowOptions{
		WorkflowID:   inventory.WorkflowID(flightID),
		UpdateID:     requestID, // the server runs a repeated ID only once
		UpdateName:   name,
		Args:         []any{arg},
		WaitForStage: client.WorkflowUpdateStageCompleted,
	})
	if _, ok := errors.AsType[*serviceerror.NotFound](err); ok {
		// No cause: it would become the innermost error, the one customers see.
		err = temporal.NewNonRetryableApplicationError("unknown flight "+flightID, ErrTypeFlightNotFound, nil)
	}
	return errs.Wrapf(err, "request=%s flight=%s update=%s arg=%+v", requestID, flightID, name, arg)
}

// enter waits for a place in the flight's queue. The caller must call leave.
func (this *TemporalFlights) enter(ctx context.Context, flightID string) (leave func(), err error) {
	value, _ := this.places.LoadOrStore(flightID, make(chan struct{}, cmp.Or(this.MaxUpdates, DefaultUpdatesPerFlight)))
	places := value.(chan struct{})
	select {
	case places <- struct{}{}:
		return func() { <-places }, nil
	case <-ctx.Done():
		return nil, errs.Wrapf(ctx.Err(), "flight=%s", flightID)
	}
}

func (this *TemporalFlights) send(ctx context.Context, options client.UpdateWorkflowOptions) error {
	handle, err := this.Client.UpdateWorkflow(ctx, options)
	if err != nil {
		return errs.Wrapf(err, "workflow=%s", options.WorkflowID)
	}
	return errs.Wrapf(handle.Get(ctx, nil), "workflow=%s", options.WorkflowID)
}
