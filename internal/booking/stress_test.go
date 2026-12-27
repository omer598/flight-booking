//go:build IntegrationTests

package booking

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"flight-booking/internal/catalog"
	"flight-booking/internal/errs"
	"flight-booking/internal/inventory"
	"flight-booking/internal/order"
	"flight-booking/internal/safe"
	"flight-booking/internal/temporaltest"
)

const seatPrice = 10000

// TestIntegrationStress puts crowds and faults on a real Temporal server. The
// scenarios are random, so each ends by checking what must hold in any case:
// see requireConsistent.
func TestIntegrationStress(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	// Flights start a fresh history every 300 events, so that also happens
	// in the middle of the rush.
	c := temporaltest.StartServer(t, "--dynamic-config-value", "limit.historyCount.suggestContinueAsNew=300")

	tests := map[string]struct {
		rows int
		hold time.Duration
		run  func(*testing.T, *system)
	}{
		"150 customers rush for 60 seats":      {10, 0, testRush},
		"rush while workers come and go":       {5, 0, testRushWithRestarts},
		"abandoned orders free their seats":    {5, 3 * time.Second, testAbandoned},
		"paying at the last moment":            {5, 3 * time.Second, testPayAtDeadline},
		"one order, many conflicting requests": {5, 0, testFranticCustomer},
		"two orders keep swapping their seats": {1, 0, testSwap},
	}

	n := 0
	for name, tt := range tests {
		n++
		flight := catalog.Flight{ID: fmt.Sprintf("S%d", n), Cabins: []catalog.Cabin{{Name: "Economy", FirstRow: 1, LastRow: tt.rows, SeatPriceCents: seatPrice}}}

		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tt.run(t, newSystem(t, ctx, c, flight, tt.hold))
		})
	}
}

// inParallel runs do for 0..n-1 at the same moment and returns their errors.
func inParallel(n int, do func(i int) error) []error {
	results := make([]error, n)
	start := make(chan struct{})

	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			<-start

			results[i] = safe.Call(func() error { return do(i) })
		})
	}

	close(start)
	wg.Wait()

	return results
}

func requireNoErrors(t *testing.T, results []error) {
	t.Helper()
	require.NoError(t, errors.Join(results...))
}

// refused reports whether err is one of the expected answers.
func refused(err error, types ...string) bool {
	root := errs.Root(err)
	return root != nil && slices.Contains(types, root.Type())
}

func ended(status order.Status) bool { return !status.Open() && status != order.StatusPaying }

