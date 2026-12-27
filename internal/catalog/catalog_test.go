package catalog

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

var fares = Fares{
	Cabins: []Cabin{{"Business", 1, 2, 50000}, {"Economy", 10, 12, 10000}},
	Bags:   []Bag{{"cabin", "Cabin bag", 2500, 1}, {"checked", "Checked bag", 4500, 2}},
}

func TestSeatIDs(t *testing.T) {
	require.Equal(t, []string{"1A", "1B", "1C", "1D", "1E", "1F", "3A", "3B", "3C", "3D", "3E", "3F"},
		Fares{Cabins: []Cabin{{FirstRow: 1, LastRow: 1}, {FirstRow: 3, LastRow: 3}}}.SeatIDs())
	require.Empty(t, Fares{}.SeatIDs())
}

func TestSeatPrice(t *testing.T) {
	for id, want := range map[string]int64{"1A": 50000, "2F": 50000, "10A": 10000, "12F": 10000} {
		price, ok := fares.SeatPrice(id)
		require.True(t, ok, id)
		require.Equal(t, want, price, id)
	}
	for _, id := range []string{"", "A", "1", "0A", "3A", "13A", "1G", "1a", "01A", "+1A", "-1A", "1 A", "1AA", "1Ａ", "99999999999999999999A"} {
		_, ok := fares.SeatPrice(id)
		require.False(t, ok, id)
	}
}

// A seat on the map without a price could be held but never charged for.
func TestEverySeatHasAPrice(t *testing.T) {
	for _, flight := range Demo() {
		for _, id := range flight.SeatIDs() {
			price, ok := flight.SeatPrice(id)
			require.True(t, ok, "%s %s", flight.ID, id)
			require.Positive(t, price)
		}
	}
}

func TestCheckBags(t *testing.T) {
	tests := map[string]struct {
		bags  map[string]int
		seats int
		want  string // part of the error, or empty
	}{
		"none":             {nil, 0, ""},
		"up to the limit":  {map[string]int{"cabin": 2, "checked": 4}, 2, ""},
		"zero":             {map[string]int{"cabin": 0}, 1, ""},
		"too many":         {map[string]int{"checked": 3}, 1, "at most 2 for 1 seat(s): Checked bag"},
		"without a seat":   {map[string]int{"cabin": 1}, 0, "at most 0"},
		"negative":         {map[string]int{"cabin": -1}, 1, "negative"},
		"unknown":          {map[string]int{"piano": 1}, 1, "does not offer"},
		"unknown, but one": {map[string]int{"cabin": 1, "piano": 0}, 1, "does not offer"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			err := fares.CheckBags(tt.bags, tt.seats)
			if tt.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.want)
		})
	}
}

func TestTrimBags(t *testing.T) {
	bags := map[string]int{"cabin": 2, "checked": 3}
	require.Equal(t, bags, fares.TrimBags(bags, 2))
	require.Equal(t, map[string]int{"cabin": 1, "checked": 2}, fares.TrimBags(bags, 1))
	require.Equal(t, map[string]int{}, fares.TrimBags(bags, 0))
	require.Equal(t, map[string]int{}, fares.TrimBags(map[string]int{"cabin": 0}, 1))
	require.Equal(t, map[string]int{"cabin": 2, "checked": 3}, bags, "the original must not change")
}

func TestTotal(t *testing.T) {
	require.Zero(t, fares.Total(nil, nil))
	require.EqualValues(t, 50000+2*10000+2500+3*4500,
		fares.Total([]string{"1A", "10A", "10B"}, map[string]int{"cabin": 1, "checked": 3}))
}

func TestMemory(t *testing.T) {
	flight, err := Demo().Flight(t.Context(), "AF963")
	require.NoError(t, err)
	require.Equal(t, "Paris", flight.To)
	_, err = Demo().Flight(t.Context(), "nope")
	require.ErrorIs(t, err, ErrFlightNotFound)
}

func TestDemoFlightsAreBookable(t *testing.T) {
	seen := map[string]bool{}
	for _, flight := range Demo() {
		require.False(t, seen[flight.ID])
		seen[flight.ID] = true
		require.NotEmpty(t, flight.SeatIDs())
		require.NotEmpty(t, flight.Bags)
		require.True(t, flight.Departure.After(time.Now()))
	}
}

func TestFlightJSON(t *testing.T) {
	encoded, err := json.Marshal(Flight{ID: "LY1", Fares: fares})
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"cabins":[{"name":"Business","firstRow":1,"lastRow":2,"seatPriceCents":50000}`)
	require.Contains(t, string(encoded), `"bags":[{"id":"cabin","name":"Cabin bag","priceCents":2500,"maxPerSeat":1}`)
}
