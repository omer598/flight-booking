// Package booking is the client side of the workflows: it turns what a customer
// asks for into Temporal calls.
package booking

import (
	"context"
	"errors"
	"sync"
	"time"

	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"

	"flight-booking/internal/catalog"
	"flight-booking/internal/errs"
	"flight-booking/internal/inventory"
	"flight-booking/internal/order"
)

var ErrOrderNotFound = errors.New("order not found")

type Service struct {
	Client       client.Client
	Catalog      catalog.Source
	TaskQueue    string
	HoldDuration time.Duration      // order.DefaultHoldDuration when zero
	Payment      order.PaymentRules // order.DefaultPaymentRules where zero

	opened sync.Map // the IDs of flights known to have a workflow
}

func (this *Service) Flights(ctx context.Context) ([]catalog.Flight, error) {
	flights, err := this.Catalog.Flights(ctx)
	return flights, errs.Wrapf(err, "all flights")
}

// openFlight starts the workflow that owns the flight's seats, unless it was
// started before. From then on its seats are fixed, whatever the catalog says.
func (this *Service) openFlight(ctx context.Context, flight catalog.Flight) error {
	_, err := this.Client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID:        inventory.WorkflowID(flight.ID),
		TaskQueue: this.TaskQueue,
		// Starting over a flight that someone ended would sell its seats again.
		WorkflowIDReusePolicy: enums.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE,
	}, inventory.FlightWorkflow, inventory.New(flight.SeatIDs()))
	if err != nil {
		return errs.Wrapf(err, "flight=%s", flight.ID)
	}

	this.opened.Store(flight.ID, true)

	return nil
}

// Seats reads the catalog only for a flight that nobody has opened yet. Open
// pages ask every second, and must keep working when the catalog does not.
func (this *Service) Seats(ctx context.Context, flightID string) ([]inventory.Seat, error) {
	var seats []inventory.Seat

	err := this.query(ctx, inventory.WorkflowID(flightID), inventory.QuerySeats, &seats)
	if !isNotFound(err) {
		return seats, errs.Wrapf(err, "flight=%s", flightID)
	}

	flight, err := this.Catalog.Flight(ctx, flightID)
	if err != nil {
		return nil, errs.Wrapf(err, "flight=%s", flightID)
	}

	if err := this.openFlight(ctx, flight); err != nil {
		return nil, errs.Wrapf(err, "flight=%s", flightID)
	}

	err = this.query(ctx, inventory.WorkflowID(flightID), inventory.QuerySeats, &seats)

	return seats, errs.Wrapf(err, "flight=%s", flightID)
}

// CreateOrder starts an order under an ID that the caller has just made up. It
// returns once Temporal has recorded the order. It does not ask the new workflow
// for its state, which is known, because a busy worker may take seconds to get
// to it.
func (this *Service) CreateOrder(ctx context.Context, orderID, flightID string) (order.State, error) {
	flight, err := this.Catalog.Flight(ctx, flightID)
	if err != nil {
		return order.State{}, errs.Wrapf(err, "flight=%s", flightID)
	}

	if _, ok := this.opened.Load(flight.ID); !ok {
		if err := this.openFlight(ctx, flight); err != nil {
			return order.State{}, errs.Wrapf(err, "flight=%s", flightID)
		}
	}

	in := order.Input{
		OrderID:      orderID,
		FlightID:     flight.ID,
		FlightNumber: flight.Number,
		Fares:        flight.Fares,
		HoldDuration: this.HoldDuration,
		Payment:      this.Payment,
	}

	_, err = this.Client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID:        order.WorkflowID(in.OrderID),
		TaskQueue: this.TaskQueue,
	}, order.WorkflowName, in)
	if err != nil {
		return order.State{}, errs.Wrapf(err, "input=%+v", in)
	}

	created := order.NewState(in)

	return created, nil
}

func (this *Service) Order(ctx context.Context, orderID string) (order.State, error) {
	var state order.State

	err := this.query(ctx, order.WorkflowID(orderID), order.QueryState, &state)
	if isNotFound(err) {
		err = ErrOrderNotFound
	}

	return state, errs.Wrapf(err, "order=%s", orderID)
}

func (this *Service) SelectSeats(ctx context.Context, orderID string, seats []string) (order.State, error) {
	state, err := this.update(ctx, orderID, order.UpdateSelectSeats, seats)
	return state, errs.Wrapf(err, "order=%s seats=%v", orderID, seats)
}

func (this *Service) SelectBags(ctx context.Context, orderID string, bags map[string]int) (order.State, error) {
	state, err := this.update(ctx, orderID, order.UpdateSelectBags, bags)
	return state, errs.Wrapf(err, "order=%s bags=%v", orderID, bags)
}

// Pay leaves the code out of its errors, which are logged.
func (this *Service) Pay(ctx context.Context, orderID, code string) (order.State, error) {
	state, err := this.update(ctx, orderID, order.UpdatePay, code)
	return state, errs.Wrapf(err, "order=%s", orderID)
}

func (this *Service) query(ctx context.Context, workflowID, name string, result any) error {
	value, err := this.Client.QueryWorkflow(ctx, workflowID, "", name)
	if err != nil {
		return errs.Wrapf(err, "workflow=%s query=%s", workflowID, name)
	}

	err = value.Get(result)

	return errs.Wrapf(err, "workflow=%s query=%s", workflowID, name)
}

func (this *Service) update(ctx context.Context, orderID, name string, arg any) (order.State, error) {
	state, err := this.sendUpdate(ctx, orderID, name, arg)
	if !isNotFound(err) {
		return state, errs.Wrapf(err, "order=%s update=%s", orderID, name)
	}
	// Temporal gives the same answer for an order that ended and for one that
	// never existed, but only the first can still be queried.
	ended, err := this.Order(ctx, orderID)
	if err != nil {
		return order.State{}, errs.Wrapf(err, "order=%s update=%s", orderID, name)
	}

	err = temporal.NewNonRetryableApplicationError(
		"the order can no longer be changed: "+string(ended.Status), order.ErrTypeOrderClosed, nil)

	return order.State{}, errs.Wrapf(err, "order=%s update=%s", orderID, name)
}

func (this *Service) sendUpdate(ctx context.Context, orderID, name string, arg any) (order.State, error) {
	handle, err := this.Client.UpdateWorkflow(ctx, client.UpdateWorkflowOptions{
		WorkflowID:   order.WorkflowID(orderID),
		UpdateName:   name,
		Args:         []any{arg},
		WaitForStage: client.WorkflowUpdateStageCompleted,
	})
	if err != nil {
		return order.State{}, errs.Wrapf(err, "order=%s update=%s", orderID, name)
	}

	var state order.State

	err = handle.Get(ctx, &state)

	return state, errs.Wrapf(err, "order=%s update=%s", orderID, name)
}

func isNotFound(err error) bool {
	var notFound *serviceerror.NotFound
	return errors.As(err, &notFound)
}
