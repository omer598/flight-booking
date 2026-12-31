//go:build e2eTest

package e2e

import (
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/testsuite"

	"flight-booking/internal/safe"
	"flight-booking/internal/temporaltest"
)

// TestBadRequests sends what a careless client or an attacker would. Each gets a
// clear refusal, never a 5xx, and none of it disturbs a customer's order.
func TestBadRequests(t *testing.T) {
	t.Parallel()
	s := newStack(t, testsuite.DevServerOptions{})
	held := s.newOrder(t, london, "1A")
	empty := s.newOrder(t, london)

	const orders, stranger = "/api/orders", "/api/orders/3f0e9f4e-6d1c-4d63-9d3c-0d5a3c1b2a11"

	tests := []struct {
		method, path, body string
		status             int
		code               string
	}{
		{"POST", orders, ``, 400, "InvalidRequest"},
		{"POST", orders, `{`, 400, "InvalidRequest"},
		{"POST", orders, `[]`, 400, "InvalidRequest"},
		{"POST", orders, `{"flightId":315}`, 400, "InvalidRequest"},
		{"POST", orders, `{"flightId":"` + london + `","seatPriceCents":1}`, 400, "InvalidRequest"},
		{"POST", orders, `{"flightId":"` + london + `"}{"flightId":"` + london + `"}`, 400, "InvalidRequest"},
		{"POST", orders, `{"flightId":"` + strings.Repeat("A", 1<<20) + `"}`, 413, "BodyTooLarge"},
		{"POST", orders, `{}`, 404, "FlightNotFound"},
		{"POST", orders, `{"flightId":"LY315"}`, 404, "FlightNotFound"},
		{"POST", orders, `{"flightId":"` + london + `' OR '1'='1"}`, 404, "FlightNotFound"},

		{"PUT", held + "/seats", `{}`, 400, "InvalidRequest"},
		{"PUT", held + "/seats", `{"seats":null}`, 400, "InvalidRequest"},
		{"PUT", held + "/seats", `{"seats":"1B"}`, 400, "InvalidRequest"},
		{"PUT", held + "/seats", `{"seats":["1B","1B"]}`, 400, "InvalidRequest"},
		{"PUT", held + "/seats", `{"seats":["1b"]}`, 400, "InvalidRequest"},
		{"PUT", held + "/seats", `{"seats":["1B","99Z"]}`, 400, "InvalidRequest"},
		{"PUT", held + "/seats", `{"seats":["1B",""]}`, 400, "InvalidRequest"},
		{"PUT", held + "/seats", `{"seats":["1B","<script>alert(1)</script>"]}`, 400, "InvalidRequest"},

		{"PUT", held + "/bags", `{}`, 400, "InvalidRequest"},
		{"PUT", held + "/bags", `{"bags":{"cabin":-1}}`, 400, "InvalidRequest"},
		{"PUT", held + "/bags", `{"bags":{"cabin":2}}`, 400, "InvalidRequest"},
		{"PUT", held + "/bags", `{"bags":{"cabin":9223372036854775807}}`, 400, "InvalidRequest"},
		{"PUT", held + "/bags", `{"bags":{"cabin":1e99}}`, 400, "InvalidRequest"},
		{"PUT", held + "/bags", `{"bags":{"piano":1}}`, 400, "InvalidRequest"},
		{"PUT", empty + "/bags", `{"bags":{"cabin":1}}`, 409, "NoSeatsSelected"},

		{"POST", held + "/payment", `{}`, 400, "InvalidPaymentCode"},
		{"POST", held + "/payment", `{"code":12345}`, 400, "InvalidRequest"},
		{"POST", held + "/payment", `{"code":"1234"}`, 400, "InvalidPaymentCode"},
		{"POST", held + "/payment", `{"code":"123456"}`, 400, "InvalidPaymentCode"},
		{"POST", held + "/payment", `{"code":"12 45"}`, 400, "InvalidPaymentCode"},
		{"POST", held + "/payment", `{"code":"-1234"}`, 400, "InvalidPaymentCode"},
		{"POST", held + "/payment", `{"code":"12345\n"}`, 400, "InvalidPaymentCode"},
		{"POST", held + "/payment", `{"code":"１２３４５"}`, 400, "InvalidPaymentCode"},
		{"POST", empty + "/payment", goodCode, 409, "NoSeatsSelected"},

		{"GET", stranger, ``, 404, "OrderNotFound"},
		{"POST", orders, `{"flightId":"` + london + `\u0000"}`, 404, "FlightNotFound"},
		{"PUT", stranger + "/seats", `{"seats":["1B"]}`, 404, "OrderNotFound"},
		{"POST", stranger + "/payment", goodCode, 404, "OrderNotFound"},
		{"GET", "/api/orders/nope", ``, 404, "OrderNotFound"},
		{"GET", "/api/orders/%00", ``, 404, "OrderNotFound"},
		{"GET", "/api/flights/nope/seats", ``, 404, "FlightNotFound"},

		{"DELETE", held, ``, 405, ""},
		{"POST", "/api/flights", ``, 405, ""},
		{"GET", "/api/nope", ``, 404, ""},
		{"GET", "/web.go", ``, 404, ""},
		{"GET", "/%2e%2e/%2e%2e/etc/passwd", ``, 404, ""},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%s %s %.40s", tt.method, tt.path[:min(len(tt.path), 14)], tt.body), func(t *testing.T) {
			r := s.call(t, tt.method, tt.path, tt.body, tt.status)
			require.Equal(t, tt.code, r.Error.Code)
			require.NotContains(t, r.raw, ".go:", "internal details reached the client")
		})
	}

	order := s.call(t, "GET", held, "", 200)
	require.Equal(t, "held", order.Status)
	require.Equal(t, []string{"1A"}, order.Seats)
	require.Empty(t, order.Bags)
	require.Equal(t, 64900, order.TotalCents)
	seats := s.call(t, "GET", "/api/flights/"+london+"/seats", "", 200)
	require.NotContains(t, seats.raw, order.OrderID, "who has a seat is nobody else's business")
	require.Equal(t, 1, strings.Count(seats.raw, "held"))
}

