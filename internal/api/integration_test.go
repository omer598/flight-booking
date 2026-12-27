//go:build IntegrationTests

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"flight-booking/internal/booking"
	"flight-booking/internal/catalog"
	"flight-booking/internal/inventory"
	"flight-booking/internal/order"
	"flight-booking/internal/payment"
	"flight-booking/internal/safe"
	"flight-booking/internal/temporaltest"
)

// TestIntegration drives the whole backend over HTTP: API, a real Temporal
// server, and a worker.
func TestIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)
	c := temporaltest.StartServer(t)

	tests := map[string]struct {
		payments order.Payments
		hold     time.Duration
		run      func(*testing.T, *system)
	}{
		"booking":              {&payment.InMemory{}, 0, testBooking},
		"seat conflict":        {&payment.InMemory{}, 0, testSeatConflict},
		"race for a seat":      {&payment.InMemory{}, 0, testRace},
		"expiry":               {&payment.InMemory{}, 2 * time.Second, testExpiry},
		"expiry while down":    {&payment.InMemory{}, 2 * time.Second, testExpiryWhileWorkerIsDown},
		"payment failure":      {&payment.InMemory{FailureRate: 1}, 0, testPaymentFailure},
		"slow payment":         {&slowOnce{}, 0, testSlowPayment},
		"worker down":          {&payment.InMemory{}, 0, testNoWorker},
		"unknown order":        {&payment.InMemory{}, 0, testUnknownOrder},
		"order history replay": {&payment.InMemory{}, 0, testReplay},
	}

	n := 0
	for name, tt := range tests {
		n++
		flight := catalog.Flight{ID: fmt.Sprintf("T%d", n), Cabins: []catalog.Cabin{{Name: "Economy", FirstRow: 1, LastRow: 1, SeatPriceCents: 10000}}}

		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tt.run(t, newSystem(t, ctx, c, flight, tt.payments, tt.hold))
		})
	}
}

// slowOnce hangs on the first validation until Temporal's timeout ends it.
type slowOnce struct {
	payment.InMemory
	calls atomic.Int32
}

func (this *slowOnce) Validate(ctx context.Context, code string) error {
	if this.calls.Add(1) == 1 {
		<-ctx.Done()
		return ctx.Err()
	}

	return nil
}

type system struct {
	ctx      context.Context
	temporal client.Client
	flight   catalog.Flight
	payments order.Payments
	worker   worker.Worker
	url      string
	browser  *http.Client // with the cookies of every order it created
}

func newSystem(t *testing.T, ctx context.Context, c client.Client, flight catalog.Flight, payments order.Payments, hold time.Duration) *system {
	t.Helper()

	s := &system{ctx: ctx, temporal: c, flight: flight, payments: payments}
	s.startWorker(t)
	t.Cleanup(func() { s.worker.Stop() })

	service := &booking.Service{Client: c, Catalog: catalog.Memory{flight}, TaskQueue: flight.ID, HoldDuration: hold}
	server := httptest.NewServer(NewHandler(service, fstest.MapFS{}, 15*time.Second))
	t.Cleanup(server.Close)
	s.url = server.URL
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)

	s.browser = &http.Client{Jar: jar}

	return s
}

func (this *system) startWorker(t *testing.T) {
	t.Helper()

	this.worker = worker.New(this.temporal, this.flight.ID, worker.Options{})
	this.worker.RegisterWorkflow(inventory.FlightWorkflow)
	this.worker.RegisterWorkflowWithOptions(order.Workflow, workflow.RegisterOptions{Name: order.WorkflowName})
	this.worker.RegisterActivity(&order.Activities{
		Flights: &order.TemporalFlights{Client: this.temporal}, Payments: this.payments, Notifier: order.LogNotifier{},
	})
	require.NoError(t, this.worker.Start())
}

type reply struct {
	status int
	order.State
	Error problem `json:"error"`
}

func (this *system) send(method, path string, body any) (reply, error) {
	encoded, err := json.Marshal(body)
	if err != nil {
		return reply{}, err
	}

	request, err := http.NewRequestWithContext(this.ctx, method, this.url+path, bytes.NewReader(encoded))
	if err != nil {
		return reply{}, err
	}

	response, err := this.browser.Do(request)
	if err != nil {
		return reply{}, err
	}
	defer response.Body.Close()

	result := reply{status: response.StatusCode}

	return result, json.NewDecoder(response.Body).Decode(&result)
}

