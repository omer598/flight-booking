package order

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"

	"flight-booking/internal/errs"
	"flight-booking/internal/inventory"
)

func TestNewOrderHasNoTimer(t *testing.T) {
	h := newHarness(t)
	state := h.stateAt(time.Second)
	h.run()

	require.Equal(t, StatusCreated, state.Status)
	require.Equal(t, me, state.OrderID)
	require.Equal(t, "LY1", state.FlightID)
	require.Empty(t, state.Seats)
	require.Nil(t, state.ExpiresAt)
}

func TestSelectingSeatsStartsTimer(t *testing.T) {
	h := newHarness(t)
	selected := h.selectAt(time.Minute, "4A", "4B")
	state := h.stateAt(2 * time.Minute)
	h.run()

	selected.requireOK(t)
	require.Equal(t, StatusHeld, state.Status)
	require.Equal(t, []string{"4A", "4B"}, state.Seats)
	require.EqualValues(t, 20000, state.TotalCents)
	require.WithinDuration(t, h.start.Add(16*time.Minute), *state.ExpiresAt, 0)
}

func TestHoldExpiresAndReleasesSeats(t *testing.T) {
	h := newHarness(t)
	h.selectAt(time.Minute, "4A")

	var before inventory.Seat

	h.at(16*time.Minute-time.Second, func() { before = h.flights.seat("4A") })
	final, ended := h.run()

	require.Equal(t, inventory.SeatHeld, before.Status)
	require.Equal(t, StatusExpired, final.Status)
	require.Empty(t, final.Seats)
	require.Nil(t, final.ExpiresAt)
	require.Equal(t, "Time ran out, so your seats were released. You were not charged.", final.Message)
	require.Equal(t, 16*time.Minute, ended)
	require.Equal(t, inventory.SeatAvailable, h.flights.seat("4A").Status)
}

// Nothing was held, so the message must not speak of seats that were released.
func TestOrderWithoutSeatsExpires(t *testing.T) {
	tests := map[string]func(h *harness){
		"never chose":    func(*harness) {},
		"gave them back": func(h *harness) { h.selectAt(time.Minute, "4A"); h.selectAt(2 * time.Minute) },
	}
	for name, prepare := range tests {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			prepare(h)

			final, _ := h.run()

			require.Equal(t, StatusExpired, final.Status)
			require.Equal(t, "Time ran out before you chose seats. You were not charged.", final.Message)
		})
	}
}

func TestChangingSeatsRestartsTimer(t *testing.T) {
	h := newHarness(t)
	h.selectAt(0+time.Second, "4A", "4B")
	h.selectAt(10*time.Minute, "4A")

	var dropped inventory.Seat

	h.at(11*time.Minute, func() { dropped = h.flights.seat("4B") })
	_, ended := h.run()

	require.Equal(t, inventory.SeatAvailable, dropped.Status)
	require.Equal(t, 25*time.Minute, ended)
}

func TestFailedChangeKeepsSeatsAndTimer(t *testing.T) {
	h := newHarness(t)
	require.NoError(t, h.flights.inv.Hold(other, []string{"5C"}))
	h.selectAt(time.Minute, "4A")
	failed := h.selectAt(10*time.Minute, "5C")
	state := h.stateAt(11 * time.Minute)
	_, ended := h.run()

	failed.requireError(t, inventory.ErrTypeSeatsUnavailable)
	require.Equal(t, []string{"4A"}, state.Seats)
	require.Equal(t, StatusHeld, state.Status)
	require.Equal(t, 16*time.Minute, ended)
}

// Otherwise resending the same seats would hold them forever for free.
func TestSelectingSameSeatsDoesNotRestartTimer(t *testing.T) {
	h := newHarness(t)
	h.selectAt(time.Minute, "4A", "4B")
	same := h.selectAt(10*time.Minute, "4B", "4A")
	_, ended := h.run()

	same.requireOK(t)
	require.Equal(t, 16*time.Minute, ended)
}

func TestDroppingAllSeatsStopsTimer(t *testing.T) {
	h := newHarness(t)
	h.selectAt(time.Minute, "4A")
	dropped := h.selectAt(10 * time.Minute)
	state := h.stateAt(11 * time.Minute)

	var seat inventory.Seat

	h.at(11*time.Minute, func() { seat = h.flights.seat("4A") })
	h.selectAt(20*time.Minute, "4B")
	_, ended := h.run()

	dropped.requireOK(t)
	require.Equal(t, StatusCreated, state.Status)
	require.Nil(t, state.ExpiresAt)
	require.Zero(t, state.TotalCents)
	require.Equal(t, inventory.SeatAvailable, seat.Status)
	require.Equal(t, 35*time.Minute, ended)
}

// An order nobody touches must not keep a workflow open forever.
func TestAbandonedOrderExpires(t *testing.T) {
	h := newHarness(t)
	final, ended := h.run()
	require.Equal(t, StatusExpired, final.Status)
	require.Equal(t, 15*time.Minute, ended)
}

