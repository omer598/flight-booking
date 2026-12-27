//go:build IntegrationTests

package booking

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"flight-booking/internal/catalog"
	"flight-booking/internal/errs"
	"flight-booking/internal/inventory"
	"flight-booking/internal/order"
	"flight-booking/internal/payment"
	"flight-booking/internal/safe"
	"flight-booking/internal/temporaltest"
)

const code = "12345"

// TestIntegration runs orders and flights together on a real Temporal server,
// and breaks things between them. The HTTP side is tested in package api.
func TestIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)
	c := temporaltest.StartServer(t)

	tests := map[string]struct {
		hold time.Duration // the usual 15 minutes when zero
		run  func(*testing.T, *system)
	}{
		"sold seats survive a server restart":  {0, testSoldSeatsSurviveReopening},
		"changing seats restarts the timer":    {3 * time.Second, testChangeRestartsTimer},
		"payment outlives the hold":            {2 * time.Second, testPaymentOutlivesHold},
		"concurrent payments charge once":      {0, testConcurrentPayments},
		"a lost hold reply holds once":         {0, testLostHoldReply},
		"a lost charge reply charges once":     {0, testLostChargeReply},
		"seats lost during payment are repaid": {0, testLostSeatsAreRefunded},
		"worker dies during payment":           {0, testWorkerDiesDuringPayment},
		"cancelling releases the seats":        {0, testCancel},
		"unknown flight is refused at once":    {0, testUnknownFlight},
		"errors keep their type and origin":    {0, testErrors},
		"opening an order needs no worker":     {0, testOpenWithoutWorker},
		"bags are charged with the seats":      {0, testBags},
		"a new price spares open orders":       {0, testPriceChange},
		"open orders outlive the catalog":      {0, testCatalogDown},
		"an ended flight is not sold again":    {0, testEndedFlight},
	}

	n := 0
	for name, tt := range tests {
		n++
		flight := catalog.Flight{ID: fmt.Sprintf("T%d", n), Fares: testFares(10000)}

		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tt.run(t, newSystem(t, ctx, c, flight, tt.hold))
		})
	}
}

// system is a booking service with a flight, a task queue and a worker of its
// own. The hooks let a test interfere; set them before the first order.
type system struct {
	*Service
	ctx      context.Context
	flight   string
	worker   worker.Worker
	payments payment.InMemory

	afterHold  func() error // replaces the reply of a hold that was made
	validate   func(context.Context) error
	afterCharg func() error // replaces the reply of a charge that was made
}

func testFares(seatCents int64) catalog.Fares {
	return catalog.Fares{
		Cabins: []catalog.Cabin{{Name: "Economy", FirstRow: 1, LastRow: 1, SeatPriceCents: seatCents}},
		Bags:   []catalog.Bag{{ID: "checked", Name: "Checked bag", PriceCents: 4000, MaxPerSeat: 2}},
	}
}

func newSystem(t *testing.T, ctx context.Context, c client.Client, flight catalog.Flight, hold time.Duration) *system {
	t.Helper()

	s := &system{
		Service: &Service{Client: c, Catalog: catalog.Memory{flight}, TaskQueue: flight.ID, HoldDuration: hold},
		ctx:     ctx,
		flight:  flight.ID,
	}
	s.startWorker(t)
	t.Cleanup(func() { s.worker.Stop() })

	return s
}

func (this *system) startWorker(t *testing.T) {
	t.Helper()
	require.NoError(t, this.runWorker())
}

// runWorker is startWorker for other goroutines, which must not end the test.
func (this *system) runWorker() error {
	this.worker = worker.New(this.Client, this.TaskQueue, worker.Options{})
	this.worker.RegisterWorkflow(inventory.FlightWorkflow)
	registerOrder(this.worker)
	this.worker.RegisterActivity(&order.Activities{
		Flights:  flights{&order.TemporalFlights{Client: this.Client}, this},
		Payments: payments{&this.payments, this},
		Notifier: order.LogNotifier{},
	})

	return this.worker.Start()
}

