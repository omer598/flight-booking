package inventory

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"

	"flight-booking/internal/errs"
)

// outcome records how an update ended.
type outcome struct {
	accepted bool
	done     bool
	err      error
}

func (this *outcome) Accept()          { this.accepted = true }
func (this *outcome) Reject(err error) { this.done, this.err = true, err }
func (this *outcome) Complete(_ any, err error) {
	this.done, this.err = true, err
}

func TestTwoOrdersCompeteForOneSeat(t *testing.T) {
	var suite testsuite.WorkflowTestSuite

	env := suite.NewTestWorkflowEnvironment()

	var (
		first, second outcome
		seats         []Seat
	)

	env.RegisterDelayedCallback(func() {
		env.UpdateWorkflow(UpdateHold, "1", &first, HoldRequest{OrderID: dana, Seats: []string{"4A"}})
		env.UpdateWorkflow(UpdateHold, "2", &second, HoldRequest{OrderID: yosi, Seats: []string{"4A"}})
	}, 0)
	env.RegisterDelayedCallback(func() {
		value, err := env.QueryWorkflow(QuerySeats)
		require.NoError(t, err)
		require.NoError(t, value.Get(&seats))
		env.CancelWorkflow()
	}, time.Second)

	env.ExecuteWorkflow(FlightWorkflow, New([]string{"4A"}))

	require.True(t, first.done)
	require.NoError(t, first.err)
	require.True(t, second.done)
	require.False(t, second.accepted, "a rejected request must not reach history")

	var appErr *temporal.ApplicationError
	require.ErrorAs(t, second.err, &appErr)
	require.Equal(t, ErrTypeSeatsUnavailable, appErr.Type())
	require.Equal(t, []Seat{{ID: "4A", Status: SeatHeld, OrderID: dana}}, seats)
}

func TestContinueAsNewKeepsSeats(t *testing.T) {
	var suite testsuite.WorkflowTestSuite

	env := suite.NewTestWorkflowEnvironment()

	var hold outcome

	env.RegisterDelayedCallback(func() {
		env.SetContinueAsNewSuggested(true)
		env.UpdateWorkflow(UpdateHold, "1", &hold, HoldRequest{OrderID: dana, Seats: []string{"4A"}})
	}, 0)

	env.ExecuteWorkflow(FlightWorkflow, New([]string{"4A"}))

	require.NoError(t, hold.err)

	var next *workflow.ContinueAsNewError
	require.ErrorAs(t, env.GetWorkflowError(), &next)

	var carried Inventory
	require.NoError(t, converter.GetDefaultDataConverter().FromPayloads(next.Input, &carried))
	require.Equal(t, []string{"4A"}, heldBy(carried, dana))
}

// step sends one update to a flight and then checks its outcome and the seats.
type step struct {
	update string
	arg    any
	check  func(result outcome, seats []Seat)
}

// runFlight plays the steps against a live flight workflow. Updates finish only
// after the callback that sent them returns, so each check gets its own one.
func runFlight(t *testing.T, seatIDs []string, steps ...step) {
	t.Helper()

	var suite testsuite.WorkflowTestSuite

	env := suite.NewTestWorkflowEnvironment()

	at := time.Millisecond
	checked := 0

	for _, s := range steps {
		var result outcome

		env.RegisterDelayedCallback(func() { env.UpdateWorkflow(s.update, "", &result, s.arg) }, at)
		env.RegisterDelayedCallback(func() {
			require.True(t, result.done, "%s did not finish", s.update)
			s.check(result, querySeats(t, env))

			checked++
		}, at+time.Millisecond)
		at += 2 * time.Millisecond
	}

	env.RegisterDelayedCallback(env.CancelWorkflow, at)

	env.ExecuteWorkflow(FlightWorkflow, New(seatIDs))
	require.Equal(t, len(steps), checked)
}

func querySeats(t *testing.T, env *testsuite.TestWorkflowEnvironment) []Seat {
	t.Helper()

	value, err := env.QueryWorkflow(QuerySeats)
	require.NoError(t, err)

	var seats []Seat
	require.NoError(t, value.Get(&seats))

	return seats
}

func requireAppError(t *testing.T, err error, errType string) {
	t.Helper()

	var appErr *temporal.ApplicationError
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, errType, appErr.Type())
	require.True(t, appErr.NonRetryable())
	require.Equal(t, temporal.ApplicationErrorCategoryBenign, appErr.Category())
}

func TestWorkflowHoldReleaseConfirm(t *testing.T) {
	seatIs := func(want Seat) func(outcome, []Seat) {
		return func(result outcome, seats []Seat) {
			require.NoError(t, result.err)
			require.Equal(t, []Seat{want}, seats)
		}
	}
	runFlight(t, []string{"4A"},
		step{UpdateHold, HoldRequest{dana, []string{"4A"}}, seatIs(Seat{"4A", SeatHeld, dana})},
		step{UpdateRelease, dana, seatIs(Seat{"4A", SeatAvailable, ""})},
		step{UpdateHold, HoldRequest{yosi, []string{"4A"}}, seatIs(Seat{"4A", SeatHeld, yosi})},
		step{UpdateConfirm, yosi, seatIs(Seat{"4A", SeatSold, yosi})},
	)
}

func TestWorkflowErrorTypes(t *testing.T) {
	succeeds := func(result outcome, _ []Seat) { require.NoError(t, result.err) }
	failsWith := func(errType string) func(outcome, []Seat) {
		return func(result outcome, _ []Seat) { requireAppError(t, result.err, errType) }
	}
	runFlight(t, []string{"4A", "4B"},
		step{UpdateConfirm, dana, failsWith(ErrTypeNothingHeld)},
		step{UpdateHold, HoldRequest{dana, []string{"99Z"}}, func(result outcome, _ []Seat) {
			requireAppError(t, result.err, ErrTypeInvalidRequest)
			require.False(t, result.accepted)
		}},
		step{UpdateHold, HoldRequest{dana, []string{"4A"}}, succeeds},
		step{UpdateConfirm, dana, succeeds},
		step{UpdateHold, HoldRequest{dana, []string{"4B"}}, failsWith(ErrTypeAlreadyConfirmed)},
		step{UpdateHold, HoldRequest{yosi, []string{"4A", "4B"}}, func(result outcome, _ []Seat) {
			requireAppError(t, result.err, ErrTypeSeatsUnavailable)

			var appErr *temporal.ApplicationError
			require.ErrorAs(t, result.err, &appErr)

			var taken []string
			require.NoError(t, errs.Root(appErr).Details(&taken))
			require.Equal(t, []string{"4A"}, taken)
		}},
	)
}

// Holds have no timeout of their own: only the order workflow may end them.
func TestFlightNeverExpiresHolds(t *testing.T) {
	var suite testsuite.WorkflowTestSuite

	env := suite.NewTestWorkflowEnvironment()

	var hold outcome

	checked := false

	env.RegisterDelayedCallback(func() {
		env.UpdateWorkflow(UpdateHold, "", &hold, HoldRequest{dana, []string{"4A"}})
	}, time.Millisecond)
	env.RegisterDelayedCallback(func() {
		require.NoError(t, hold.err)
		require.Equal(t, SeatHeld, querySeats(t, env)[0].Status)

		checked = true

		env.CancelWorkflow()
	}, 24*time.Hour)

	env.ExecuteWorkflow(FlightWorkflow, New([]string{"4A"}))
	require.True(t, checked)
}

func TestWorkflowID(t *testing.T) {
	require.Equal(t, "flight-LY1", WorkflowID("LY1"))
}