func (this *system) waitUntilEnded(orderID string) error {
	for {
		state, err := this.Order(this.ctx, orderID)
		if err == nil && ended(state.Status) {
			return nil
		}

		select {
		case <-this.ctx.Done():
			return fmt.Errorf("order %s is still %s: %w", orderID, state.Status, errors.Join(err, this.ctx.Err()))
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// patiently does what customers do when the system gives no answer: try again.
// A definite answer, good or bad, ends it.
func (this *system) patiently(do func() error) error {
	for {
		err := do()
		if err == nil || errs.Root(err) != nil || this.ctx.Err() != nil {
			return err
		}

		time.Sleep(200 * time.Millisecond)
	}
}

// book is a customer who wants two random neighbouring seats, tries others when
// they are taken, and pays. It returns the order, which may have ended up empty.
func (this *system) book(seatIDs []string) (string, error) {
	var id string

	if err := this.patiently(func() error {
		created, err := this.CreateOrder(this.ctx, uuid.NewString(), this.flight)
		id = created.OrderID

		return err
	}); err != nil {
		return "", err
	}

	for range 6 {
		i := rand.IntN(len(seatIDs) - 1)

		err := this.patiently(func() error {
			_, err := this.SelectSeats(this.ctx, id, seatIDs[i:i+2])
			return err
		})
		if refused(err, inventory.ErrTypeSeatsUnavailable) {
			continue
		}

		if err != nil {
			return id, err
		}

		err = this.patiently(func() error {
			_, err := this.Pay(this.ctx, id, code)
			return err
		})
		// A payment that seemed to time out may have started after all.
		if err != nil && !refused(err, order.ErrTypePaymentInProgress, order.ErrTypeOrderClosed) {
			return id, err
		}

		return id, this.waitUntilEnded(id)
	}

	return id, nil
}

// requireConsistent compares the flight, the orders and the money: every seat an
// order shows is its own, no seat belongs to anyone else, and exactly the
// confirmed orders are charged, for exactly their seats.
func (this *system) requireConsistent(t *testing.T, orderIDs []string) (confirmed int) {
	t.Helper()
	// Workers may still be coming and going, so these ask patiently too.
	var seats []inventory.Seat

	require.NoError(t, this.patiently(func() (err error) {
		seats, err = this.Seats(this.ctx, this.flight)
		return err
	}))

	onFlight := make(map[string][]string)

	for _, seat := range seats {
		if seat.Status != inventory.SeatAvailable {
			onFlight[seat.OrderID] = append(onFlight[seat.OrderID], seat.ID)
		}
	}

	for _, id := range orderIDs {
		var state order.State

		require.NoError(t, this.patiently(func() (err error) {
			state, err = this.Order(this.ctx, id)
			return err
		}))
		require.ElementsMatch(t, state.Seats, onFlight[id], "order %s is %s", id, state.Status)

		var paid int64

		if state.Status == order.StatusConfirmed {
			confirmed++
			paid = int64(len(state.Seats)) * seatPrice
			require.NotZero(t, paid)
		}

		require.Equal(t, paid, this.payments.Charged(id), "order %s is %s", id, state.Status)

		for _, seat := range seats {
			if seat.OrderID == id {
				require.Equal(t, state.Status == order.StatusConfirmed, seat.Status == inventory.SeatSold)
			}
		}

		delete(onFlight, id)
	}

	require.Empty(t, onFlight, "seats taken by nobody we know")

	return confirmed
}

func (this *system) rush(t *testing.T, customers int) {
	t.Helper()

	this.payments.FailureRate = 0.15
	flight, err := this.Catalog.Flight(this.ctx, this.flight)
	require.NoError(t, err)

	ids := make([]string, customers)
	started := time.Now()

	requireNoErrors(t, inParallel(customers, func(i int) (err error) {
		ids[i], err = this.book(flight.SeatIDs())
		return err
	}))
	confirmed := this.requireConsistent(t, ids)
	t.Logf("%d customers, %d confirmed, %s", customers, confirmed, time.Since(started).Round(time.Millisecond))
	require.NotZero(t, confirmed)
}

func testRush(t *testing.T, s *system) { s.rush(t, 150) }

func testRushWithRestarts(t *testing.T, s *system) {
	stop := make(chan struct{})
	restarts := 0

	restarting := safe.Go(func() error {
		for {
			select {
			case <-stop:
				return nil
			case <-time.After(700 * time.Millisecond):
				s.worker.Stop()

				if err := s.runWorker(); err != nil {
					return err
				}

				restarts++
			}
		}
	})
	defer func() { require.NoError(t, <-restarting); require.NotZero(t, restarts) }()
	defer close(stop)

	s.rush(t, 40)
}

// Everybody takes seats and leaves. The flight must be whole again.
func testAbandoned(t *testing.T, s *system) {
	flight, err := s.Catalog.Flight(s.ctx, s.flight)
	require.NoError(t, err)

	ids := make([]string, 30)
	requireNoErrors(t, inParallel(len(ids), func(i int) error {
		created, err := s.CreateOrder(s.ctx, uuid.NewString(), s.flight)
		if err != nil {
			return err
		}

		ids[i] = created.OrderID
		if _, err := s.SelectSeats(s.ctx, ids[i], flight.SeatIDs()[i:i+1]); err != nil {
			return err
		}

		return s.waitUntilEnded(ids[i])
	}))
	require.Zero(t, s.requireConsistent(t, ids))
	seats, err := s.Seats(s.ctx, s.flight)
	require.NoError(t, err)

	for _, seat := range seats {
		require.Equal(t, inventory.SeatAvailable, seat.Status, seat.ID)
	}
}

// Payments land around the deadline. Each order either pays and keeps its seat
// or expires and is not charged.
func testPayAtDeadline(t *testing.T, s *system) {
	flight, err := s.Catalog.Flight(s.ctx, s.flight)
	require.NoError(t, err)

	ids := make([]string, 30)

	var late atomic.Int32

	requireNoErrors(t, inParallel(len(ids), func(i int) error {
		created, err := s.CreateOrder(s.ctx, uuid.NewString(), s.flight)
		if err != nil {
			return err
		}

		ids[i] = created.OrderID

		held, err := s.SelectSeats(s.ctx, ids[i], flight.SeatIDs()[i:i+1])
		if err != nil {
			return err
		}

		time.Sleep(time.Until(held.ExpiresAt.Add(time.Duration(i-10) * 100 * time.Millisecond)))
		tooLate := !time.Now().Before(*held.ExpiresAt)

		_, err = s.Pay(s.ctx, ids[i], code)
		switch {
		case refused(err, order.ErrTypeOrderClosed):
			late.Add(1)
		case err != nil:
			return err
		case tooLate:
			return fmt.Errorf("order %s was paid after its deadline", ids[i])
		}

		return s.waitUntilEnded(ids[i])
	}))
	confirmed := s.requireConsistent(t, ids)
	t.Logf("%d paid in time, %d were late", confirmed, late.Load())
	require.Equal(t, len(ids), confirmed+int(late.Load()))
}

// One order in many browser tabs: seat changes and payments all at once.
func testFranticCustomer(t *testing.T, s *system) {
	flight, err := s.Catalog.Flight(s.ctx, s.flight)
	require.NoError(t, err)
	id := s.newOrder(t, "1A")

	var paid atomic.Int32

	requireNoErrors(t, inParallel(40, func(i int) error {
		var err error
		if i%8 == 7 {
			if _, err = s.Pay(s.ctx, id, code); err == nil {
				paid.Add(1)
			}
		} else {
			_, err = s.SelectSeats(s.ctx, id, flight.SeatIDs()[i%25:i%25+i%4])
		}

		if refused(err, order.ErrTypePaymentInProgress, order.ErrTypeOrderClosed, order.ErrTypeNoSeats) {
			return nil
		}

		return err
	}))
	require.LessOrEqual(t, paid.Load(), int32(1))

	if paid.Load() == 1 {
		require.NoError(t, s.waitUntilEnded(id))
	}

	require.EqualValues(t, paid.Load(), s.requireConsistent(t, []string{id}))
}

// Each wants what the other has. Nobody may block, or end up with half a change.
func testSwap(t *testing.T, s *system) {
	ids := []string{s.newOrder(t, "1A", "1B"), s.newOrder(t, "1C", "1D")}
	pairs := [][]string{{"1A", "1B"}, {"1C", "1D"}, {"1B", "1C"}, {"1E", "1F"}}

	requireNoErrors(t, inParallel(2, func(i int) error {
		for range 25 {
			_, err := s.SelectSeats(s.ctx, ids[i], pairs[rand.IntN(len(pairs))])
			if err != nil && !refused(err, inventory.ErrTypeSeatsUnavailable) {
				return err
			}
		}

		return nil
	}))

	for _, id := range ids {
		state, err := s.Order(s.ctx, id)
		require.NoError(t, err)
		require.Len(t, state.Seats, 2)
	}

	s.requireConsistent(t, ids)
}
