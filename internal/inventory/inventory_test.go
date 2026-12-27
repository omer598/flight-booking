package inventory

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	dana = "order-dana"
	yosi = "order-yosi"
)

func heldBy(inv Inventory, orderID string) []string {
	var ids []string

	for _, s := range inv.Seats {
		if s.OrderID == orderID {
			ids = append(ids, s.ID)
		}
	}

	return ids
}

func TestHoldIsAllOrNothing(t *testing.T) {
	inv := New([]string{"4A", "4B"})
	require.NoError(t, inv.Hold(dana, []string{"4A"}))

	var unavailable *SeatsUnavailableError
	require.ErrorAs(t, inv.Hold(yosi, []string{"4A", "4B"}), &unavailable)
	require.Equal(t, []string{"4A"}, unavailable.Seats)
	require.Empty(t, heldBy(inv, yosi), "4B was free, but must not be held on its own")
}

func TestFailedChangeKeepsOldSeats(t *testing.T) {
	inv := New([]string{"4A", "5C"})
	require.NoError(t, inv.Hold(dana, []string{"4A"}))
	require.NoError(t, inv.Hold(yosi, []string{"5C"}))

	require.Error(t, inv.Hold(dana, []string{"5C"}))
	require.Equal(t, []string{"4A"}, heldBy(inv, dana))
}

func TestChangeFreesDroppedSeats(t *testing.T) {
	inv := New([]string{"4A", "4B"})
	require.NoError(t, inv.Hold(dana, []string{"4A", "4B"}))
	require.NoError(t, inv.Hold(dana, []string{"4A"}))

	require.Equal(t, []string{"4A"}, heldBy(inv, dana))
	require.NoError(t, inv.Hold(yosi, []string{"4B"}))
}

func TestInvalidRequests(t *testing.T) {
	tests := map[string]struct {
		order string
		seats []string
	}{
		"no order":       {"", []string{"4A"}},
		"no seats":       {dana, nil},
		"unknown seat":   {dana, []string{"99Z"}},
		"duplicate seat": {dana, []string{"4A", "4A"}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			inv := New([]string{"4A"})
			require.ErrorIs(t, inv.Hold(tt.order, tt.seats), ErrInvalidRequest)
			require.Equal(t, New([]string{"4A"}), inv)
		})
	}
}

// Temporal may run an activity more than once, so every operation is repeatable.
func TestOperationsAreIdempotent(t *testing.T) {
	inv := New([]string{"4A", "4B"})
	for range 2 {
		require.NoError(t, inv.Hold(dana, []string{"4A"}))
	}

	for range 2 {
		require.NoError(t, inv.Confirm(dana))
	}

	require.Equal(t, SeatSold, inv.Seats[0].Status)

	require.NoError(t, inv.Hold(yosi, []string{"4B"}))

	for range 2 {
		inv.Release(yosi)
	}

	require.Equal(t, SeatAvailable, inv.Seats[1].Status)
}

func TestSoldSeatsStaySold(t *testing.T) {
	inv := New([]string{"4A", "4B"})
	require.NoError(t, inv.Hold(dana, []string{"4A"}))
	require.NoError(t, inv.Confirm(dana))

	inv.Release(dana)
	require.Equal(t, []string{"4A"}, heldBy(inv, dana))
	require.ErrorIs(t, inv.Hold(dana, []string{"4B"}), ErrAlreadyConfirmed)
	require.Error(t, inv.Hold(yosi, []string{"4A"}))
}

func TestConfirmWithoutHold(t *testing.T) {
	inv := New([]string{"4A"})
	require.ErrorIs(t, inv.Confirm(dana), ErrNothingHeld)
}

func TestNewFlightIsFullyAvailable(t *testing.T) {
	require.Equal(t, []Seat{
		{ID: "1A", Status: SeatAvailable},
		{ID: "1B", Status: SeatAvailable},
	}, New([]string{"1A", "1B"}).Seats)
}

func TestHoldMarksOnlyRequestedSeats(t *testing.T) {
	inv := New([]string{"4A", "4B", "4C"})
	require.NoError(t, inv.Hold(dana, []string{"4C", "4A"}))
	require.Equal(t, []Seat{
		{ID: "4A", Status: SeatHeld, OrderID: dana},
		{ID: "4B", Status: SeatAvailable},
		{ID: "4C", Status: SeatHeld, OrderID: dana},
	}, inv.Seats)
}