// crowd is many customers on one flight, all over HTTP.
type crowd struct {
	*stack
	flight string
	seats  []string
	retry  bool // try again on 5xx and lost connections

	mu    sync.Mutex
	times []time.Duration
}

// ask sends one request as a customer would, and refuses anything but the
// expected statuses.
func (this *crowd) ask(method, path, body string, want ...int) (reply, error) {
	for deadline := time.Now().Add(time.Minute); ; {
		started := time.Now()

		r, err := this.send(method, path, body)
		if err == nil && slices.Contains(want, r.status) {
			this.mu.Lock()
			this.times = append(this.times, time.Since(started))
			this.mu.Unlock()

			return r, nil
		}

		if !this.retry || (err == nil && r.status < 500) || time.Now().After(deadline) {
			return r, errors.Join(err, fmt.Errorf("%s %s: status %d %s", method, path, r.status, r.raw))
		}

		time.Sleep(300 * time.Millisecond)
	}
}

// book tries up to five random pairs of seats, pays, and refreshes like the web
// app until the order ends. It returns the order's last state.
func (this *crowd) book() (reply, error) {
	created, err := this.ask("POST", "/api/orders", `{"flightId":"`+this.flight+`"}`, 201)
	if err != nil {
		return created, err
	}

	path := "/api/orders/" + created.OrderID

	for range 5 {
		i := rand.IntN(len(this.seats) - 1)

		r, err := this.ask("PUT", path+"/seats", seatsBody(this.seats[i:i+2]...), 200, 409)
		if err != nil {
			return r, err
		}

		if r.status == 409 {
			time.Sleep(time.Duration(rand.IntN(300)) * time.Millisecond) // look for other seats
			continue
		}
		// After a lost reply, a retry is told that payment is under way.
		if r, err = this.ask("POST", path+"/payment", goodCode, 202, 409); err != nil {
			return r, err
		}

		for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(time.Second) {
			if r, err = this.ask("GET", path, "", 200); err != nil {
				return r, err
			}

			if _, err := this.ask("GET", "/api/flights/"+this.flight+"/seats", "", 200); err != nil {
				return r, err
			}

			if r.Status == "confirmed" || r.Status == "failed" {
				return r, nil
			}
		}

		return r, fmt.Errorf("order %s is still %s", r.OrderID, r.Status)
	}

	return this.ask("GET", path, "", 200)
}

