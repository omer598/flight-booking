package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/require"

	"flight-booking/internal/catalog"
)

func serve(booking Booking, request *http.Request) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	NewHandler(booking, fstest.MapFS{}, 15*time.Second).ServeHTTP(recorder, request)

	return recorder
}

// create opens an order as a browser would, and returns its path and cookie.
func create(t *testing.T) (string, *http.Cookie) {
	t.Helper()

	response := serve(&fakeBooking{}, httptest.NewRequest("POST", "/api/orders", strings.NewReader(`{"flightId":"LY1"}`)))
	require.Equal(t, 201, response.Code)
	cookies := response.Result().Cookies()
	require.Len(t, cookies, 1)

	return response.Header().Get("Location"), cookies[0]
}

func TestOwnerCookie(t *testing.T) {
	path, cookie := create(t)
	require.True(t, cookie.HttpOnly, "scripts must not read it")
	require.Equal(t, http.SameSiteStrictMode, cookie.SameSite)
	require.Equal(t, path, cookie.Path, "it must not travel with requests for other orders")
	require.NotContains(t, path, cookie.Value)

	otherPath, otherCookie := create(t)
	require.NotEqual(t, path, otherPath)
	require.NotEqual(t, cookie.Value, otherCookie.Value)
}

// Knowing an order's ID, from a link, a log or a screenshot, is not enough.
func TestOnlyTheOwnerReachesAnOrder(t *testing.T) {
	path, cookie := create(t)
	otherPath, otherCookie := create(t)
	id := strings.TrimPrefix(path, "/api/orders/")

	requests := []struct{ method, path, body string }{
		{"GET", "", ""},
		{"PUT", "/seats", `{"seats":["1A"]}`},
		{"PUT", "/bags", `{"bags":{}}`},
		{"POST", "/payment", `{"code":"12345"}`},
	}

	tests := map[string]struct {
		path   string
		secret string
		found  bool
	}{
		"owner":                {path, cookie.Value, true},
		"other owner":          {otherPath, otherCookie.Value, true},
		"no cookie":            {path, "", false},
		"cookie of another":    {path, otherCookie.Value, false},
		"the ID as the cookie": {path, id, false},
		"half a cookie":        {path, cookie.Value[:10], false},
	}
	for name, tt := range tests {
		for _, r := range requests {
			t.Run(name+" "+r.method+r.path, func(t *testing.T) {
				request := httptest.NewRequest(r.method, tt.path+r.path, strings.NewReader(r.body))
				if tt.secret != "" {
					request.AddCookie(&http.Cookie{Name: ownerCookie, Value: tt.secret})
				}

				fake := &fakeBooking{}

				response := serve(fake, request)
				if tt.found {
					require.Less(t, response.Code, 300, response.Body)
					require.Len(t, fake.calls, 1)

					return
				}

				require.Equal(t, 404, response.Code, "the answer must not tell that the order exists")
				require.Contains(t, response.Body.String(), "OrderNotFound")
				require.Empty(t, fake.calls)
			})
		}
	}
}

func TestOwnerCookieIsNotLogged(t *testing.T) {
	logs := captureLogs(t)
	path, cookie := create(t)
	request := httptest.NewRequest("GET", path, nil)
	request.AddCookie(cookie)
	require.Equal(t, 200, serve(&fakeBooking{}, request).Code)
	require.Contains(t, logs.String(), path)
	require.NotContains(t, logs.String(), cookie.Value)
}

func TestFailedOrderHasNoCookie(t *testing.T) {
	response, _ := call(t, &fakeBooking{err: catalog.ErrFlightNotFound}, "POST", "/api/orders", `{"flightId":"nope"}`)
	require.Equal(t, 404, response.Code)
	require.Empty(t, response.Result().Cookies())
}

// Cross-site request forgery: another site makes the customer's browser act.
func TestOtherSitesCannotAct(t *testing.T) {
	tests := map[string]struct {
		method  string
		headers map[string]string
		status  int
	}{
		"own page":              {"POST", map[string]string{"Sec-Fetch-Site": "same-origin"}, 202},
		"own page, old browser": {"POST", map[string]string{"Origin": "http://example.com"}, 202},
		"not a browser":         {"POST", nil, 202},
		"other site":            {"POST", map[string]string{"Sec-Fetch-Site": "cross-site"}, 403},
		"sister site":           {"POST", map[string]string{"Sec-Fetch-Site": "same-site"}, 403},
		"other, old browser":    {"POST", map[string]string{"Origin": "https://evil.test"}, 403},
		"following a link":      {"GET", map[string]string{"Sec-Fetch-Site": "cross-site"}, 200},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			path, body := orderPath, ""
			if tt.method == "POST" {
				path, body = orderPath+"/payment", `{"code":"12345"}`
			}

			request := httptest.NewRequest(tt.method, path, strings.NewReader(body)) // to example.com
			request.AddCookie(&http.Cookie{Name: ownerCookie, Value: ownerSecret})

			for key, value := range tt.headers {
				request.Header.Set(key, value)
			}

			fake := &fakeBooking{}
			response := serve(fake, request)
			require.Equal(t, tt.status, response.Code, response.Body)

			if tt.status == 403 {
				require.Empty(t, fake.calls)
				require.Contains(t, response.Body.String(), `"code":"CrossOrigin"`)
			}
		})
	}
}