func registerOrder(r interface {
	RegisterWorkflowWithOptions(any, workflow.RegisterOptions)
}) {
	r.RegisterWorkflowWithOptions(order.Workflow, workflow.RegisterOptions{Name: order.WorkflowName})
}

type flights struct {
	*order.TemporalFlights
	system *system
}

func (this flights) Hold(ctx context.Context, requestID, flightID, orderID string, seats []string) error {
	err := this.TemporalFlights.Hold(ctx, requestID, flightID, orderID, seats)
	if err == nil && this.system.afterHold != nil {
		err = this.system.afterHold()
	}

	return err
}

type payments struct {
	*payment.InMemory
	system *system
}

func (this payments) Validate(ctx context.Context, code string) error {
	if this.system.validate != nil {
		return this.system.validate(ctx)
	}

	return this.InMemory.Validate(ctx, code)
}

func (this payments) Charge(ctx context.Context, orderID string, cents int64) error {
	err := this.InMemory.Charge(ctx, orderID, cents)
	if err == nil && this.system.afterCharg != nil {
		err = this.system.afterCharg()
	}

	return err
}

// failOnce returns a function that fails the first time only, and its number of calls.
func failOnce() (func() error, *atomic.Int32) {
	var calls atomic.Int32

	return func() error {
		if calls.Add(1) == 1 {
			return errors.New("the reply was lost")
		}

		return nil
	}, &calls
}

// newOrder also checks, when the test ends, that the order's history replays.
func (this *system) newOrder(t *testing.T, seats ...string) string {
	t.Helper()

	created, err := this.CreateOrder(this.ctx, uuid.NewString(), this.flight)
	require.NoError(t, err)
	require.Equal(t, order.StatusCreated, created.Status)
	t.Cleanup(func() {
		temporaltest.RequireReplay(t, this.ctx, this.Client, order.WorkflowID(created.OrderID),
			func(r worker.WorkflowReplayer) { registerOrder(r) })
	})

	if len(seats) > 0 {
		held, err := this.SelectSeats(this.ctx, created.OrderID, seats)
		require.NoError(t, err)
		require.Equal(t, order.StatusHeld, held.Status)
	}

	return created.OrderID
}

func (this *system) startPayment(t *testing.T, orderID string) {
	t.Helper()

	paying, err := this.Pay(this.ctx, orderID, code)
	require.NoError(t, err)
	require.Equal(t, order.StatusPaying, paying.Status)
}

func (this *system) waitFor(t *testing.T, orderID string, status order.Status) order.State {
	t.Helper()

	var last order.State

	require.Eventually(t, func() bool {
		var err error

		last, err = this.Order(this.ctx, orderID)

		return err == nil && last.Status == status
	}, 30*time.Second, 50*time.Millisecond, "never became %s", status)

	return last
}

func (this *system) requireSeat(t *testing.T, id string, status inventory.SeatStatus, orderID string) {
	t.Helper()

	seats, err := this.Seats(this.ctx, this.flight)
	require.NoError(t, err)

	for _, seat := range seats {
		if seat.ID == id {
			require.Equal(t, status, seat.Status)
			require.Equal(t, orderID, seat.OrderID)

			return
		}
	}

	t.Fatalf("no seat %s", id)
}