// seatPrices are the demo prices, by flight and seat.
var seatPrices = map[string]func(string) int{
	paris: func(seat string) int {
		if seat[0] <= '2' {
			return 58900
		}

		return 21900
	},
	athens: func(seat string) int {
		if seat[0] == '1' {
			return 12900
		}

		return 8900
	},
}

// rush sends the customers in at once, then checks that nobody shares a seat and
// that the seat map shows exactly what was sold.
func (this *crowd) rush(t *testing.T, customers int) {
	t.Helper()

	for id := range this.seatMap(t, this.flight) {
		this.seats = append(this.seats, id)
	}

	slices.Sort(this.seats)

	orders := make([]reply, customers)
	problems := make([]error, customers)
	started := time.Now()

	var wg sync.WaitGroup
	for i := range customers {
		wg.Go(func() {
			problems[i] = safe.Call(func() (err error) { orders[i], err = this.book(); return err })
		})
	}

	wg.Wait()
	require.NoError(t, errors.Join(problems...))

	owner := make(map[string]string)
	confirmed := 0

	for _, order := range orders {
		total := 0
		for _, seat := range order.Seats {
			total += seatPrices[this.flight](seat)
		}

		require.Equal(t, total, order.TotalCents)

		if order.Status != "confirmed" {
			require.Empty(t, order.Seats, order.raw)
			continue
		}

		confirmed++

		require.Len(t, order.Seats, 2)

		for _, seat := range order.Seats {
			require.Empty(t, owner[seat], "seat %s was sold twice", seat)
			owner[seat] = order.OrderID
		}
	}

	require.NotZero(t, confirmed)

	for id, status := range this.seatMap(t, this.flight) {
		require.Equal(t, owner[id] != "", status == "sold", "seat %s is %s", id, status)
		require.NotEqual(t, "held", status, "seat %s is stuck", id)
	}

	slices.Sort(this.times)

	at := func(percent int) time.Duration {
		return this.times[(len(this.times)-1)*percent/100].Round(time.Millisecond)
	}
	t.Logf("%s: %d customers, %d of %d seats sold in %s; %d requests, half under %s, 95%% under %s, slowest %s",
		this.flight, customers, len(owner), len(this.seats), time.Since(started).Round(time.Millisecond),
		len(this.times), at(50), at(95), at(100))
}

// TestCrowd opens sales: hundreds of customers on two flights at the same moment.
func TestCrowd(t *testing.T) {
	t.Parallel()

	s := newStack(t, testsuite.DevServerOptions{}, "PAYMENT_FAILURE_RATE=0.15")
	for flight := range seatPrices {
		t.Run(flight, func(t *testing.T) {
			t.Parallel()
			(&crowd{stack: s, flight: flight}).rush(t, 125)
		})
	}
}

