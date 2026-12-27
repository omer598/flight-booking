//go:build IntegrationTests

package inventory

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"

	"flight-booking/internal/safe"
	"flight-booking/internal/temporaltest"
)

// TestIntegration runs flight workflows on a real Temporal server.
func TestIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	c := temporaltest.StartServer(t)

	tests := map[string]func(*testing.T, *flight){
		"one seat has one winner":          testOneWinner,
		"different seats do not conflict":  testNoFalseConflicts,
		"overlapping requests stay atomic": testOverlappingRequests,
		"seats survive a worker restart":   testWorkerRestart,
		"a repeated update runs once":      testRepeatedUpdate,
		"history replays":                  testReplay,
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			test(t, startFlight(t, ctx, c))
		})
	}
}

// flight is a running flight workflow with its own task queue and worker.
type flight struct {
	ctx    context.Context
	client client.Client
	id     string
	worker worker.Worker
}

func startFlight(t *testing.T, ctx context.Context, c client.Client) *flight {
	t.Helper()
	f := &flight{ctx: ctx, client: c, id: WorkflowID(t.Name())}
	f.startWorker(t)
	t.Cleanup(func() { f.worker.Stop() })

	var ids []string
	for i := range 20 {
		ids = append(ids, fmt.Sprintf("S%d", i))
	}

	_, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: f.id, TaskQueue: f.id}, FlightWorkflow, New(ids))
	require.NoError(t, err)

	return f
}

func (this *flight) startWorker(t *testing.T) {
	t.Helper()

	this.worker = worker.New(this.client, this.id, worker.Options{})
	this.worker.RegisterWorkflow(FlightWorkflow)
	require.NoError(t, this.worker.Start())
}

func (this *flight) update(updateID, name string, arg any) error {
	handle, err := this.client.UpdateWorkflow(this.ctx, client.UpdateWorkflowOptions{
		WorkflowID: this.id, UpdateID: updateID, UpdateName: name,
		Args: []any{arg}, WaitForStage: client.WorkflowUpdateStageCompleted,
	})
	if err != nil {
		return err
	}

	return handle.Get(this.ctx, nil)
}

func (this *flight) hold(order string, seats ...string) error {
	return this.update("", UpdateHold, HoldRequest{OrderID: order, Seats: seats})
}

func (this *flight) inventory(t *testing.T) Inventory {
	t.Helper()

	value, err := this.client.QueryWorkflow(this.ctx, this.id, "", QuerySeats)
	require.NoError(t, err)

	var inv Inventory
	require.NoError(t, value.Get(&inv.Seats))

	return inv
}

// holdAll sends every request at the same moment; seats(i) is what order i wants.
func (this *flight) holdAll(n int, seats func(i int) []string) []error {
	errs := make([]error, n)
	start := make(chan struct{})

	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			<-start

			errs[i] = safe.Call(func() error {
				return this.hold(fmt.Sprintf("order-%d", i), seats(i)...)
			})
		})
	}

	close(start)
	wg.Wait()

	return errs
}

func testOneWinner(t *testing.T, f *flight) {
	errs := f.holdAll(30, func(int) []string { return []string{"S0"} })

	var winners []string

	for i, err := range errs {
		if err == nil {
			winners = append(winners, fmt.Sprintf("order-%d", i))
		} else {
			requireAppError(t, err, ErrTypeSeatsUnavailable)
		}
	}

	require.Len(t, winners, 1)
	require.Equal(t, winners[0], f.inventory(t).Seats[0].OrderID)
}

func testNoFalseConflicts(t *testing.T, f *flight) {
	for _, err := range f.holdAll(20, func(i int) []string { return []string{fmt.Sprintf("S%d", i)} }) {
		require.NoError(t, err)
	}

	for i, seat := range f.inventory(t).Seats {
		require.Equal(t, fmt.Sprintf("order-%d", i), seat.OrderID)
	}
}

