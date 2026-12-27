// Package inventory owns the seats of a flight. Inventory holds the rules as
// plain Go; FlightWorkflow makes them durable and serializes access to them.
package inventory

import (
	"errors"
	"fmt"
	"strings"
)

type SeatStatus string

const (
	SeatAvailable SeatStatus = "available"
	SeatHeld      SeatStatus = "held"
	SeatSold      SeatStatus = "sold"
)

// Seat is one seat and, unless it is available, the order it belongs to.
type Seat struct {
	ID      string     `json:"id"`
	Status  SeatStatus `json:"status"`
	OrderID string     `json:"orderId,omitempty"`
}

var (
	ErrInvalidRequest   = errors.New("invalid seat request")
	ErrAlreadyConfirmed = errors.New("order is already confirmed")
	ErrNothingHeld      = errors.New("order holds no seats")
)

// SeatsUnavailableError lists the requested seats that belong to other orders.
type SeatsUnavailableError struct {
	Seats []string
}

func (this *SeatsUnavailableError) Error() string {
	taken := strings.Join(this.Seats, ", ")

	return "seats unavailable: " + taken
}

// Inventory is the seat state of one flight. Seats is a slice, not a map, so
// that iteration order is deterministic, as workflow code requires.
type Inventory struct {
	Seats []Seat `json:"seats"`
}

func New(seatIDs []string) Inventory {
	seats := make([]Seat, len(seatIDs))
	for i, id := range seatIDs {
		seats[i] = Seat{ID: id, Status: SeatAvailable}
	}

	inventory := Inventory{Seats: seats}

	return inventory
}

// CheckHold reports whether Hold would succeed, without changing anything.
func (this *Inventory) CheckHold(orderID string, seatIDs []string) error {
	if orderID == "" {
		return fmt.Errorf("%w: missing order ID", ErrInvalidRequest)
	}

	if len(seatIDs) == 0 {
		return fmt.Errorf("%w: no seats requested", ErrInvalidRequest)
	}

	if this.has(orderID, SeatSold) {
		return ErrAlreadyConfirmed
	}

	var taken []string

	seen := make(map[string]bool, len(seatIDs))
	for _, id := range seatIDs {
		if seen[id] {
			return fmt.Errorf("%w: seat %s requested twice", ErrInvalidRequest, id)
		}

		seen[id] = true

		seat := this.find(id)
		if seat == nil {
			return fmt.Errorf("%w: unknown seat %s", ErrInvalidRequest, id)
		}

		if seat.Status != SeatAvailable && seat.OrderID != orderID {
			taken = append(taken, id)
		}
	}

	if len(taken) > 0 {
		unavailable := &SeatsUnavailableError{Seats: taken}

		return unavailable
	}

	return nil
}

// Hold makes seatIDs the complete selection of the order: missing seats are
// added and previously held seats that are not listed are freed. It is all or
// nothing, so on error the order keeps what it had. Repeating it is harmless.
func (this *Inventory) Hold(orderID string, seatIDs []string) error {
	if err := this.CheckHold(orderID, seatIDs); err != nil {
		return err
	}

	this.Release(orderID)

	for _, id := range seatIDs {
		seat := this.find(id)
		seat.Status, seat.OrderID = SeatHeld, orderID
	}

	return nil
}

// Release frees the seats the order holds. Sold seats are left alone, and
// releasing an order that holds nothing is a no-op.
func (this *Inventory) Release(orderID string) {
	for i := range this.Seats {
		seat := &this.Seats[i]
		if seat.OrderID == orderID && seat.Status == SeatHeld {
			seat.Status, seat.OrderID = SeatAvailable, ""
		}
	}
}

// Confirm turns the order's held seats into sold ones. Repeating it is harmless.
func (this *Inventory) Confirm(orderID string) error {
	if this.has(orderID, SeatSold) {
		return nil
	}

	if !this.has(orderID, SeatHeld) {
		return ErrNothingHeld
	}

	for i := range this.Seats {
		if this.Seats[i].OrderID == orderID {
			this.Seats[i].Status = SeatSold
		}
	}

	return nil
}

func (this *Inventory) find(id string) *Seat {
	for i := range this.Seats {
		if this.Seats[i].ID == id {
			return &this.Seats[i]
		}
	}

	return nil
}

func (this *Inventory) has(orderID string, status SeatStatus) bool {
	for _, seat := range this.Seats {
		if orderID != "" && seat.OrderID == orderID && seat.Status == status {
			return true
		}
	}

	return false
}
