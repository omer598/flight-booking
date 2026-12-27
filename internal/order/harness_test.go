package order

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	sdklog "go.temporal.io/sdk/log"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"

	"flight-booking/internal/catalog"
	"flight-booking/internal/inventory"
)

const (
	me    = "order-1"
	other = "order-2"
)

var testFares = catalog.Fares{
	Cabins: []catalog.Cabin{{Name: "Economy", FirstRow: 4, LastRow: 4, SeatPriceCents: 10000}, {Name: "Rear", FirstRow: 5, LastRow: 5, SeatPriceCents: 7000}},
	Bags:   []catalog.Bag{{ID: "cabin", Name: "Cabin bag", PriceCents: 2500, MaxPerSeat: 1}, {ID: "checked", Name: "Checked bag", PriceCents: 4000, MaxPerSeat: 2}},
}

// fakeFlights applies the real seat rules in memory.
type fakeFlights struct {
	mu         sync.Mutex
	inv        inventory.Inventory
	holdErrors []error // returned by the next holds, after they took effect
	requestIDs []string
	loseSeats  bool // makes Confirm fail for good
}

func (this *fakeFlights) Confirm(_ context.Context, _, _, orderID string) error {
	this.mu.Lock()
	defer this.mu.Unlock()

	if this.loseSeats {
		return temporal.NewNonRetryableApplicationError("no seats", inventory.ErrTypeNothingHeld, nil)
	}

	return this.inv.Confirm(orderID)
}

// fakePayments accepts everything unless told otherwise. It also notifies.
type fakePayments struct {
	mu             sync.Mutex
	validateErrors []error // returned by the next validations
	chargeErrors   []error // returned by the next charges, after they took effect
	refuseCharge   bool
	notifyErr      error

	codes    []string
	charged  map[string]int64
	refunded []string
	notified []string
}

func pop(errs *[]error) error {
	if len(*errs) == 0 {
		return nil
	}

	err := (*errs)[0]
	*errs = (*errs)[1:]

	return err
}

func (this *fakePayments) Validate(_ context.Context, code string) error {
	this.mu.Lock()
	defer this.mu.Unlock()

	this.codes = append(this.codes, code)

	return pop(&this.validateErrors)
}

func (this *fakePayments) Charge(_ context.Context, orderID string, cents int64) error {
	this.mu.Lock()
	defer this.mu.Unlock()

	if this.refuseCharge {
		return temporal.NewNonRetryableApplicationError("card refused", "ChargeRefused", nil)
	}

	this.charged[orderID] = cents

	return pop(&this.chargeErrors)
}

func (this *fakePayments) Refund(_ context.Context, orderID string) error {
	this.mu.Lock()
	defer this.mu.Unlock()

	this.refunded = append(this.refunded, orderID)

	return nil
}

func (this *fakePayments) SendConfirmation(_ context.Context, orderID string, _ []string, _ int64) error {
	this.mu.Lock()
	defer this.mu.Unlock()

	this.notified = append(this.notified, orderID)

	return this.notifyErr
}

func (this *fakeFlights) Hold(_ context.Context, requestID, _, orderID string, seats []string) error {
	this.mu.Lock()
	defer this.mu.Unlock()

	this.requestIDs = append(this.requestIDs, requestID)
	if err := this.inv.Hold(orderID, seats); err != nil {
		return temporal.NewNonRetryableApplicationError(err.Error(), inventory.ErrTypeSeatsUnavailable, nil)
	}

	if len(this.holdErrors) > 0 {
		err := this.holdErrors[0]
		this.holdErrors = this.holdErrors[1:]

		return err
	}

	return nil
}

func (this *fakeFlights) Release(_ context.Context, _, _, orderID string) error {
	this.mu.Lock()
	defer this.mu.Unlock()

	this.inv.Release(orderID)

	return nil
}

func (this *fakeFlights) seat(id string) inventory.Seat {
	this.mu.Lock()
	defer this.mu.Unlock()

	for _, seat := range this.inv.Seats {
		if seat.ID == id {
			return seat
		}
	}

	return inventory.Seat{}
}

// outcome records how an update ended.
type outcome struct {
	done bool
	err  error
}

func (this *outcome) Accept()          {}
func (this *outcome) Reject(err error) { this.done, this.err = true, err }
func (this *outcome) Complete(_ any, err error) {
	this.done, this.err = true, err
}

func (this *outcome) requireOK(t *testing.T) {
	t.Helper()
	require.True(t, this.done, "update did not finish")
	require.NoError(t, this.err)
}

func (this *outcome) requireError(t *testing.T, errType string) {
	t.Helper()
	require.True(t, this.done, "update did not finish")

	var appErr *temporal.ApplicationError
	require.ErrorAs(t, this.err, &appErr)
	require.Equal(t, errType, appErr.Type())
}

// harness schedules what a customer does at given times on a virtual clock.
type harness struct {
	t       *testing.T
	env     *testsuite.TestWorkflowEnvironment
	flights *fakeFlights
	pay     *fakePayments
	logs    *bytes.Buffer
	start   time.Time
	in      Input
}

func newHarness(t *testing.T) *harness {
	var suite testsuite.WorkflowTestSuite

	logs := &bytes.Buffer{}
	suite.SetLogger(sdklog.NewStructuredLogger(slog.New(
		slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))))
	h := &harness{
		t:       t,
		env:     suite.NewTestWorkflowEnvironment(),
		flights: &fakeFlights{inv: inventory.New([]string{"4A", "4B", "5C"})},
		logs:    logs,
		pay:     &fakePayments{charged: map[string]int64{}},
		start:   time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC),
		in:      Input{OrderID: me, FlightID: "LY1", Fares: testFares},
	}
	h.env.SetStartTime(h.start)
	h.env.RegisterActivity(&Activities{Flights: h.flights, Payments: h.pay, Notifier: h.pay})

	return h
}

func (this *harness) at(when time.Duration, do func()) {
	this.env.RegisterDelayedCallback(do, when)
}

func (this *harness) selectAt(when time.Duration, seats ...string) *outcome {
	result := &outcome{}

	this.at(when, func() { this.env.UpdateWorkflow(UpdateSelectSeats, "", result, seats) })

	return result
}

func (this *harness) bagsAt(when time.Duration, bags map[string]int) *outcome {
	result := &outcome{}

	this.at(when, func() { this.env.UpdateWorkflow(UpdateSelectBags, "", result, bags) })

	return result
}

func (this *harness) payAt(when time.Duration, code string) *outcome {
	result := &outcome{}

	this.at(when, func() { this.env.UpdateWorkflow(UpdatePay, "", result, code) })

	return result
}

// stateAt reads the state at a time; the result is filled in once run returns.
func (this *harness) stateAt(when time.Duration) *State {
	state := &State{}

	this.at(when, func() { *state = this.state() })

	return state
}

func (this *harness) state() State {
	value, err := this.env.QueryWorkflow(QueryState)
	require.NoError(this.t, err)

	var state State
	require.NoError(this.t, value.Get(&state))

	return state
}

// run plays the schedule and returns the final state and when the order ended.
func (this *harness) run() (State, time.Duration) {
	this.t.Helper()
	this.env.ExecuteWorkflow(Workflow, this.in)
	require.True(this.t, this.env.IsWorkflowCompleted())
	require.NoError(this.t, this.env.GetWorkflowError())

	var final State
	require.NoError(this.t, this.env.GetWorkflowResult(&final))

	return final, this.env.Now().Sub(this.start)
}

var errLostReply = errors.New("reply lost")