func testOverlappingRequests(t *testing.T, f *flight) {
	want := func(i int) []string { return []string{fmt.Sprintf("S%d", i), fmt.Sprintf("S%d", i+1)} }
	errs := f.holdAll(19, want)

	inv := f.inventory(t)
	for i, err := range errs {
		held := heldBy(inv, fmt.Sprintf("order-%d", i))
		if err == nil {
			require.Equal(t, want(i), held)
		} else {
			requireAppError(t, err, ErrTypeSeatsUnavailable)
			require.Empty(t, held)
		}
	}
}

func testWorkerRestart(t *testing.T, f *flight) {
	require.NoError(t, f.hold(dana, "S0"))
	f.worker.Stop()
	f.startWorker(t)

	require.Equal(t, []string{"S0"}, heldBy(f.inventory(t), dana))
	requireAppError(t, f.hold(yosi, "S0"), ErrTypeSeatsUnavailable)
	require.NoError(t, f.update("", UpdateConfirm, dana))
}

// A retry that reuses its update ID must not take the seats a second time.
func testRepeatedUpdate(t *testing.T, f *flight) {
	req := HoldRequest{OrderID: dana, Seats: []string{"S0"}}
	require.NoError(t, f.update("hold-1", UpdateHold, req))
	require.NoError(t, f.update("", UpdateRelease, dana))

	require.NoError(t, f.update("hold-1", UpdateHold, req))
	require.Empty(t, heldBy(f.inventory(t), dana))
}

// Replaying a recorded history fails if the workflow is not deterministic.
func testReplay(t *testing.T, f *flight) {
	require.NoError(t, f.hold(dana, "S0", "S1"))
	require.Error(t, f.hold(yosi, "S1"))
	require.NoError(t, f.hold(dana, "S0"))
	require.NoError(t, f.update("", UpdateConfirm, dana))
	require.NoError(t, f.hold(yosi, "S1"))
	require.NoError(t, f.update("", UpdateRelease, yosi))

	temporaltest.RequireReplay(t, f.ctx, f.client, f.id, func(r worker.WorkflowReplayer) {
		r.RegisterWorkflow(FlightWorkflow)
	})
}

// The server suggests a fresh history after 40 events here, instead of the
// usual thousands, so the flight really does continue as new, several times,
// while requests keep coming.
func TestIntegrationContinueAsNew(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	f := startFlight(t, ctx, temporaltest.StartServer(t,
		"--dynamic-config-value", "limit.historyCount.suggestContinueAsNew=40"))
	firstRun := f.runID(t)

	require.NoError(t, f.hold(dana, "S18"))
	require.NoError(t, f.update("", UpdateConfirm, dana))
	require.NoError(t, f.hold(yosi, "S19"))

	for range 3 {
		for _, err := range f.holdAll(18, func(i int) []string { return []string{fmt.Sprintf("S%d", i)} }) {
			require.NoError(t, err)
		}

		for i := range 18 {
			require.NoError(t, f.update("", UpdateRelease, fmt.Sprintf("order-%d", i)))
		}
	}

	require.NotEqual(t, firstRun, f.runID(t), "never continued as new")
	seats := f.inventory(t).Seats
	require.Len(t, seats, 20)

	for _, seat := range seats[:18] {
		require.Equal(t, SeatAvailable, seat.Status, seat.ID)
	}

	require.Equal(t, SeatSold, seats[18].Status)
	require.Equal(t, dana, seats[18].OrderID)
	require.Equal(t, SeatHeld, seats[19].Status)
	require.Equal(t, yosi, seats[19].OrderID)
	requireAppError(t, f.hold(yosi, "S18"), ErrTypeSeatsUnavailable)
}

func (this *flight) runID(t *testing.T) string {
	t.Helper()

	description, err := this.client.DescribeWorkflow(this.ctx, this.id, "")
	require.NoError(t, err)

	return description.WorkflowExecution.RunID
}
