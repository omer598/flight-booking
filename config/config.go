// Package config loads the settings of the programs. See config.yaml for what
// each one means.
package config

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"time"

	"github.com/go-viper/mapstructure/v2"
	"github.com/spf13/viper"

	"flight-booking/internal/errs"
)

// FileVariable names the variable that points to a file with other settings.
const FileVariable = "CONFIG_FILE"

//go:embed config.yaml
var defaults []byte

// The tags are the names in config.yaml, and errors use them too.
type Config struct {
	Log      Log      `mapstructure:"log"`
	Temporal Temporal `mapstructure:"temporal"`
	Database Database `mapstructure:"database"`
	Server   Server   `mapstructure:"server"`
	Hold     Hold     `mapstructure:"hold"`
	Payment  Payment  `mapstructure:"payment"`
	Worker   Worker   `mapstructure:"worker"`
}

type Log struct {
	Level string `mapstructure:"level"`
}

type Temporal struct {
	Address string `mapstructure:"address"`
}

type Database struct {
	URL            string        `mapstructure:"url"`
	ConnectTimeout time.Duration `mapstructure:"connect_timeout"`
}

type Server struct {
	Address           string        `mapstructure:"address"`
	RequestTimeout    time.Duration `mapstructure:"request_timeout"`
	ReadHeaderTimeout time.Duration `mapstructure:"read_header_timeout"`
	ReadTimeout       time.Duration `mapstructure:"read_timeout"`
	ShutdownTimeout   time.Duration `mapstructure:"shutdown_timeout"`
}

type Hold struct {
	Duration time.Duration `mapstructure:"duration"`
}

type Payment struct {
	MaxAttempts       int           `mapstructure:"max_attempts"`
	ValidationTimeout time.Duration `mapstructure:"validation_timeout"`
	RetryPause        time.Duration `mapstructure:"retry_pause"`

	FailureRate float64       `mapstructure:"failure_rate"`
	Delay       time.Duration `mapstructure:"delay"`
}

type Worker struct {
	StickyTimeout    time.Duration `mapstructure:"sticky_timeout"`
	StopTimeout      time.Duration `mapstructure:"stop_timeout"`
	UpdatesPerFlight int           `mapstructure:"updates_per_flight"`
}

// Load reads the defaults, then the file named by CONFIG_FILE, if any, then the
// environment. A setting that is unknown or makes no sense is an error.
func Load() (Config, error) {
	v := viper.New()
	v.SetConfigType("yaml")

	if err := v.ReadConfig(bytes.NewReader(defaults)); err != nil {
		return Config{}, errs.Wrapf(err, "config.yaml")
	}

	file := os.Getenv(FileVariable)
	if file != "" {
		v.SetConfigFile(file)

		if err := v.MergeInConfig(); err != nil {
			return Config{}, errs.Wrapf(err, "%s=%s", FileVariable, file)
		}
	}

	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_")) // hold.duration is HOLD_DURATION
	v.AutomaticEnv()

	var c Config
	if err := v.UnmarshalExact(&c, viper.DecodeHook(duration)); err != nil {
		return Config{}, errs.Wrapf(err, "%s=%s", FileVariable, file)
	}

	err := c.check()

	return c, errs.Wrapf(err, "%s=%s", FileVariable, file)
}

// duration parses a time such as 10s. Without this check, a plain 10 in the file
// would silently mean 10 nanoseconds.
func duration(_, to reflect.Type, value any) (any, error) {
	if to != reflect.TypeFor[time.Duration]() {
		return value, nil
	}

	text, ok := value.(string)
	if !ok {
		return nil, fmt.Errorf("%v needs a unit, such as %vs", value, value)
	}

	return time.ParseDuration(text)
}

var _ mapstructure.DecodeHookFuncType = duration

func (this Config) check() error {
	var problems []error

	require := func(ok bool, key, rule string, value any) {
		if !ok {
			problem := fmt.Errorf("%s must be %s, not %v", key, rule, value)
			problems = append(problems, problem)
		}
	}

	durations := map[string]time.Duration{
		"database.connect_timeout":   this.Database.ConnectTimeout,
		"server.request_timeout":     this.Server.RequestTimeout,
		"server.read_header_timeout": this.Server.ReadHeaderTimeout,
		"server.read_timeout":        this.Server.ReadTimeout,
		"server.shutdown_timeout":    this.Server.ShutdownTimeout,
		"hold.duration":              this.Hold.Duration,
		"payment.validation_timeout": this.Payment.ValidationTimeout,
		"payment.retry_pause":        this.Payment.RetryPause,
		"worker.sticky_timeout":      this.Worker.StickyTimeout,
		"worker.stop_timeout":        this.Worker.StopTimeout,
	}
	for key, value := range durations {
		require(value > 0, key, "above 0", value)
	}

	require(this.Payment.MaxAttempts >= 1, "payment.max_attempts", "at least 1", this.Payment.MaxAttempts)
	require(this.Payment.FailureRate >= 0 && this.Payment.FailureRate <= 1,
		"payment.failure_rate", "from 0 to 1", this.Payment.FailureRate)
	require(this.Payment.Delay >= 0, "payment.delay", "0 or more", this.Payment.Delay)
	require(this.Worker.UpdatesPerFlight >= 1 && this.Worker.UpdatesPerFlight <= 10,
		"worker.updates_per_flight", "from 1 to 10", this.Worker.UpdatesPerFlight)

	allProblems := errors.Join(problems...)

	return allProblems
}