func TestChangeCanAddSeats(t *testing.T) {
	inv := New([]string{"4A", "4B"})
	require.NoError(t, inv.Hold(dana, []string{"4A"}))
	require.NoError(t, inv.Hold(dana, []string{"4A", "4B"}))
	require.Equal(t, []string{"4A", "4B"}, heldBy(inv, dana))
}

func TestUnavailableErrorListsEveryTakenSeat(t *testing.T) {
	inv := New([]string{"4A", "4B", "4C"})
	require.NoError(t, inv.Hold(dana, []string{"4A"}))
	require.NoError(t, inv.Confirm(dana))
	require.NoError(t, inv.Hold(yosi, []string{"4C"}))

	err := inv.Hold("order-noa", []string{"4C", "4B", "4A"})

	var unavailable *SeatsUnavailableError
	require.ErrorAs(t, err, &unavailable)
	require.Equal(t, []string{"4C", "4A"}, unavailable.Seats)
	require.EqualError(t, err, "seats unavailable: 4C, 4A")
}

func TestReleasedSeatsCanBeHeldByAnother(t *testing.T) {
	inv := New([]string{"4A"})
	require.NoError(t, inv.Hold(dana, []string{"4A"}))
	inv.Release(dana)
	require.NoError(t, inv.Hold(yosi, []string{"4A"}))
	require.Equal(t, []string{"4A"}, heldBy(inv, yosi))
}

func TestReleaseAndConfirmTouchOnlyTheirOrder(t *testing.T) {
	inv := New([]string{"4A", "4B", "4C"})
	require.NoError(t, inv.Hold(dana, []string{"4A"}))
	require.NoError(t, inv.Hold(yosi, []string{"4B"}))

	require.NoError(t, inv.Confirm(dana))
	require.Equal(t, SeatHeld, inv.Seats[1].Status)
	inv.Release("order-stranger")
	inv.Release("")
	require.Equal(t, []Seat{
		{ID: "4A", Status: SeatSold, OrderID: dana},
		{ID: "4B", Status: SeatHeld, OrderID: yosi},
		{ID: "4C", Status: SeatAvailable},
	}, inv.Seats)
}

func TestConfirmAfterReleaseFails(t *testing.T) {
	inv := New([]string{"4A"})
	require.NoError(t, inv.Hold(dana, []string{"4A"}))
	inv.Release(dana)
	require.ErrorIs(t, inv.Confirm(dana), ErrNothingHeld)
	require.ErrorIs(t, inv.Confirm(""), ErrNothingHeld)
}

func TestCheckHoldChangesNothing(t *testing.T) {
	inv := New([]string{"4A", "4B"})
	require.NoError(t, inv.Hold(dana, []string{"4A"}))
	before := slices.Clone(inv.Seats)
	require.NoError(t, inv.CheckHold(dana, []string{"4B"}))
	require.Equal(t, before, inv.Seats)
}

// Random operations must never break the rules, whatever order they come in.
func TestRandomOperationsKeepInvariants(t *testing.T) {
	ids := []string{"1A", "1B", "1C", "1D", "1E", "1F"}
	orders := []string{"o1", "o2", "o3", "o4"}

	for seed := range uint64(500) {
		rng := rand.New(rand.NewPCG(seed, 0))

		inv := New(ids)
		for step := range 40 {
			before := slices.Clone(inv.Seats)
			order := orders[rng.IntN(len(orders))]
			where := fmt.Sprintf("seed %d step %d", seed, step)

			switch op := rng.IntN(10); {
			case op < 7:
				var want []string
				for _, i := range rng.Perm(len(ids))[:rng.IntN(4)] {
					want = append(want, ids[i])
				}

				if err := inv.Hold(order, want); err != nil {
					require.Equal(t, before, inv.Seats, "%s: failed hold changed state", where)
				} else {
					require.ElementsMatch(t, want, heldBy(inv, order), where)
				}
			case op < 9:
				inv.Release(order)
			default:
				if err := inv.Confirm(order); err != nil {
					require.Equal(t, before, inv.Seats, "%s: failed confirm changed state", where)
				}
			}

			for i, seat := range inv.Seats {
				require.Equal(t, ids[i], seat.ID, where)
				require.Equal(t, seat.Status == SeatAvailable, seat.OrderID == "", where)

				if before[i].Status == SeatSold {
					require.Equal(t, before[i], seat, "%s: sold seat changed", where)
				}

				if before[i].Status != SeatAvailable && before[i].OrderID != order {
					require.Equal(t, before[i], seat, "%s: another order's seat changed", where)
				}
			}
		}
	}
}
