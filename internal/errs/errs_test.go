package errs

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"
)

type service struct{}

func (*service) book(err error) error { return Wrapf(err, "flight=%s seats=%v", "LY1", []string{"4A"}) }

func TestWrapfSaysWhereAndWithWhat(t *testing.T) {
	cause := errors.New("connection lost")
	err := (&service{}).book(cause)
	require.ErrorIs(t, err, cause)
	require.Regexp(t, `^errs\.\(\*service\)\.book \(errs_test\.go:\d+\) flight=LY1 seats=\[4A\]: connection lost$`, err.Error())
}

func TestWrapfOfNilIsNil(t *testing.T) {
	require.NoError(t, Wrapf(nil, "flight=%s", "LY1"))
}

func seatTaken() error {
	return temporal.NewApplicationErrorWithOptions("seat taken", "SeatsUnavailable", temporal.ApplicationErrorOptions{
		NonRetryable: true, Category: temporal.ApplicationErrorCategoryBenign, Details: []any{[]string{"4A"}},
	})
}

// Temporal looks only at the outermost error. If wrapping hid what it is, a
// taken seat would be retried forever.
func TestWrapfKeepsTemporalBehavior(t *testing.T) {
	err := Wrapf(Wrapf(seatTaken(), "inner"), "outer")
	outermost, ok := err.(*temporal.ApplicationError) //nolint:errorlint // only the outermost counts
	require.True(t, ok)
	require.Equal(t, "SeatsUnavailable", outermost.Type())
	require.True(t, outermost.NonRetryable())
	require.Equal(t, temporal.ApplicationErrorCategoryBenign, outermost.Category())
	require.ErrorContains(t, err, "inner")
	require.ErrorContains(t, err, "outer")

	retryable := Wrapf(temporal.NewApplicationError("busy", "Busy"), "outer")
	outermost, ok = retryable.(*temporal.ApplicationError) //nolint:errorlint // as above
	require.True(t, ok)
	require.False(t, outermost.NonRetryable())
}

func TestRootIsTheOriginalError(t *testing.T) {
	root := Root(Wrapf(Wrapf(seatTaken(), "inner"), "outer"))
	require.Equal(t, "seat taken", root.Message())

	var seats []string
	require.NoError(t, root.Details(&seats))
	require.Equal(t, []string{"4A"}, seats)
	require.Nil(t, Root(errors.New("plain")))
}
