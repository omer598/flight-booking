package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"flight-booking/internal/order"
)

func load(t *testing.T, file string, env map[string]string) (Config, error) {
	t.Helper()

	path := ""
	if file != "" {
		path = filepath.Join(t.TempDir(), "my.yaml")
		require.NoError(t, os.WriteFile(path, []byte(file), 0o600))
	}

	t.Setenv(FileVariable, path)

	for name, value := range env {
		t.Setenv(name, value)
	}

	return Load()
}

func TestDefaults(t *testing.T) {
	c, err := load(t, "", nil)
	require.NoError(t, err)
	require.Equal(t, Config{
		Log:      Log{Level: "info"},
		Temporal: Temporal{Address: "localhost:7233"},
		Database: Database{ConnectTimeout: 15 * time.Second},
		Server: Server{Address: "localhost:8080", RequestTimeout: 15 * time.Second,
			ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, ShutdownTimeout: 10 * time.Second},
		Hold: Hold{Duration: 15 * time.Minute},
		Payment: Payment{MaxAttempts: 3, ValidationTimeout: 10 * time.Second, RetryPause: time.Second,
			FailureRate: 0.15, Delay: 2 * time.Second},
		Worker: Worker{StickyTimeout: time.Second, StopTimeout: 12 * time.Second, UpdatesPerFlight: 5},
	}, c)
}

// A worker that stops has to be able to finish a payment attempt.
func TestWorkerOutlastsPaymentAttempt(t *testing.T) {
	c, err := load(t, "", nil)
	require.NoError(t, err)
	require.Greater(t, c.Worker.StopTimeout, c.Payment.ValidationTimeout)
}

// The order package has fallbacks of its own, for orders that carry no rules.
func TestDefaultsMatchCode(t *testing.T) {
	c, err := load(t, "", nil)
	require.NoError(t, err)
	require.Equal(t, order.DefaultHoldDuration, c.Hold.Duration)
	require.Equal(t, order.PaymentRules{MaxAttempts: c.Payment.MaxAttempts,
		ValidationTimeout: c.Payment.ValidationTimeout, RetryPause: c.Payment.RetryPause}, order.DefaultPaymentRules)
	require.Equal(t, order.DefaultUpdatesPerFlight, c.Worker.UpdatesPerFlight)
}

func TestVariableBeatsFileBeatsDefaults(t *testing.T) {
	c, err := load(t, "hold: {duration: 1m}\npayment:\n  max_attempts: 5\n  retry_pause: 3s\n", map[string]string{
		"PAYMENT_MAX_ATTEMPTS": "7",
		"PAYMENT_FAILURE_RATE": "0",
		"DATABASE_URL":         "postgres://u:p@h/db",
		"LOG_LEVEL":            "", // as Compose passes a variable that is not set
	})
	require.NoError(t, err)
	require.Equal(t, 7, c.Payment.MaxAttempts, "the variable")
	require.Zero(t, c.Payment.FailureRate, "the variable")
	require.Equal(t, "postgres://u:p@h/db", c.Database.URL)
	require.Equal(t, time.Minute, c.Hold.Duration, "the file")
	require.Equal(t, 3*time.Second, c.Payment.RetryPause, "the file")
	require.Equal(t, 10*time.Second, c.Payment.ValidationTimeout, "the default, beside others from the file")
	require.Equal(t, "info", c.Log.Level)
}

func TestMistakesAreRefused(t *testing.T) {
	for name, tt := range map[string]struct {
		file string
		env  map[string]string
		want string
	}{
		"typo in a setting":     {file: "hold: {durration: 1m}", want: "durration"},
		"typo in a section":     {file: "hodl: {duration: 1m}", want: "hodl"},
		"time without a unit":   {file: "hold: {duration: 15}", want: "needs a unit"},
		"variable without unit": {env: map[string]string{"HOLD_DURATION": "15"}, want: "hold.duration"},
		"not a time":            {env: map[string]string{"HOLD_DURATION": "soon"}, want: "hold.duration"},
		"no time":               {env: map[string]string{"HOLD_DURATION": "0s"}, want: "hold.duration"},
		"negative time":         {env: map[string]string{"PAYMENT_DELAY": "-1s"}, want: "payment.delay"},
		"not a number":          {env: map[string]string{"PAYMENT_FAILURE_RATE": "often"}, want: "payment.failure_rate"},
		"not even a number":     {env: map[string]string{"PAYMENT_FAILURE_RATE": "NaN"}, want: "payment.failure_rate"},
		"percent":               {env: map[string]string{"PAYMENT_FAILURE_RATE": "15"}, want: "payment.failure_rate"},
		"no attempts":           {file: "payment: {max_attempts: 0}", want: "payment.max_attempts"},
		"above Temporal limit":  {file: "worker: {updates_per_flight: 11}", want: "worker.updates_per_flight"},
		"not YAML":              {file: "hold: [", want: "my.yaml"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := load(t, tt.file, tt.env)
			require.ErrorContains(t, err, tt.want)
		})
	}
}

func TestAllMistakesAreNamedAtOnce(t *testing.T) {
	_, err := load(t, "payment: {max_attempts: 0}\nhold: {duration: 0s}", nil)
	require.ErrorContains(t, err, "payment.max_attempts")
	require.ErrorContains(t, err, "hold.duration")
}

func TestMissingFile(t *testing.T) {
	t.Setenv(FileVariable, "/nowhere.yaml")

	_, err := Load()
	require.ErrorContains(t, err, "/nowhere.yaml")
}

func TestErrorsHideThePassword(t *testing.T) {
	_, err := load(t, "hold: {duration: 0s}", map[string]string{"DATABASE_URL": "postgres://u:secret@h/db"})
	require.Error(t, err)
	require.NotContains(t, err.Error(), "secret")
}
