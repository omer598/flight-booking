package catalog

import (
	"fmt"
	"strconv"
	"strings"
)

const seatLetters = "ABCDEF"

// Fares is what a flight sells: seats, priced by cabin, and bags.
type Fares struct {
	Cabins []Cabin `json:"cabins"` // by row, not overlapping
	Bags   []Bag   `json:"bags"`
}

// Cabin is a block of rows whose seats cost the same.
type Cabin struct {
	Name           string `json:"name"`
	FirstRow       int    `json:"firstRow"`
	LastRow        int    `json:"lastRow"`
	SeatPriceCents int64  `json:"seatPriceCents"`
}

// Bag is a kind of baggage that can be added to an order.
type Bag struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	PriceCents int64  `json:"priceCents"`
	MaxPerSeat int    `json:"maxPerSeat"`
}

// SeatIDs returns the seats row by row: 1A, 1B, ... 1F, 2A, ...
func (this Fares) SeatIDs() []string {
	var ids []string

	for _, cabin := range this.Cabins {
		for row := cabin.FirstRow; row <= cabin.LastRow; row++ {
			for _, letter := range seatLetters {
				id := fmt.Sprintf("%d%c", row, letter)
				ids = append(ids, id)
			}
		}
	}

	return ids
}

// SeatPrice returns the price of a seat, or false if there is no such seat.
func (this Fares) SeatPrice(id string) (int64, bool) {
	if id == "" || !strings.Contains(seatLetters, id[len(id)-1:]) {
		return 0, false
	}

	digits := id[:len(id)-1]

	row, err := strconv.Atoi(digits)
	if err != nil || strconv.Itoa(row) != digits { // "01A" and "+1A" are not seats
		return 0, false
	}

	for _, cabin := range this.Cabins {
		if cabin.FirstRow <= row && row <= cabin.LastRow {
			return cabin.SeatPriceCents, true
		}
	}

	return 0, false
}

// CheckBags reports whether an order with this many seats may have these bags,
// given as a number for each bag ID.
func (this Fares) CheckBags(bags map[string]int, seats int) error {
	known := 0

	for _, bag := range this.Bags {
		count, ok := bags[bag.ID]
		if ok {
			known++
		}

		if count < 0 {
			return fmt.Errorf("the number of bags cannot be negative: %s", bag.Name)
		}

		if limit := bag.MaxPerSeat * seats; count > limit {
			return fmt.Errorf("at most %d for %d seat(s): %s", limit, seats, bag.Name)
		}
	}

	if known < len(bags) {
		return fmt.Errorf("this flight does not offer one of these bags")
	}

	return nil
}

// TrimBags returns the bags that an order with this many seats may keep.
func (this Fares) TrimBags(bags map[string]int, seats int) map[string]int {
	kept := make(map[string]int)

	for _, bag := range this.Bags {
		if count := min(bags[bag.ID], bag.MaxPerSeat*seats); count > 0 {
			kept[bag.ID] = count
		}
	}

	return kept
}

// Total is the price of an order.
func (this Fares) Total(seats []string, bags map[string]int) int64 {
	var cents int64

	for _, seat := range seats {
		price, _ := this.SeatPrice(seat)
		cents += price
	}

	for _, bag := range this.Bags {
		cents += int64(bags[bag.ID]) * bag.PriceCents
	}

	return cents
}
