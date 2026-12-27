package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/require"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/temporal"

	"flight-booking/internal/booking"
	"flight-booking/internal/catalog"
	"flight-booking/internal/inventory"
	"flight-booking/internal/order"
)

// ownerSecret is the cookie of the order at orderPath.
const ownerSecret = "test-secret"

var orderPath = "/api/orders/" + orderIDOf(ownerSecret)

// fakeBooking answers every call with the same error, or with fixed data.
type fakeBooking struct {
	err   error
	calls []string

	flights []catalog.Flight
}

var held = order.State{OrderID: "o", FlightID: "LY1", Status: order.StatusHeld, Seats: []string{"1A"}}

func (this *fakeBooking) record(parts ...string) (order.State, error) {
	this.calls = append(this.calls, strings.Join(parts, " "))
	if this.err != nil {
		return order.State{}, this.err
	}

	return held, nil
}

func (this *fakeBooking) Flights(context.Context) ([]catalog.Flight, error) {
	return this.flights, this.err
}
func (this *fakeBooking) Seats(_ context.Context, id string) ([]inventory.Seat, error) {
	_, err := this.record("seats", id)
	return []inventory.Seat{{ID: "1A", Status: inventory.SeatHeld, OrderID: "someone-else"}}, err
}
func (this *fakeBooking) CreateOrder(_ context.Context, orderID, flightID string) (order.State, error) {
	state, err := this.record("create", flightID)
	state.OrderID = orderID

	return state, err
}
func (this *fakeBooking) Order(_ context.Context, id string) (order.State, error) {
	return this.record("order")
}
func (this *fakeBooking) SelectSeats(_ context.Context, _ string, seats []string) (order.State, error) {
	return this.record("select", strings.Join(seats, ","))
}
func (this *fakeBooking) SelectBags(_ context.Context, _ string, bags map[string]int) (order.State, error) {
	return this.record("bags", fmt.Sprint(bags))
}
func (this *fakeBooking) Pay(_ context.Context, _, code string) (order.State, error) {
	return this.record("pay", code)
}

func call(t *testing.T, fake *fakeBooking, method, path, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()

	web := fstest.MapFS{"index.html": {Data: []byte("<h1>web app</h1>")}}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.AddCookie(&http.Cookie{Name: ownerCookie, Value: ownerSecret})
	NewHandler(fake, web, 15*time.Second).ServeHTTP(recorder, request)

	var object map[string]any

	_ = json.Unmarshal(recorder.Body.Bytes(), &object)

	return recorder, object
}

func TestRoutes(t *testing.T) {
	tests := []struct {
		method, path, body string
		status             int
		call               string
	}{
		{"POST", "/api/orders", `{"flightId":"LY1"}`, 201, "create LY1"},
		{"GET", orderPath, "", 200, "order"},
		{"PUT", orderPath + "/seats", `{"seats":["1A","1B"]}`, 200, "select 1A,1B"},
		{"PUT", orderPath + "/seats", `{"seats":[]}`, 200, "select "},
		{"PUT", orderPath + "/bags", `{"bags":{"cabin":1,"checked":2}}`, 200, "bags map[cabin:1 checked:2]"},
		{"PUT", orderPath + "/bags", `{"bags":{}}`, 200, "bags map[]"},
		{"POST", orderPath + "/payment", `{"code":"12345"}`, 202, "pay 12345"},
	}
	for _, tt := range tests {
		t.Run(tt.call, func(t *testing.T) {
			fake := &fakeBooking{}
			response, body := call(t, fake, tt.method, tt.path, tt.body)
			require.Equal(t, tt.status, response.Code, response.Body)
			require.Equal(t, []string{tt.call}, fake.calls)
			require.Equal(t, "application/json", response.Header().Get("Content-Type"))
			require.Equal(t, "held", body["status"])
			require.NotEmpty(t, body["serverTime"], "the countdown must not depend on the customer's clock")
		})
	}
}

func TestCreatedOrderHasLocation(t *testing.T) {
	response, body := call(t, &fakeBooking{}, "POST", "/api/orders", `{"flightId":"LY1"}`)
	require.NotEmpty(t, body["orderId"])
	require.Equal(t, "/api/orders/"+body["orderId"].(string), response.Header().Get("Location"))
}

func TestListFlights(t *testing.T) {
	response, _ := call(t, &fakeBooking{flights: []catalog.Flight{{ID: "LY1"}}}, "GET", "/api/flights", "")
	require.Equal(t, 200, response.Code)

	var flights []catalog.Flight
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &flights))
	require.Equal(t, "LY1", flights[0].ID)

	response, _ = call(t, &fakeBooking{}, "GET", "/api/flights", "")
	require.JSONEq(t, `[]`, response.Body.String())
	response, body := call(t, &fakeBooking{err: catalog.ErrUnavailable}, "GET", "/api/flights", "")
	require.Equal(t, 503, response.Code)
	require.NotEmpty(t, body["error"])
}

