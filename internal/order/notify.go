package order

import (
	"context"
	"log/slog"
)

// LogNotifier writes confirmations to the log instead of sending an email.
type LogNotifier struct{}

func (LogNotifier) SendConfirmation(_ context.Context, orderID string, seats []string, cents int64) error {
	slog.Info("booking confirmed", "order", orderID, "seats", seats, "cents", cents)
	return nil
}
