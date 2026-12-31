// Command worker runs the booking workflows.
package main

import (
	"context"
	"log/slog"
	"os"

	"go.temporal.io/sdk/client"
	sdklog "go.temporal.io/sdk/log"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"flight-booking/config"
	"flight-booking/internal/errs"
	"flight-booking/internal/inventory"
	"flight-booking/internal/logging"
	"flight-booking/internal/order"
	"flight-booking/internal/payment"
	"flight-booking/internal/payment/postgres"
)

func main() {
	if err := run(); err != nil {
		slog.Error("worker stopped", "error", err)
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

	c, err := client.Dial(client.Options{
		HostPort: settings.Temporal.Address,
		Logger:   sdklog.NewStructuredLogger(logger),
	})
	if err != nil {
		return errs.Wrapf(err, "temporal.address=%s", settings.Temporal.Address)
	}
	defer c.Close()

	ledger, closeLedger, err := openLedger(settings.Database)
	if err != nil {
		return errs.Wrapf(err, "database.url")
	}
	defer closeLedger()

	w := worker.New(c, inventory.TaskQueue, worker.Options{
		StickyScheduleToStartTimeout: settings.Worker.StickyTimeout,
		// Without it, stopping cuts off a payment check, which costs the customer one
		// of the attempts.
		WorkerStopTimeout: settings.Worker.StopTimeout,
		// The default is 2 requests for work at a time, and when hundreds of orders
		// start at once, most of them wait for a turn. This grows with the load.
		WorkflowTaskPollerBehavior: worker.NewPollerBehaviorAutoscaling(worker.PollerBehaviorAutoscalingOptions{}),
	})
	w.RegisterWorkflow(inventory.FlightWorkflow)
	w.RegisterWorkflowWithOptions(order.Workflow, workflow.RegisterOptions{Name: order.WorkflowName})
	w.RegisterActivity(&order.Activities{
		Flights:  &order.TemporalFlights{Client: c, MaxUpdates: settings.Worker.UpdatesPerFlight},
		Payments: provider{payment.Simulator{FailureRate: settings.Payment.FailureRate, Delay: settings.Payment.Delay}, ledger},
		Notifier: order.LogNotifier{},
	})

	err = w.Run(worker.InterruptCh())

	return errs.Wrapf(err, "taskQueue=%s", inventory.TaskQueue)
}

// provider is the simulated payment provider: random validation, real records.
type provider struct {
	payment.Simulator
	payment.Ledger
}

// openLedger keeps charges in memory when there is no database, so that the
// demo also runs without one.
func openLedger(database config.Database) (payment.Ledger, func(), error) {
	if database.URL == "" {
		slog.Warn("no database.url, charges are forgotten when this worker stops")
		return &payment.Memory{}, func() {}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), database.ConnectTimeout)
	defer cancel()

	ledger, err := postgres.Open(ctx, database.URL)
	if err != nil {
		return nil, nil, errs.Wrapf(err, "open")
	}

	return ledger, ledger.Close, nil
}
