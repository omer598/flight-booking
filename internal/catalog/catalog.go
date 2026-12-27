// Package catalog describes the flights on sale and what they cost.
package catalog

import (
	"context"
	"errors"
	"slices"
	"time"
)

var (
	ErrFlightNotFound = errors.New("flight not found")
	// ErrUnavailable means the catalog cannot be read right now.
	ErrUnavailable = errors.New("the flight catalog is unavailable")
)

// Source is where flights come from.
type Source interface {
	// Flights returns the flights on sale, by departure.
	Flights(ctx context.Context) ([]Flight, error)
	// Flight returns one flight on sale, or ErrFlightNotFound.
	Flight(ctx context.Context, id string) (Flight, error)
}

type Flight struct {
	ID        string    `json:"id"`
	From      string    `json:"from"`
	To        string    `json:"to"`
	Departure time.Time `json:"departure"`
	Fares
}

// Memory is a fixed set of flights.
type Memory []Flight

func (this Memory) Flights(context.Context) ([]Flight, error) { return this, nil }

func (this Memory) Flight(_ context.Context, id string) (Flight, error) {
	i := slices.IndexFunc(this, func(f Flight) bool { return f.ID == id })
	if i < 0 {
		return Flight{}, ErrFlightNotFound
	}
	return this[i], nil
}

// Demo is a small set of flights that depart some months after today.
func Demo() Memory {
	today := time.Now().UTC().Truncate(24 * time.Hour)
	at := func(days, hour, minute int) time.Time {
		return today.AddDate(0, 0, days).Add(time.Duration(hour)*time.Hour + time.Duration(minute)*time.Minute)
	}
	cabinBag := Bag{ID: "cabin", Name: "Cabin bag, 8 kg", PriceCents: 2500, MaxPerSeat: 1}
	checked := func(cents int64) Bag {
		return Bag{ID: "checked", Name: "Checked bag, 23 kg", PriceCents: cents, MaxPerSeat: 2}
	}
	sports := Bag{ID: "sports", Name: "Sports equipment", PriceCents: 9000, MaxPerSeat: 1}
	return Memory{
		{"LY315", "Tel Aviv", "London", at(77, 8, 30), Fares{
			Cabins: []Cabin{{"Business", 1, 2, 64900}, {"Extra legroom", 3, 4, 31900}, {"Economy", 5, 10, 24900}},
			Bags:   []Bag{cabinBag, checked(4500), sports},
		}},
		{"AF963", "Tel Aviv", "Paris", at(78, 13, 5), Fares{
			Cabins: []Cabin{{"Business", 1, 2, 58900}, {"Economy", 3, 8, 21900}},
			Bags:   []Bag{cabinBag, checked(4000)},
		}},
		{"A3927", "Tel Aviv", "Athens", at(79, 17, 45), Fares{
			Cabins: []Cabin{{"Extra legroom", 1, 1, 12900}, {"Economy", 2, 6, 8900}},
			Bags:   []Bag{cabinBag, checked(3000)},
		}},
	}
}