// acceptedUpdates counts the changes written to the flight's history.
func (this *system) acceptedUpdates(t *testing.T) int {
	t.Helper()

	n := 0

	events := this.Client.GetWorkflowHistory(this.ctx, inventory.WorkflowID(this.flight), "", false,
		enums.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	for events.HasNext() {
		event, err := events.Next()
		require.NoError(t, err)

		if event.GetEventType() == enums.EVENT_TYPE_WORKFLOW_EXECUTION_UPDATE_ACCEPTED {
			n++
		}
	}

	return n
}

func testSoldSeatsSurviveReopening(t *testing.T, s *system) {
	id := s.newOrder(t, "1A")
	s.startPayment(t, id)
	s.waitFor(t, id, order.StatusConfirmed)

	restarted := &Service{Client: s.Client, Catalog: s.Catalog, TaskQueue: s.TaskQueue}
	_, err := restarted.CreateOrder(s.ctx, uuid.NewString(), s.flight)
	require.NoError(t, err)
	s.requireSeat(t, "1A", inventory.SeatSold, id)
	require.EqualValues(t, 10000, s.payments.Charged(id))
}

func testChangeRestartsTimer(t *testing.T, s *system) {
	id := s.newOrder(t, "1A")
	first, err := s.Order(s.ctx, id)
	require.NoError(t, err)

	time.Sleep(1500 * time.Millisecond)

	second, err := s.SelectSeats(s.ctx, id, []string{"1B"})
	require.NoError(t, err)
	require.WithinDuration(t, time.Now().Add(3*time.Second), *second.ExpiresAt, time.Second)
	s.requireSeat(t, "1A", inventory.SeatAvailable, "")

	time.Sleep(time.Until(first.ExpiresAt.Add(300 * time.Millisecond)))
	s.requireSeat(t, "1B", inventory.SeatHeld, id)

	s.waitFor(t, id, order.StatusExpired)
	require.False(t, time.Now().Before(*second.ExpiresAt), "expired early")
	s.requireSeat(t, "1B", inventory.SeatAvailable, "")
}

// The hold ends while the code is being checked. The customer keeps the seats.
func testPaymentOutlivesHold(t *testing.T, s *system) {
	var seatDuring atomic.Value

	s.validate = func(ctx context.Context) error {
		time.Sleep(3 * time.Second)

		seats, err := s.Seats(ctx, s.flight)
		if err == nil {
			seatDuring.Store(seats[0].Status)
		}

		return err
	}
	id := s.newOrder(t, "1A")
	s.startPayment(t, id)
	s.waitFor(t, id, order.StatusConfirmed)
	require.Equal(t, inventory.SeatHeld, seatDuring.Load())
	s.requireSeat(t, "1A", inventory.SeatSold, id)
}

func testConcurrentPayments(t *testing.T, s *system) {
	// The payment stays in progress until every request has its answer.
	answered := make(chan struct{})

	var validations atomic.Int32

	s.validate = func(context.Context) error {
		validations.Add(1)
		<-answered

		return nil
	}
	id := s.newOrder(t, "1A")

	results := make([]error, 10)

	var wg sync.WaitGroup
	for i := range results {
		wg.Go(func() {
			results[i] = safe.Call(func() error {
				_, err := s.Pay(s.ctx, id, code)
				return err
			})
		})
	}

	wg.Wait()
	close(answered)

	accepted := 0

	for _, err := range results {
		if err == nil {
			accepted++
			continue
		}

		require.NotNil(t, errs.Root(err), "%v", err)
		require.Equal(t, order.ErrTypePaymentInProgress, errs.Root(err).Type())
	}

	require.Equal(t, 1, accepted)
	s.waitFor(t, id, order.StatusConfirmed)
	require.EqualValues(t, 1, validations.Load())
	require.EqualValues(t, 10000, s.payments.Charged(id))
}

// The flight made the hold, but the order's activity never heard. Temporal runs
// the activity again, and the flight recognizes the request.
func testLostHoldReply(t *testing.T, s *system) {
	lost, calls := failOnce()
	s.afterHold = lost
	id := s.newOrder(t, "1A", "1B")

	require.EqualValues(t, 2, calls.Load())
	require.Equal(t, 1, s.acceptedUpdates(t))
	s.requireSeat(t, "1A", inventory.SeatHeld, id)
}

func testLostChargeReply(t *testing.T, s *system) {
	lost, calls := failOnce()
	s.afterCharg = lost
	id := s.newOrder(t, "1A")
	s.startPayment(t, id)
	s.waitFor(t, id, order.StatusConfirmed)

	require.EqualValues(t, 2, calls.Load())
	require.EqualValues(t, 10000, s.payments.Charged(id))
}

// Should not happen, but money is involved: the seats vanish before they are sold.
func testLostSeatsAreRefunded(t *testing.T, s *system) {
	var (
		id      string
		charged atomic.Bool
	)

	s.afterCharg = func() error {
		charged.Store(true)
		return (&order.TemporalFlights{Client: s.Client}).Release(s.ctx, "operator", s.flight, id)
	}
	id = s.newOrder(t, "1A")
	s.startPayment(t, id)
	final := s.waitFor(t, id, order.StatusFailed)

	require.True(t, charged.Load())
	require.Zero(t, s.payments.Charged(id))
	require.Contains(t, final.Message, "refunded")
	s.requireSeat(t, "1A", inventory.SeatAvailable, "")
}

func testWorkerDiesDuringPayment(t *testing.T, s *system) {
	started := make(chan struct{})

	var calls atomic.Int32

	s.validate = func(ctx context.Context) error {
		if calls.Add(1) > 1 {
			return nil
		}

		close(started)
		<-ctx.Done()

		return ctx.Err()
	}
	id := s.newOrder(t, "1A")
	s.startPayment(t, id)
	<-started
	s.worker.Stop()
	s.startWorker(t)

	final := s.waitFor(t, id, order.StatusConfirmed)
	require.Equal(t, 2, final.PaymentAttempt)
	require.EqualValues(t, 10000, s.payments.Charged(id))
	s.requireSeat(t, "1A", inventory.SeatSold, id)
}

func testCancel(t *testing.T, s *system) {
	id := s.newOrder(t, "1A")
	require.NoError(t, s.Client.CancelWorkflow(s.ctx, order.WorkflowID(id), ""))
	s.waitFor(t, id, order.StatusCancelled)
	s.requireSeat(t, "1A", inventory.SeatAvailable, "")
}

// An order for a flight with no workflow must get an answer, not retry forever.
func testUnknownFlight(t *testing.T, s *system) {
	created, err := s.CreateOrder(s.ctx, uuid.NewString(), s.flight)
	require.NoError(t, err)
	require.NoError(t, s.Client.TerminateWorkflow(s.ctx, inventory.WorkflowID(s.flight), "", "test"))

	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()

	_, err = s.SelectSeats(ctx, created.OrderID, []string{"1A"})
	require.NotNil(t, errs.Root(err), "%v", err)
	require.Equal(t, order.ErrTypeFlightNotFound, errs.Root(err).Type())
}

// The error crosses three processes: flight, activity, client.
func testErrors(t *testing.T, s *system) {
	s.newOrder(t, "1A")
	id := s.newOrder(t, "1C")

	_, err := s.SelectSeats(s.ctx, id, []string{"1A", "1B"})
	root := errs.Root(err)
	require.NotNil(t, root, "%v", err)
	require.Equal(t, inventory.ErrTypeSeatsUnavailable, root.Type())

	var taken []string
	require.NoError(t, root.Details(&taken))
	require.Equal(t, []string{"1A"}, taken)

	for _, want := range []string{"inventory.registerHandlers", "order.(*Activities).HoldSeats", "booking.(*Service).SelectSeats",
		"order=" + id, "seats=[1A 1B]"} {
		require.ErrorContains(t, err, want)
	}

	_, err = s.Pay(s.ctx, id, "98x76")
	require.NotNil(t, errs.Root(err), "%v", err)
	require.Equal(t, order.ErrTypeInvalidCode, errs.Root(err).Type())
	require.NotContains(t, err.Error(), "98x76")

	const nobody = "3f0e9f4e-6d1c-4d63-9d3c-0d5a3c1b2a11"

	_, err = s.Order(s.ctx, nobody)
	require.ErrorIs(t, err, ErrOrderNotFound)
	_, err = s.SelectSeats(s.ctx, nobody, []string{"1A"})
	require.ErrorIs(t, err, ErrOrderNotFound)
	_, err = s.CreateOrder(s.ctx, uuid.NewString(), "nope")
	require.ErrorIs(t, err, catalog.ErrFlightNotFound)
}

// A new order's state is known in advance, so customers need not wait for a busy
// worker to report it. What they are told must be what the workflow says later.
func testOpenWithoutWorker(t *testing.T, s *system) {
	s.worker.Stop()

	ctx, cancel := context.WithTimeout(s.ctx, 3*time.Second)
	defer cancel()

	created, err := s.CreateOrder(ctx, uuid.NewString(), s.flight)
	require.NoError(t, err)

	s.startWorker(t)
	require.NoError(t, s.patiently(func() error {
		state, err := s.Order(s.ctx, created.OrderID)
		if err == nil {
			require.Equal(t, state, created)
		}

		return err
	}))
	_, err = s.SelectSeats(s.ctx, created.OrderID, []string{"1A"})
	require.NoError(t, err)
}

func testBags(t *testing.T, s *system) {
	id := s.newOrder(t, "1A", "1B")
	state, err := s.SelectBags(s.ctx, id, map[string]int{"checked": 3})
	require.NoError(t, err)
	require.EqualValues(t, 2*10000+3*4000, state.TotalCents)

	_, err = s.SelectBags(s.ctx, id, map[string]int{"checked": 5})
	require.True(t, refused(err, inventory.ErrTypeInvalidRequest), "%v", err)

	s.startPayment(t, id)
	require.Equal(t, map[string]int{"checked": 3}, s.waitFor(t, id, order.StatusConfirmed).Bags)
	require.EqualValues(t, 32000, s.payments.Charged(id))
}

// A customer pays the prices they saw when they started.
func testPriceChange(t *testing.T, s *system) {
	early := s.newOrder(t)
	s.Catalog = catalog.Memory{{ID: s.flight, Fares: testFares(99900)}}
	late := s.newOrder(t, "1B")
	state, err := s.SelectSeats(s.ctx, early, []string{"1A"})
	require.NoError(t, err)
	require.EqualValues(t, 10000, state.TotalCents)
	state, err = s.Order(s.ctx, late)
	require.NoError(t, err)
	require.EqualValues(t, 99900, state.TotalCents)
}

type brokenCatalog struct{}

func (brokenCatalog) Flights(context.Context) ([]catalog.Flight, error) {
	return nil, catalog.ErrUnavailable
}
func (brokenCatalog) Flight(context.Context, string) (catalog.Flight, error) {
	return catalog.Flight{}, catalog.ErrUnavailable
}

func testCatalogDown(t *testing.T, s *system) {
	id := s.newOrder(t, "1A")
	s.Catalog = brokenCatalog{}
	_, err := s.CreateOrder(s.ctx, uuid.NewString(), s.flight)
	require.ErrorIs(t, err, catalog.ErrUnavailable)

	_, err = s.SelectSeats(s.ctx, id, []string{"1A", "1B"})
	require.NoError(t, err)
	s.requireSeat(t, "1B", inventory.SeatHeld, id)
	s.startPayment(t, id)
	s.waitFor(t, id, order.StatusConfirmed)
}

// Its seats would all be free again, although some are sold.
func testEndedFlight(t *testing.T, s *system) {
	s.newOrder(t, "1A")
	require.NoError(t, s.Client.TerminateWorkflow(s.ctx, inventory.WorkflowID(s.flight), "", "test"))
	restarted := &Service{Client: s.Client, Catalog: s.Catalog, TaskQueue: s.TaskQueue}
	created, err := restarted.CreateOrder(s.ctx, uuid.NewString(), s.flight)
	require.NoError(t, err)
	_, err = restarted.SelectSeats(s.ctx, created.OrderID, []string{"1A"})
	require.True(t, refused(err, order.ErrTypeFlightNotFound), "%v", err)
}
