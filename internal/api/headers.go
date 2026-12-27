package api

import (
	"net/http"
	"strings"
)

// contentPolicy tells browsers to run and load only what our own server sends.
// The web app never turns text into HTML; this is for the day someone slips.
var contentPolicy = strings.Join([]string{
	"default-src 'none'", // whatever is not listed below
	"script-src 'self'",  // files only, so neither inline scripts nor onerror="..."
	"style-src 'self'",
	"img-src data:", // the empty icon
	"connect-src 'self'",
	"base-uri 'none'",
	"form-action 'none'",     // the payment form is sent by script
	"frame-ancestors 'none'", // no other site can show the page and trick clicks
}, "; ")

func withSecurityHeaders(next http.Handler) http.Handler {
	handler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", contentPolicy)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		next.ServeHTTP(w, r)
	}

	return http.HandlerFunc(handler)
}