// TestCrowdDuringCrashes kills a worker and the server, with no chance to clean
// up, while customers are booking.
func TestCrowdDuringCrashes(t *testing.T) {
	t.Parallel()
	s := newStack(t, testsuite.DevServerOptions{}, "PAYMENT_DELAY=1s")
	doomed := s.startWorker(t)

	var (
		restarted error
		wg        sync.WaitGroup
	)
	defer wg.Wait()

	wg.Go(func() {
		restarted = safe.Call(func() (err error) {
			time.Sleep(time.Second)
			doomed.end(t, syscall.SIGKILL)
			s.server.end(t, syscall.SIGKILL)
			time.Sleep(time.Second)

			if s.server, err = launch(t, "server", s.env...); err != nil {
				return err
			}

			_, err = launch(t, "worker", s.env...)

			return err
		})
	})
	(&crowd{stack: s, flight: paris, retry: true}).rush(t, 60)
	wg.Wait()
	require.NoError(t, restarted)
}

// TestWorkerCrashIsBrief kills the worker that has an order in memory. Temporal
// waits for that worker before it turns to another, and the customer waits too.
func TestWorkerCrashIsBrief(t *testing.T) {
	t.Parallel()

	for name, request := range map[string]struct{ method, path, body string }{
		"read":   {"GET", "", ""},
		"change": {"PUT", "/seats", seatsBody("1B")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newStack(t, testsuite.DevServerOptions{})
			order := s.newOrder(t, london, "1A")
			s.startWorker(t).waitForLog(t, "Started Worker")
			s.worker.end(t, syscall.SIGKILL)

			started := time.Now()

			s.call(t, request.method, order+request.path, request.body, 200)
			// A change waits twice, for the order and for its flight.
			require.Less(t, time.Since(started), 4*time.Second)
		})
	}
}

// TestTemporalOutage takes the Temporal server itself away. What was sold stays
// sold, and a hold that ran out in the meantime is released.
func TestTemporalOutage(t *testing.T) {
	t.Parallel()
	database := testsuite.DevServerOptions{DBFilename: t.TempDir() + "/temporal.db"}
	s := newStack(t, database, "HOLD_DURATION=6s")
	sold := s.newOrder(t, london, "1A")
	s.call(t, "POST", sold+"/payment", goodCode, 202)
	s.waitFor(t, sold, "confirmed")
	held := s.newOrder(t, london, "1B")

	address := s.temporal.FrontendHostPort()
	require.NoError(t, s.temporal.Stop())

	stopped := time.Now()
	r, err := s.send("GET", held, "")
	require.NoError(t, err)
	require.Contains(t, []string{"Unavailable", "Timeout"}, r.Error.Code, r.raw)
	time.Sleep(time.Until(stopped.Add(6 * time.Second)))

	database.ClientOptions = &client.Options{HostPort: address}
	s.temporal = temporaltest.Start(t, database)

	s.waitFor(t, held, "expired")
	seats := s.seatMap(t, london)
	require.Equal(t, "sold", seats["1A"])
	require.Equal(t, "available", seats["1B"])
	s.newOrder(t, london, "1B")
}

// TestSettings starts the programs with settings they cannot work with. They
// must stop at once and name the setting.
func TestSettings(t *testing.T) {
	t.Parallel()
	nowhere := "TEMPORAL_ADDRESS=" + freeAddress(t)

	tests := []struct{ program, setting, want string }{
		{"server", "HOLD_DURATION=soon", "hold.duration"},
		{"server", "LOG_LEVEL=loud", "log.level"},
		{"server", nowhere, "temporal.address="},
		{"server", "DATABASE_URL=nonsense", "database.url"},
		{"worker", "PAYMENT_FAILURE_RATE=often", "payment.failure_rate"},
		{"worker", "PAYMENT_DELAY=5", "payment.delay"},
		{"worker", "DATABASE_URL=nonsense", "database.url"},
		{"worker", "LOG_LEVEL=loud", "log.level"},
		{"server", "CONFIG_FILE=missing.yaml", "missing.yaml"},
		{"worker", "CONFIG_FILE=missing.yaml", "missing.yaml"},
		{"worker", nowhere, "temporal.address="},
	}
	for _, tt := range tests {
		t.Run(tt.program+" "+strings.Split(tt.setting, "=")[0], func(t *testing.T) {
			t.Parallel()

			env := []string{nowhere, tt.setting}
			if strings.HasPrefix(tt.setting, "DATABASE_URL") {
				env[0] = "TEMPORAL_ADDRESS=" + temporaltest.Start(t, testsuite.DevServerOptions{}).FrontendHostPort()
			}

			p := start(t, tt.program, env...)
			require.Equal(t, 1, p.wait(t))
			require.Contains(t, p.log.String(), tt.want)
		})
	}
}