// Who has a seat is nobody else's business.
func TestSeatMapHidesOrders(t *testing.T) {
	response, _ := call(t, &fakeBooking{}, "GET", "/api/flights/LY1/seats", "")
	require.Equal(t, 200, response.Code)
	require.JSONEq(t, `[{"id":"1A","status":"held"}]`, response.Body.String())
}

func TestBadRequestsNeverReachBooking(t *testing.T) {
	tests := map[string]struct {
		method, path, body string
		status             int
	}{
		"not JSON":         {"POST", "/api/orders", `hello`, 400},
		"empty body":       {"POST", "/api/orders", ``, 400},
		"unknown field":    {"POST", "/api/orders", `{"flightId":"LY1","price":1}`, 400},
		"two values":       {"POST", "/api/orders", `{"flightId":"LY1"}{}`, 400},
		"missing seats":    {"PUT", orderPath + "/seats", `{}`, 400},
		"missing bags":     {"PUT", orderPath + "/bags", `{}`, 400},
		"half a bag":       {"PUT", orderPath + "/bags", `{"bags":{"cabin":0.5}}`, 400},
		"bags as a list":   {"PUT", orderPath + "/bags", `{"bags":["cabin"]}`, 400},
		"wrong type":       {"POST", orderPath + "/payment", `{"code":12345}`, 400},
		"huge body":        {"PUT", orderPath + "/seats", `{"seats":["` + strings.Repeat("x", 1<<20) + `"]}`, 413},
		"bad order ID":     {"GET", "/api/orders/nope", "", 404},
		"unknown endpoint": {"GET", "/api/nope", "", 404},
		"wrong method":     {"DELETE", orderPath, "", 405},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			fake := &fakeBooking{}
			response, _ := call(t, fake, tt.method, tt.path, tt.body)
			require.Equal(t, tt.status, response.Code, response.Body)
			require.Empty(t, fake.calls)
		})
	}
}

func TestErrorsMapToStatusCodes(t *testing.T) {
	app := func(errType string, details ...any) error {
		return temporal.NewNonRetryableApplicationError("message", errType, nil, details...)
	}

	tests := []struct {
		err    error
		status int
		code   string
	}{
		{booking.ErrOrderNotFound, 404, "OrderNotFound"},
		{catalog.ErrFlightNotFound, 404, "FlightNotFound"},
		{fmt.Errorf("%w: password", catalog.ErrUnavailable), 503, "Unavailable"},
		{app(order.ErrTypeFlightNotFound), 404, "FlightNotFound"},
		{app(order.ErrTypeInvalidCode), 400, "InvalidPaymentCode"},
		{app(inventory.ErrTypeInvalidRequest), 400, "InvalidRequest"},
		{app(order.ErrTypeNoSeats), 409, "NoSeatsSelected"},
		{app(order.ErrTypeOrderClosed), 409, "OrderClosed"},
		{app(order.ErrTypePaymentInProgress), 409, "PaymentInProgress"},
		{app(inventory.ErrTypeSeatsUnavailable, []string{"1A"}), 409, "SeatsUnavailable"},
		{context.DeadlineExceeded, 504, "Timeout"},
		{serviceerror.NewDeadlineExceeded("slow"), 504, "Timeout"},
		{serviceerror.NewUnavailable("down"), 503, "Unavailable"},
		{serviceerror.NewFailedPrecondition("no poller"), 503, "Unavailable"},
		{errors.New("secret detail"), 500, "Internal"},
	}
	for _, tt := range tests {
		t.Run(tt.code, func(t *testing.T) {
			response, body := call(t, &fakeBooking{err: tt.err}, "PUT", orderPath+"/seats", `{"seats":["1A"]}`)
			require.Equal(t, tt.status, response.Code)

			problem, ok := body["error"].(map[string]any)
			require.True(t, ok, response.Body)
			require.Equal(t, tt.code, problem["code"])
			require.NotEmpty(t, problem["message"])
			require.NotContains(t, response.Body.String(), "secret detail")

			if tt.code == "SeatsUnavailable" {
				require.Equal(t, []any{"1A"}, problem["seats"])
			}
		})
	}
}

func TestServesWebApp(t *testing.T) {
	response, _ := call(t, &fakeBooking{}, "GET", "/", "")
	require.Equal(t, http.StatusOK, response.Code)
	require.Contains(t, response.Body.String(), "web app")
}

type slowBooking struct{ Booking }

func (slowBooking) Flights(ctx context.Context) ([]catalog.Flight, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestSlowRequestIsAnswered(t *testing.T) {
	recorder := httptest.NewRecorder()
	NewHandler(slowBooking{}, fstest.MapFS{}, 10*time.Millisecond).
		ServeHTTP(recorder, httptest.NewRequest("GET", "/api/flights", nil))
	require.Equal(t, 504, recorder.Code)
}
