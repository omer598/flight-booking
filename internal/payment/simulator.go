// Package payment stands in for a payment provider.
package payment

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"time"
)

const CodeLength = 5

var (
	ErrDeclined    = errors.New("payment declined")
	ErrInvalidCode = fmt.Errorf("payment code must be %d digits", CodeLength)
)

// ValidCode reports whether code has the right form: exactly five digits.
func ValidCode(code string) bool {
	if len(code) != CodeLength {
		return false
	}

	for _, c := range []byte(code) {
		if c < '0' || c > '9' {
			return false
		}
	}

	return true
}

// Simulator validates codes like a provider, but declines a share of the valid
// ones at random.
type Simulator struct {
	FailureRate float64       // from 0 (never fails) to 1 (always fails)
	Delay       time.Duration // how long a validation takes
}

// Ledger records which orders have paid. It acts at most once per order,
// however often it is called.
type Ledger interface {
	Charge(ctx context.Context, orderID string, cents int64) error
	Refund(ctx context.Context, orderID string) error
}

// Memory is a Ledger for tests and for demos without a database. It is
// forgotten when the process ends, so after a crash it could charge twice.
type Memory struct {
	mu      sync.Mutex
	charges map[string]charge
}

// InMemory is a whole provider without a database.
type InMemory struct {
	Simulator
	Memory
}

type charge struct {
	cents    int64
	refunded bool
}

func (this Simulator) Validate(ctx context.Context, code string) error {
	if !ValidCode(code) {
		return ErrInvalidCode
	}

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(this.Delay):
	}

	if rand.Float64() < this.FailureRate {
		return ErrDeclined
	}

	return nil
}

// Charge takes the money. The order ID is the idempotency key, so repeating a
// charge for the same order does nothing.
func (this *Memory) Charge(_ context.Context, orderID string, cents int64) error {
	this.mu.Lock()
	defer this.mu.Unlock()

	if made, ok := this.charges[orderID]; ok {
		if made.cents != cents {
			return fmt.Errorf("order %s was already charged %d cents, not %d", orderID, made.cents, cents)
		}

		return nil
	}

	if this.charges == nil {
		this.charges = make(map[string]charge)
	}

	this.charges[orderID] = charge{cents: cents}

	return nil
}

func (this *Memory) Refund(_ context.Context, orderID string) error {
	this.mu.Lock()
	defer this.mu.Unlock()

	if made, ok := this.charges[orderID]; ok {
		made.refunded = true
		this.charges[orderID] = made
	}

	return nil
}

// Charged returns what the order has paid, after refunds.
func (this *Memory) Charged(orderID string) int64 {
	this.mu.Lock()
	defer this.mu.Unlock()

	made := this.charges[orderID]
	if made.refunded {
		return 0
	}

	return made.cents
}