func (this *system) call(t *testing.T, method, path string, body any, wantStatus int) reply {
	t.Helper()

	result, err := this.send(method, path, body)
	require.NoError(t, err)
	require.Equal(t, wantStatus, result.status, result.Error.Message)

	return result
}

func (this *system) newOrder(t *testing.T) string {
	t.Helper()
	created := this.call(t, "POST", "/api/orders", map[string]string{"flightId": this.flight.ID}, 201)
	require.Equal(t, order.StatusCreated, created.Status)

	return "/api/orders/" + created.OrderID
}

func (this *system) selectSeats(t *testing.T, path string, wantStatus int, seats ...string) reply {
	t.Helper()
	return this.call(t, "PUT", path+"/seats", map[string][]string{"seats": append([]string{}, seats...)}, wantStatus)
}

func (this *system) pay(t *testing.T, path string, wantStatus int) reply {
	t.Helper()
	return this.call(t, "POST", path+"/payment", map[string]string{"code": "12345"}, wantStatus)
}

func (this *system) waitFor(t *testing.T, path string, status order.Status) reply {
	t.Helper()

	var last reply

	require.Eventually(t, func() bool {
		var err error

		last, err = this.send("GET", path, nil)

		return err == nil && last.Status == status
	}, 30*time.Second, 50*time.Millisecond, "never became %s", status)

	return last
}

func (this *system) seat(t *testing.T, id string) inventory.SeatStatus {
	t.Helper()

	response, err := http.Get(this.url + "/api/flights/" + this.flight.ID + "/seats")
	require.NoError(t, err)

	defer response.Body.Close()

	var seats []seatView
	require.NoError(t, json.NewDecoder(response.Body).Decode(&seats))

	for _, seat := range seats {
		if seat.ID == id {
			return seat.Status
		}
	}

	return ""
}

func testBooking(t *testing.T, s *system) {
	path := s.newOrder(t)
	held := s.selectSeats(t, path, 200, "1A", "1B")
	stranger, err := http.Get(s.url + path)
	require.NoError(t, err)

	defer stranger.Body.Close()

	require.Equal(t, 404, stranger.StatusCode)
	require.WithinDuration(t, time.Now().Add(15*time.Minute), *held.ExpiresAt, 10*time.Second)
	s.selectSeats(t, path, 200, "1B", "1C")
	require.Equal(t, inventory.SeatAvailable, s.seat(t, "1A"))

	require.Equal(t, order.StatusPaying, s.pay(t, path, 202).Status)
	final := s.waitFor(t, path, order.StatusConfirmed)
	require.Equal(t, []string{"1B", "1C"}, final.Seats)
	require.Equal(t, inventory.SeatSold, s.seat(t, "1B"))
	require.EqualValues(t, 20000, s.payments.(*payment.InMemory).Charged(final.OrderID))

	require.Equal(t, order.ErrTypeOrderClosed, s.pay(t, path, 409).Error.Code)
	require.Equal(t, order.ErrTypeOrderClosed, s.selectSeats(t, path, 409, "1D").Error.Code)
}

func testSeatConflict(t *testing.T, s *system) {
	first, second := s.newOrder(t), s.newOrder(t)
	s.selectSeats(t, first, 200, "1A")
	s.selectSeats(t, second, 200, "1C")
	conflict := s.selectSeats(t, second, 409, "1A", "1B")
	require.Equal(t, inventory.ErrTypeSeatsUnavailable, conflict.Error.Code)
	require.Equal(t, []string{"1A"}, conflict.Error.Seats)
	require.Equal(t, inventory.SeatAvailable, s.seat(t, "1B"))
	require.Equal(t, inventory.SeatHeld, s.seat(t, "1C"))

	s.selectSeats(t, first, 200)
	s.selectSeats(t, second, 200, "1A", "1B")
	s.selectSeats(t, second, 400, "99Z")
}

