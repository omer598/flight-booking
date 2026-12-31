// Package api serves the booking system over HTTP.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"time"

	"flight-booking/internal/catalog"
	"flight-booking/internal/inventory"
	"flight-booking/internal/order"
)

const maxBodyBytes = 16 << 10

type Booking interface {
	Flights(ctx context.Context) ([]catalog.Flight, error)
	Seats(ctx context.Context, flightID string) ([]inventory.Seat, error)
	CreateOrder(ctx context.Context, orderID, flightID string) (order.State, error)
	Order(ctx context.Context, orderID string) (order.State, error)
	SelectSeats(ctx context.Context, orderID string, seats []string) (order.State, error)
	SelectBags(ctx context.Context, orderID string, bags map[string]int) (order.State, error)
	Pay(ctx context.Context, orderID, code string) (order.State, error)
}

// NewHandler serves the API under /api/ and the web app everywhere else.
// A request that takes longer than timeout is answered with an error.
func NewHandler(booking Booking, web fs.FS, timeout time.Duration) http.Handler {
	h := &handler{booking: booking}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/flights", h.listFlights)
	mux.HandleFunc("GET /api/flights/{id}/seats", h.listSeats)
	mux.HandleFunc("POST /api/orders", h.createOrder)
	mux.HandleFunc("GET /api/orders/{id}", h.getOrder)
	mux.HandleFunc("PUT /api/orders/{id}/seats", h.selectSeats)
	mux.HandleFunc("PUT /api/orders/{id}/bags", h.selectBags)
	mux.HandleFunc("POST /api/orders/{id}/payment", h.pay)
	mux.Handle("GET /", http.FileServerFS(web))

	// The last one added is the first to see a request.
	limited := withTimeout(mux, timeout)
	sameOrigin := withSameOrigin(limited)
	recovered := withRecovery(sameOrigin)
	secured := withSecurityHeaders(recovered)
	logged := withLogging(secured)

	return logged
}

func withTimeout(next http.Handler, timeout time.Duration) http.Handler {
	handler := func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()

		next.ServeHTTP(w, r.WithContext(ctx))
	}

	return http.HandlerFunc(handler)
}

type handler struct{ booking Booking }

// orderView adds the server's time, so that a browser with a wrong clock can
// still show the right countdown.
type orderView struct {
	order.State
	ServerTime time.Time `json:"serverTime"`
}

// seatView leaves out who has the seat, which is nobody else's business.
type seatView struct {
	ID     string               `json:"id"`
	Status inventory.SeatStatus `json:"status"`
}

func (this *handler) listFlights(w http.ResponseWriter, r *http.Request) {
	flights, err := this.booking.Flights(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}

	if flights == nil {
		flights = []catalog.Flight{} // a JSON list, not null
	}

	writeJSON(w, http.StatusOK, flights)
}

func (this *handler) listSeats(w http.ResponseWriter, r *http.Request) {
	seats, err := this.booking.Seats(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}

	views := make([]seatView, len(seats))
	for i, seat := range seats {
		views[i] = seatView{ID: seat.ID, Status: seat.Status}
	}

	writeJSON(w, http.StatusOK, views)
}

func (this *handler) createOrder(w http.ResponseWriter, r *http.Request) {
	var body struct {
		FlightID string `json:"flightId"`
	}
	if err := readJSON(w, r, &body); err != nil {
		writeError(w, err)
		return
	}

	secret := newOwnerSecret()
	orderID := orderIDOf(secret)

	state, err := this.booking.CreateOrder(r.Context(), orderID, body.FlightID)
	if err != nil {
		writeError(w, err)
		return
	}

	setOwner(w, r, state.OrderID, secret)
	w.Header().Set("Location", orderPathOf(state.OrderID))
	writeOrder(w, http.StatusCreated, state, nil)
}

func (this *handler) getOrder(w http.ResponseWriter, r *http.Request) {
	id, err := ownedOrder(r)
	if err != nil {
		writeError(w, err)
		return
	}

	state, err := this.booking.Order(r.Context(), id)
	writeOrder(w, http.StatusOK, state, err)
}

func (this *handler) selectSeats(w http.ResponseWriter, r *http.Request) {
	id, err := ownedOrder(r)
	if err != nil {
		writeError(w, err)
		return
	}

	var body struct {
		Seats []string `json:"seats"`
	}
	if err := readJSON(w, r, &body); err != nil {
		writeError(w, err)
		return
	}

	if body.Seats == nil {
		writeError(w, badRequest("seats is required; send an empty list to give seats back"))
		return
	}

	state, err := this.booking.SelectSeats(r.Context(), id, body.Seats)
	writeOrder(w, http.StatusOK, state, err)
}

func (this *handler) selectBags(w http.ResponseWriter, r *http.Request) {
	id, err := ownedOrder(r)
	if err != nil {
		writeError(w, err)
		return
	}

	var body struct {
		Bags map[string]int `json:"bags"`
	}
	if err := readJSON(w, r, &body); err != nil {
		writeError(w, err)
		return
	}

	if body.Bags == nil {
		writeError(w, badRequest("bags is required; send an empty object to remove them all"))
		return
	}

	state, err := this.booking.SelectBags(r.Context(), id, body.Bags)
	writeOrder(w, http.StatusOK, state, err)
}

// pay answers 202: the payment has started, and its result shows in the order.
func (this *handler) pay(w http.ResponseWriter, r *http.Request) {
	id, err := ownedOrder(r)
	if err != nil {
		writeError(w, err)
		return
	}

	var body struct {
		Code string `json:"code"`
	}
	if err := readJSON(w, r, &body); err != nil {
		writeError(w, err)
		return
	}

	state, err := this.booking.Pay(r.Context(), id, body.Code)
	writeOrder(w, http.StatusAccepted, state, err)
}

func readJSON(w http.ResponseWriter, r *http.Request, into any) error {
	limited := http.MaxBytesReader(w, r.Body, maxBodyBytes)

	decoder := json.NewDecoder(limited)
	decoder.DisallowUnknownFields()

	if err := decoder.Decode(into); err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			tooLarge := &problem{status: http.StatusRequestEntityTooLarge, Code: "BodyTooLarge", Message: "the body is too large"}

			return tooLarge
		}

		if errors.Is(err, os.ErrDeadlineExceeded) { // the server's ReadTimeout
			tooSlow := &problem{status: http.StatusRequestTimeout, Code: "RequestTooSlow", Message: "the body took too long to arrive"}

			return tooSlow
		}

		return badRequest("invalid JSON body: " + err.Error())
	}

	if _, err := decoder.Token(); err != io.EOF {
		return badRequest("the body must be a single JSON object")
	}

	return nil
}

func writeOrder(w http.ResponseWriter, status int, state order.State, err error) {
	if err != nil {
		writeError(w, err)
		return
	}

	view := orderView{State: state, ServerTime: time.Now()}
	writeJSON(w, status, view)
}

func writeError(w http.ResponseWriter, err error) {
	p := toProblem(err)
	if p.status >= http.StatusInternalServerError {
		slog.Error("request failed", "status", p.status, "error", err)
	} else {
		slog.Info("request rejected", "status", p.status, "error", err)
	}

	writeJSON(w, p.status, map[string]*problem{"error": p})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)

	if err := json.NewEncoder(w).Encode(body); err != nil {
		slog.Warn("could not write response", "error", err)
	}
}