// TestSettingsFile runs the programs with a file that changes one rule.
func TestSettingsFile(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), "my.yaml")
	require.NoError(t, os.WriteFile(file, []byte("payment: {max_attempts: 1}"), 0o600))
	s := newStack(t, testsuite.DevServerOptions{}, "CONFIG_FILE="+file, "PAYMENT_FAILURE_RATE=1")
	id := s.newOrder(t, london, "1A")
	s.call(t, "POST", id+"/payment", goodCode, 202)
	s.waitFor(t, id, "failed")
	require.Contains(t, s.call(t, "GET", id, "", 200).raw, "failed after 1 attempt.")
}

// TestShutdown stops the programs politely, as a deployment does.
func TestShutdown(t *testing.T) {
	t.Parallel()
	s := newStack(t, testsuite.DevServerOptions{})
	second := start(t, "server", s.env...)
	require.Equal(t, 1, second.wait(t), "the address is taken")
	require.Contains(t, second.log.String(), "address already in use")

	require.Zero(t, s.server.end(t, syscall.SIGTERM))
	worker := s.startWorker(t)
	worker.waitForLog(t, "Started Worker")
	require.Zero(t, worker.end(t, syscall.SIGTERM))
	require.NotContains(t, s.server.log.String(), "level=ERROR")
}

// TestShutdownDuringPayment stops a worker that is checking a payment code. It
// must finish the check, or the customer waits and loses one of the attempts.
func TestShutdownDuringPayment(t *testing.T) {
	t.Parallel()
	s := newStack(t, testsuite.DevServerOptions{}, "PAYMENT_DELAY=3s")
	order := s.newOrder(t, london, "1A")
	s.call(t, "POST", order+"/payment", goodCode, 202)
	s.worker.waitForLog(t, "payment started")
	time.Sleep(500 * time.Millisecond) // the check has begun, and only this worker can have it
	s.startWorker(t).waitForLog(t, "Started Worker")

	stopped := time.Now()

	require.Zero(t, s.worker.end(t, syscall.SIGTERM))
	require.Less(t, time.Since(stopped), 8*time.Second, "it must not wait longer than the check takes")
	s.waitFor(t, order, "confirmed")
	require.Less(t, time.Since(stopped), 8*time.Second)
	require.Equal(t, 1, s.call(t, "GET", order, "", 200).PaymentAttempt)
}

// TestSlowRequest sends half a body and then nothing. The server must not keep
// the connection for as long as the client likes.
func TestSlowRequest(t *testing.T) {
	t.Parallel()
	s := newStack(t, testsuite.DevServerOptions{}, "SERVER_READ_TIMEOUT=1s")

	connection, err := net.Dial("tcp", strings.TrimPrefix(s.url, "http://"))
	require.NoError(t, err)

	defer connection.Close()

	require.NoError(t, connection.SetDeadline(time.Now().Add(5*time.Second)))
	_, err = io.WriteString(connection, "POST /api/orders HTTP/1.1\r\nHost: flights\r\nContent-Length: 100\r\n\r\n{")
	require.NoError(t, err)

	answer, err := io.ReadAll(connection) // ends when the server hangs up
	require.NoError(t, err)
	require.Contains(t, string(answer), "408 Request Timeout")
	require.Contains(t, string(answer), "RequestTooSlow")
	require.NotContains(t, string(answer), "127.0.0.1", "network details are for the log")
}