func testRace(t *testing.T, s *system) {
	paths := make([]string, 15)
	for i := range paths {
		paths[i] = s.newOrder(t)
	}

	replies := make([]reply, len(paths))
	errs := make([]error, len(paths))

	var wg sync.WaitGroup
	for i, path := range paths {
		wg.Go(func() {
			errs[i] = safe.Call(func() (err error) {
				replies[i], err = s.send("PUT", path+"/seats", map[string][]string{"seats": {"1A"}})
				return err
			})
		})
	}

	wg.Wait()

	won := 0

	for i := range replies {
		require.NoError(t, errs[i])

		if replies[i].status == 200 {
			won++
		} else {
			require.Equal(t, 409, replies[i].status)
		}
	}

	require.Equal(t, 1, won)
}

func testExpiry(t *testing.T, s *system) {
	path := s.newOrder(t)
	s.selectSeats(t, path, 200, "1A")
	require.Equal(t, inventory.SeatHeld, s.seat(t, "1A"))
	s.waitFor(t, path, order.StatusExpired)
	require.Equal(t, inventory.SeatAvailable, s.seat(t, "1A"))
	require.Equal(t, order.ErrTypeOrderClosed, s.pay(t, path, 409).Error.Code)
}

// The timer lives on the server: it fires with no worker, and the seats are
// released once a worker is back.
func testExpiryWhileWorkerIsDown(t *testing.T, s *system) {
	path := s.newOrder(t)
	s.selectSeats(t, path, 200, "1A")
	s.worker.Stop()
	time.Sleep(2500 * time.Millisecond)
	s.startWorker(t)
	s.waitFor(t, path, order.StatusExpired)
	require.Equal(t, inventory.SeatAvailable, s.seat(t, "1A"))
}

func testPaymentFailure(t *testing.T, s *system) {
	path := s.newOrder(t)
	s.selectSeats(t, path, 200, "1A")
	s.call(t, "POST", path+"/payment", map[string]string{"code": "12a45"}, 400)
	s.pay(t, path, 202)
	require.Equal(t, order.ErrTypePaymentInProgress, s.pay(t, path, 409).Error.Code)
	final := s.waitFor(t, path, order.StatusFailed)
	require.Equal(t, 3, final.PaymentAttempt)
	require.Zero(t, s.payments.(*payment.InMemory).Charged(final.OrderID))
	require.Equal(t, inventory.SeatAvailable, s.seat(t, "1A"))
}

func testSlowPayment(t *testing.T, s *system) {
	path := s.newOrder(t)
	s.selectSeats(t, path, 200, "1A")

	started := time.Now()

	s.pay(t, path, 202)
	final := s.waitFor(t, path, order.StatusConfirmed)
	require.Equal(t, 2, final.PaymentAttempt)
	require.InDelta(t, 11, time.Since(started).Seconds(), 3, "10 seconds of timeout and a pause of one")
}

func testNoWorker(t *testing.T, s *system) {
	path := s.newOrder(t)
	s.worker.Stop()
	result, err := s.send("GET", path, nil)
	require.NoError(t, err)
	require.Contains(t, []int{503, 504}, result.status)
	s.startWorker(t)
	s.waitFor(t, path, order.StatusCreated)
}

func testUnknownOrder(t *testing.T, s *system) {
	const path = "/api/orders/3f0e9f4e-6d1c-4d63-9d3c-0d5a3c1b2a11"
	s.call(t, "GET", path, nil, 404)
	s.selectSeats(t, path, 404, "1A")
	s.pay(t, path, 404)
	s.call(t, "POST", "/api/orders", map[string]string{"flightId": "nope"}, 404)
}

func testReplay(t *testing.T, s *system) {
	path := s.newOrder(t)
	s.selectSeats(t, path, 200, "1A")
	s.selectSeats(t, path, 200)
	s.selectSeats(t, path, 200, "1B")
	s.pay(t, path, 202)
	s.waitFor(t, path, order.StatusConfirmed)

	workflowID := order.WorkflowID(strings.TrimPrefix(path, "/api/orders/"))
	temporaltest.RequireReplay(t, s.ctx, s.temporal, workflowID, func(r worker.WorkflowReplayer) {
		r.RegisterWorkflowWithOptions(order.Workflow, workflow.RegisterOptions{Name: order.WorkflowName})
	})
}
