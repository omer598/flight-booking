package order

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/client"

	"flight-booking/internal/safe"
)

const maxUpdates = 3

// slowFlights is a Temporal client whose updates take a second each. It records
// the most updates that were under way at once, for each workflow.
type slowFlights struct {
	client.Client
	mu        sync.Mutex
	now, most map[string]int
}

type doneUpdate struct{ client.WorkflowUpdateHandle }

func (doneUpdate) Get(context.Context, any) error { return nil }

func (this *slowFlights) UpdateWorkflow(_ context.Context, options client.UpdateWorkflowOptions) (client.WorkflowUpdateHandle, error) {
	this.count(options.WorkflowID, 1)
	defer this.count(options.WorkflowID, -1)

	time.Sleep(time.Second)

	return doneUpdate{}, nil
}

func (this *slowFlights) count(id string, change int) {
	this.mu.Lock()
	defer this.mu.Unlock()

	this.now[id] += change
	this.most[id] = max(this.most[id], this.now[id])
}

func newSlowFlights() (*slowFlights, *TemporalFlights) {
	c := &slowFlights{now: map[string]int{}, most: map[string]int{}}
	return c, &TemporalFlights{Client: c, MaxUpdates: maxUpdates}
}

// Temporal refuses more than 10 waiting updates to one workflow, and the SDK
// then backs off, longer each time.
func TestUpdatesToOneFlightQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, flights := newSlowFlights()
		began := time.Now()

		var results []<-chan error

		for _, id := range []string{"A", "B"} {
			for range 4 * maxUpdates {
				results = append(results, safe.Go(func() error { return flights.Release(t.Context(), "r", id, "o") }))
			}
		}

		for _, result := range results {
			require.NoError(t, <-result)
		}

		require.Equal(t, map[string]int{"flight-A": maxUpdates, "flight-B": maxUpdates}, c.most)
		require.Equal(t, 4*time.Second, time.Since(began), "flights must not wait for each other")
	})
}

func TestQueueForFlightEndsWithContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, flights := newSlowFlights()

		var results []<-chan error
		for range maxUpdates {
			results = append(results, safe.Go(func() error { return flights.Release(t.Context(), "r", "A", "o") }))
		}

		synctest.Wait()

		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()

		began := time.Now()

		require.ErrorIs(t, flights.Release(ctx, "r", "A", "o"), context.DeadlineExceeded)
		require.Equal(t, time.Millisecond, time.Since(began))

		for _, result := range results {
			require.NoError(t, <-result)
		}

		require.NoError(t, flights.Release(t.Context(), "r", "A", "o"), "the place must be free again")
		require.Equal(t, maxUpdates, c.most["flight-A"])
	})
}
