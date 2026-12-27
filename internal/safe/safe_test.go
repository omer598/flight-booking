package safe

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCallReturnsResult(t *testing.T) {
	want := errors.New("failed")
	require.NoError(t, Call(func() error { return nil }))
	require.Equal(t, want, Call(func() error { return want }))
}

func explode() error {
	var seats map[string]int
	seats["1A"] = 1 //nolint:staticcheck // the panic is the point
	return nil
}

func TestCallTurnsPanicIntoError(t *testing.T) {
	failed := make(chan error, 1)
	go func() { failed <- Call(explode) }()

	err := <-failed
	require.ErrorContains(t, err, "assignment to entry in nil map")
	require.ErrorContains(t, err, "safe.explode", "the stack must show where it happened")
}
