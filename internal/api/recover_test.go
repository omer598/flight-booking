package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/require"

	"flight-booking/internal/order"
)

type panickingBooking struct{ fakeBooking }

func (*panickingBooking) Order(context.Context, string) (order.State, error) {
	panic("secret detail")
}

func TestPanicBecomesInternalError(t *testing.T) {
	server := httptest.NewServer(NewHandler(&panickingBooking{}, fstest.MapFS{}, 15*time.Second))
	defer server.Close()

	request, err := http.NewRequest("GET", server.URL+orderPath, nil)
	require.NoError(t, err)
	request.AddCookie(&http.Cookie{Name: ownerCookie, Value: ownerSecret})
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)

	defer response.Body.Close()

	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.Equal(t, 500, response.StatusCode)
	require.Equal(t, "application/json", response.Header.Get("Content-Type"))
	require.JSONEq(t, `{"error":{"code":"Internal","message":"Something went wrong."}}`, string(body))

	response, err = http.Get(server.URL + "/api/flights")
	require.NoError(t, err)

	defer response.Body.Close()

	require.Equal(t, 200, response.StatusCode, "the server must keep working")
}

// Once part of a response is out, an error cannot replace it. Cutting the
// connection at least tells the client that the response is incomplete.
func TestPanicMidResponseCutsConnection(t *testing.T) {
	aborts := func(name string, handler http.HandlerFunc) {
		t.Run(name, func(t *testing.T) {
			recorder := httptest.NewRecorder()

			require.PanicsWithValue(t, http.ErrAbortHandler, func() {
				withRecovery(handler).ServeHTTP(recorder, httptest.NewRequest("GET", "/", nil))
			})
			require.NotContains(t, recorder.Body.String(), "Internal")
		})
	}
	aborts("after body", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("[1,"))

		panic("late")
	})
	aborts("after status", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(200)
		panic("late")
	})
	aborts("deliberate abort", func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	})
}
