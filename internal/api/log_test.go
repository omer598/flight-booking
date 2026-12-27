package api

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/require"
)

// captureLogs returns everything logged during the test, down to debug.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()

	var out bytes.Buffer

	previous := slog.Default()

	slog.SetDefault(slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	return &out
}

func TestRequestLog(t *testing.T) {
	tests := map[string]struct {
		booking            Booking
		method, path, body string
		want               []string
	}{
		"change": {&fakeBooking{}, "PUT", orderPath + "/seats", `{"seats":["1A"]}`,
			[]string{"level=INFO", "msg=request", "method=PUT", "path=" + orderPath + "/seats", "status=200", "duration="}},
		"rejected": {&fakeBooking{}, "POST", "/api/orders", `nonsense`, []string{"level=INFO", "status=400"}},
		"polling":  {&fakeBooking{}, "GET", orderPath, "", []string{"level=DEBUG", "status=200"}},
		"panic":    {&panickingBooking{}, "GET", orderPath, "", []string{"level=ERROR", "status=500", "secret detail"}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			request := httptest.NewRequest(tt.method, tt.path, strings.NewReader(tt.body))
			request.AddCookie(&http.Cookie{Name: ownerCookie, Value: ownerSecret})
			NewHandler(tt.booking, fstest.MapFS{}, 15*time.Second).ServeHTTP(httptest.NewRecorder(), request)

			for _, want := range tt.want {
				require.Contains(t, logs.String(), want)
			}
		})
	}
}

func TestPaymentCodeIsNotLogged(t *testing.T) {
	logs := captureLogs(t)
	call(t, &fakeBooking{}, "POST", orderPath+"/payment", `{"code":"73519"}`)
	require.Contains(t, logs.String(), "status=202")
	require.NotContains(t, logs.String(), "73519")
}