// If the reply to a hold is lost, the order must keep asking, with the same
// request ID, until it knows the answer. Giving up could leave seats held by an
// order that thinks it has none.
func TestHoldIsRetriedUntilAnswered(t *testing.T) {
	h := newHarness(t)
	for range 8 {
		h.flights.holdErrors = append(h.flights.holdErrors, errLostReply)
	}

	selected := h.selectAt(time.Second, "4A")
	h.run()

	selected.requireOK(t)
	require.Len(t, h.flights.requestIDs, 9)

	for _, id := range h.flights.requestIDs {
		require.Equal(t, h.flights.requestIDs[0], id)
	}

	require.Equal(t, inventory.SeatAvailable, h.flights.seat("4A").Status)
}

// A change the customer sent in time wins over a timer that fires meanwhile.
func TestTimerWaitsForChangeInProgress(t *testing.T) {
	h := newHarness(t)
	h.selectAt(time.Minute, "4A")
	h.at(15*time.Minute, func() {
		for range 7 { // backoff of 1+2+4+... seconds passes the 16 minute mark
			h.flights.holdErrors = append(h.flights.holdErrors, errLostReply)
		}
	})
	changed := h.selectAt(15*time.Minute+30*time.Second, "4B")
	_, ended := h.run()

	changed.requireOK(t)
	require.Greater(t, ended, 30*time.Minute)
	require.Equal(t, inventory.SeatAvailable, h.flights.seat("4B").Status)
}

func TestChangesAreAppliedInOrder(t *testing.T) {
	h := newHarness(t)
	first := h.selectAt(time.Minute, "4A")
	second := h.selectAt(time.Minute, "4B")
	state := h.stateAt(2 * time.Minute)

	var seat inventory.Seat

	h.at(2*time.Minute, func() { seat = h.flights.seat("4A") })
	h.run()

	first.requireOK(t)
	second.requireOK(t)
	require.Equal(t, []string{"4B"}, state.Seats)
	require.Equal(t, inventory.SeatAvailable, seat.Status)
}

func TestCancelledWorkflowReleasesSeats(t *testing.T) {
	h := newHarness(t)
	h.selectAt(time.Minute, "4A")
	h.at(2*time.Minute, h.env.CancelWorkflow)
	final, ended := h.run()

	require.Equal(t, StatusCancelled, final.Status)
	require.Equal(t, 2*time.Minute, ended)
	require.Equal(t, inventory.SeatAvailable, h.flights.seat("4A").Status)
}

// Temporal may fire a timer late, which its test environment never does, so this
// asks the check directly. The deadline counts, not the timer.
func TestDeadlineCountsEvenIfTimerIsLate(t *testing.T) {
	deadline := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	o := &order{state: State{Status: StatusHeld}, deadline: deadline}

	require.NoError(t, o.checkOpenAt(deadline.Add(-time.Nanosecond)))

	for _, arrived := range []time.Time{deadline, deadline.Add(time.Hour)} {
		require.Equal(t, ErrTypeOrderClosed, errs.Root(o.checkOpenAt(arrived)).Type())
		require.Equal(t, ErrTypeOrderClosed, errs.Root(o.checkPayable("12345", arrived)).Type())
	}
}

// Regression: the handlers themselves must refuse a late request, or an order
// whose timer has not fired yet is paid or changed after its deadline.
func TestLateRequestsAreRefusedBeforeTimerFires(t *testing.T) {
	requests := map[string]func(*order, workflow.Context) error{
		"change": func(o *order, ctx workflow.Context) error {
			_, err := o.selectSeats(ctx, []string{"1B"})
			return err
		},
		"release": func(o *order, ctx workflow.Context) error {
			_, err := o.selectSeats(ctx, nil)
			return err
		},
		"bags": func(o *order, ctx workflow.Context) error {
			_, err := o.selectBags(ctx, nil)
			return err
		},
		"pay": func(o *order, ctx workflow.Context) error {
			_, err := o.startPayment(ctx, "12345")
			return err
		},
	}
	for name, request := range requests {
		t.Run(name, func(t *testing.T) {
			var suite testsuite.WorkflowTestSuite

			env := suite.NewTestWorkflowEnvironment()
			env.ExecuteWorkflow(func(ctx workflow.Context) (string, error) {
				o := &order{
					state:    State{Status: StatusHeld, Seats: []string{"1A"}},
					lock:     workflow.NewMutex(ctx),
					deadline: workflow.Now(ctx),
				}

				root := errs.Root(request(o, ctx))
				if root == nil {
					return "accepted", nil
				}

				return root.Type(), nil
			})

			var answer string
			require.NoError(t, env.GetWorkflowResult(&answer))
			require.Equal(t, ErrTypeOrderClosed, answer)
		})
	}
}
