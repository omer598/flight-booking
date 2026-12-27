// Package order implements the booking of seats on a flight, from choosing them
// to paying for them, as one Temporal workflow per order.
package order

import (
	"time"

	"go.temporal.io/sdk/temporal"

	"flight-booking/internal/catalog"
)

// Defaults for orders and flights that are not told otherwise. The programs take
// theirs from the config package.
const (
	DefaultHoldDuration     = 15 * time.Minute
	DefaultUpdatesPerFlight = 5
)

var DefaultPaymentRules = PaymentRules{MaxAttempts: 3, ValidationTimeout: 10 * time.Second, RetryPause: time.Second}

const (
	WorkflowName      = "OrderWorkflow" // the function name alone says too little
	UpdateSelectSeats = "select-seats"
	UpdateSelectBags  = "select-bags"
	UpdatePay         = "pay"
	QueryState        = "state"
)

type Status string

const (
	StatusCreated   Status = "created"   // no seats chosen yet
	StatusHeld      Status = "held"      // seats held, timer running
	StatusPaying    Status = "paying"    // payment in progress, timer stopped
	StatusConfirmed Status = "confirmed" // paid, seats sold
	StatusFailed    Status = "failed"    // payment failed, seats released
	StatusExpired   Status = "expired"   // timer ran out
	StatusCancelled Status = "cancelled" // workflow cancelled by an operator
)

// Open reports whether the customer can still change seats.
func (this Status) Open() bool { return this == StatusCreated || this == StatusHeld }

// Application error types that callers can match on. Seat errors keep the types
// defined by the inventory package.
const (
	ErrTypeOrderClosed       = "OrderClosed"
	ErrTypeFlightNotFound    = "FlightNotFound"
	ErrTypeInvalidCode       = "InvalidPaymentCode"
	ErrTypeNoSeats           = "NoSeatsSelected"
	ErrTypePaymentInProgress = "PaymentInProgress"
	ErrTypePaymentDeclined   = "PaymentDeclined"
)

type Input struct {
	OrderID      string        `json:"orderId"`
	FlightID     string        `json:"flightId"`
	FlightNumber string        `json:"flightNumber"`
	Fares        catalog.Fares `json:"fares"`        // a copy, so later price changes do not touch this order
	HoldDuration time.Duration `json:"holdDuration"` // DefaultHoldDuration when zero
	Payment      PaymentRules  `json:"payment"`      // DefaultPaymentRules where zero
}

// PaymentRules travel with the order, and are not read by its workflow from the
// settings: a workflow must decide the same when it is replayed, even if the
// settings have changed since.
type PaymentRules struct {
	MaxAttempts       int           `json:"maxAttempts"` // counts the first one too
	ValidationTimeout time.Duration `json:"validationTimeout"`
	RetryPause        time.Duration `json:"retryPause"`
}

func (this Input) withDefaults() Input {
	if this.HoldDuration <= 0 {
		this.HoldDuration = DefaultHoldDuration
	}

	if this.Payment.MaxAttempts <= 0 {
		this.Payment.MaxAttempts = DefaultPaymentRules.MaxAttempts
	}

	if this.Payment.ValidationTimeout <= 0 {
		this.Payment.ValidationTimeout = DefaultPaymentRules.ValidationTimeout
	}

	if this.Payment.RetryPause <= 0 {
		this.Payment.RetryPause = DefaultPaymentRules.RetryPause
	}

	return this
}

// State is what the customer sees.
type State struct {
	OrderID      string         `json:"orderId"`
	FlightID     string         `json:"flightId"`
	FlightNumber string         `json:"flightNumber"`
	Status       Status         `json:"status"`
	Seats        []string       `json:"seats"`
	Bags         map[string]int `json:"bags"` // how many of each bag ID
	TotalCents   int64          `json:"totalCents"`
	ExpiresAt    *time.Time     `json:"expiresAt,omitempty"` // set while the timer is running
	Message      string         `json:"message"`

	PaymentAttempt     int `json:"paymentAttempt"` // 0 until the customer pays
	MaxPaymentAttempts int `json:"maxPaymentAttempts"`

	Fares catalog.Fares `json:"fares"` // what this order pays, whatever the flight costs now
}

// NewState returns the state every order starts in.
func NewState(in Input) State {
	rules := in.withDefaults().Payment
	created := State{
		OrderID:      in.OrderID,
		FlightID:     in.FlightID,
		FlightNumber: in.FlightNumber,

		Status:  StatusCreated,
		Message: "Choose your seats.",
		Seats:   []string{},
		Bags:    map[string]int{},

		MaxPaymentAttempts: rules.MaxAttempts,
		Fares:              in.Fares,
	}

	return created
}

// WorkflowID returns the ID of the workflow that runs an order.
func WorkflowID(orderID string) string { return "order-" + orderID }

// newError reports something a customer did wrong. Such errors are expected, so
// they are marked benign, which keeps Temporal from logging them as failures.
func newError(errType, message string) error {
	options := temporal.ApplicationErrorOptions{
		NonRetryable: true, Category: temporal.ApplicationErrorCategoryBenign,
	}
	refusal := temporal.NewApplicationErrorWithOptions(message, errType, options)

	return refusal
}
