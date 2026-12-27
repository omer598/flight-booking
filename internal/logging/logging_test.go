package logging

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLevelFiltersMessages(t *testing.T) {
	var out bytes.Buffer

	logger, err := New(&out, "warn")
	require.NoError(t, err)
	logger.Info("quiet")
	logger.Warn("loud", "seat", "4A")
	require.NotContains(t, out.String(), "quiet")
	require.Contains(t, out.String(), "loud")
	require.Contains(t, out.String(), "seat=4A")
}

func TestUnknownLevelIsAnError(t *testing.T) {
	_, err := New(&bytes.Buffer{}, "chatty")
	require.ErrorContains(t, err, "chatty")
}
