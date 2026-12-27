package api

import (
	"log/slog"
	"net/http"
	"time"
)

// withLogging writes one line per request. Bodies are left out, since they may
// hold payment codes. Browsers poll every second, so reads are logged at debug.
func withLogging(next http.Handler) http.Handler {
	handler := func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		tracked := &trackingWriter{ResponseWriter: w}

		defer func() {
			level := slog.LevelInfo

			switch {
			case tracked.status >= http.StatusInternalServerError:
				level = slog.LevelError
			case r.Method == http.MethodGet:
				level = slog.LevelDebug
			}

			slog.Log(r.Context(), level, "request", "method", r.Method, "path", r.URL.Path,
				"status", tracked.status, "duration", time.Since(started))
		}()

		next.ServeHTTP(tracked, r)
	}

	return http.HandlerFunc(handler)
}

// trackingWriter remembers the status that was sent, or 0 if none was yet.
type trackingWriter struct {
	http.ResponseWriter
	status int
}

func (this *trackingWriter) WriteHeader(status int) {
	if this.status == 0 {
		this.status = status
	}

	this.ResponseWriter.WriteHeader(status)
}

func (this *trackingWriter) Write(data []byte) (int, error) {
	if this.status == 0 {
		this.status = http.StatusOK
	}

	return this.ResponseWriter.Write(data)
}

// Unwrap lets http.ResponseController reach the original writer.
func (this *trackingWriter) Unwrap() http.ResponseWriter { return this.ResponseWriter }
