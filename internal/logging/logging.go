// Package logging sets up the log format shared by all programs.
package logging

import (
	"fmt"
	"io"
	"log/slog"
)

// New returns a logger that drops messages below level: debug, info, warn or
// error.
func New(w io.Writer, level string) (*slog.Logger, error) {
	var minimum slog.Level
	if err := minimum.UnmarshalText([]byte(level)); err != nil {
		return nil, fmt.Errorf("log level %q: %w", level, err)
	}

	handler := slog.NewTextHandler(w, &slog.HandlerOptions{Level: minimum})
	logger := slog.New(handler)

	return logger, nil
}
