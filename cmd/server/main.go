// Command server serves the REST API and the web app.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"go.temporal.io/sdk/client"
	sdklog "go.temporal.io/sdk/log"

	"flight-booking/config"
	"flight-booking/internal/api"
	"flight-booking/internal/booking"
	"flight-booking/internal/catalog"
	"flight-booking/internal/catalog/postgres"
	"flight-booking/internal/errs"
	"flight-booking/internal/inventory"
	"flight-booking/internal/logging"
	"flight-booking/internal/order"
	"flight-booking/internal/safe"
	"flight-booking/web"
)

func main() {
	if err := run(); err != nil {
		slog.Error("server stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	settings, err := config.Load()
	if err != nil {
		return errs.Wrapf(err, "settings")
	}

	logger, err := logging.New(os.Stderr, settings.Log.Level)
	if err != nil {
		return errs.Wrapf(err, "log.level")
	}

	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	temporalClient, err := client.Dial(client.Options{
		HostPort: settings.Temporal.Address,
		Logger:   sdklog.NewStructuredLogger(logger),
	})
	if err != nil {
		return errs.Wrapf(err, "temporal.address=%s", settings.Temporal.Address)
	}
	defer temporalClient.Close()

	flights, closeFlights, err := openCatalog(ctx, settings.Database)
	if err != nil {
		return errs.Wrapf(err, "database.url")
	}
	defer closeFlights()

	service := &booking.Service{
		Client: temporalClient, Catalog: flights, TaskQueue: inventory.TaskQueue, HoldDuration: settings.Hold.Duration,
		Payment: order.PaymentRules{
			MaxAttempts:       settings.Payment.MaxAttempts,
			ValidationTimeout: settings.Payment.ValidationTimeout,
			RetryPause:        settings.Payment.RetryPause,
		},
	}

	server := &http.Server{
		Addr:              settings.Server.Address,
		Handler:           api.NewHandler(service, web.Files, settings.Server.RequestTimeout),
		ReadHeaderTimeout: settings.Server.ReadHeaderTimeout,
		ReadTimeout:       settings.Server.ReadTimeout,
	}

	failed := safe.Go(server.ListenAndServe)
	slog.Info("listening", "url", "http://"+server.Addr)

	select {
	case err := <-failed:
		return errs.Wrapf(err, "addr=%s", server.Addr)
	case <-ctx.Done():
	}

	shutdown, cancel := context.WithTimeout(context.Background(), settings.Server.ShutdownTimeout)
	defer cancel()

	if err := server.Shutdown(shutdown); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return errs.Wrapf(err, "addr=%s", server.Addr)
	}

	return nil
}

// openCatalog uses a few fixed demo flights when there is no database, so that
// the system also runs without one. A new database starts with the same flights.
func openCatalog(ctx context.Context, database config.Database) (catalog.Source, func(), error) {
	if database.URL == "" {
		slog.Info("no database.url, selling the demo flights")
		return catalog.Demo(), func() {}, nil
	}

	ctx, cancel := context.WithTimeout(ctx, database.ConnectTimeout)
	defer cancel()

	flights, err := postgres.Open(ctx, database.URL, catalog.Demo())
	if err != nil {
		return nil, nil, errs.Wrapf(err, "open")
	}

	return flights, flights.Close, nil
}
