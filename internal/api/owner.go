package api

import (
	"crypto/rand"
	"crypto/sha256"
	"net/http"
	"time"

	"github.com/google/uuid"

	"flight-booking/internal/booking"
)

// ownerCookie holds an order's secret, which only the browser that created the
// order gets. The order's ID is a hash of it. Any server can therefore check a
// request without storing or looking up anything, and an ID seen in a log or a
// screenshot does not reveal the secret.
const (
	ownerCookie    = "order"
	ownerCookieAge = 24 * time.Hour
)

func newOwnerSecret() string { return rand.Text() }

func orderIDOf(secret string) string {
	const customUUID = 8 // the UUID version for hashes other than MD5 and SHA-1

	orderID := uuid.NewHash(sha256.New(), uuid.Nil, []byte(secret), customUUID)

	return orderID.String()
}

func orderPathOf(orderID string) string { return "/api/orders/" + orderID }

// setOwner gives the browser the order's secret. The path keeps the cookies of
// different orders apart, and SameSite keeps other sites from using them.
func setOwner(w http.ResponseWriter, r *http.Request, orderID, secret string) {
	cookie := &http.Cookie{
		Name:     ownerCookie,
		Value:    secret,
		Path:     orderPathOf(orderID),
		MaxAge:   int(ownerCookieAge.Seconds()),
		HttpOnly: true,
		Secure:   r.TLS != nil, // browsers may drop secure cookies sent over plain HTTP
		SameSite: http.SameSiteStrictMode,
	}

	http.SetCookie(w, cookie)
}

// ownedOrder returns the ID of the order in the path if the request comes from
// its owner. Others get the same answer as for an order that does not exist.
func ownedOrder(r *http.Request) (string, error) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		return "", booking.ErrOrderNotFound
	}

	cookie, err := r.Cookie(ownerCookie)
	if err != nil || orderIDOf(cookie.Value) != id.String() {
		return "", booking.ErrOrderNotFound
	}

	return id.String(), nil
}

// withSameOrigin refuses changes that another site makes a browser send. It
// also covers what the cookie does not, such as creating orders.
func withSameOrigin(next http.Handler) http.Handler {
	refuse := func(w http.ResponseWriter, _ *http.Request) {
		crossOrigin := &problem{
			status: http.StatusForbidden, Code: "CrossOrigin", Message: "This request came from another site.",
		}
		writeError(w, crossOrigin)
	}

	protection := http.NewCrossOriginProtection()
	protection.SetDenyHandler(http.HandlerFunc(refuse))
	protected := protection.Handler(next)

	return protected
}
