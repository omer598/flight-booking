package api

import (
	"testing"

	"github.com/stretchr/testify/require"

	"flight-booking/internal/booking"
)

func TestSecurityHeaders(t *testing.T) {
	tests := map[string]struct {
		booking *fakeBooking
		path    string
		status  int
	}{
		"page":      {&fakeBooking{}, "/", 200},
		"API":       {&fakeBooking{}, "/api/flights", 200},
		"error":     {&fakeBooking{err: booking.ErrOrderNotFound}, orderPath, 404},
		"not found": {&fakeBooking{}, "/nope", 404},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			response, _ := call(t, tt.booking, "GET", tt.path, "")
			require.Equal(t, tt.status, response.Code)
			policy := response.Header().Get("Content-Security-Policy")
			require.Contains(t, policy, "default-src 'none'")
			require.Contains(t, policy, "script-src 'self'")
			require.Contains(t, policy, "frame-ancestors 'none'")
			require.NotContains(t, policy, "unsafe")
			require.Equal(t, "nosniff", response.Header().Get("X-Content-Type-Options"))
		})
	}
}
