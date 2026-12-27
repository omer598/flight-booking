package api

import (
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
)

// withRecovery answers a panic in a handler with an ordinary 500. net/http
// would survive the panic too, but would just drop the connection.
func withRecovery(next http.Handler) http.Handler {
	handler := func(w http.ResponseWriter, r *http.Request) {
		tracked := &trackingWriter{ResponseWriter: w}

		defer func() {
			recovered := recover()
			if recovered == nil {
				return
			}

			if recovered == http.ErrAbortHandler { //nolint:errorlint // net/http compares it this way too
				panic(recovered) // a deliberate way to drop the connection
			}

			slog.Error("handler panicked", "method", r.Method, "path", r.URL.Path,
				"panic", recovered, "stack", string(debug.Stack()))

			if tracked.status != 0 {
				panic(http.ErrAbortHandler) // too late for an error response
			}

			writeError(w, fmt.Errorf("panic: %v", recovered))
		}()

		next.ServeHTTP(tracked, r)
	}

	return http.HandlerFunc(handler)
}
