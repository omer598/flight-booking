// Package errs adds context to errors: where they passed, and with what
// arguments. The context is part of the message, not a separate stack trace,
// because Temporal carries only messages from one process to another.
package errs

import (
	"errors"
	"fmt"
	"path/filepath"
	"runtime"

	"go.temporal.io/sdk/temporal"
)

// Wrapf adds the calling function, its file and line, and a message to err. It
// returns nil if err is nil. Put the function's arguments in the message, but
// never a payment code: these messages reach the logs and Temporal's history.
//
// Temporal reads only the outermost error when it decides whether to retry. An
// error that holds an ApplicationError is therefore wrapped in one just like it.
//
// Do not wrap a workflow's cancellation or continue-as-new error: they tell
// Temporal how the workflow ended.
func Wrapf(err error, format string, args ...any) error {
	if err == nil {
		return nil
	}

	message := caller() + " " + fmt.Sprintf(format, args...)

	if appErr, ok := errors.AsType[*temporal.ApplicationError](err); ok {
		options := temporal.ApplicationErrorOptions{
			NonRetryable: appErr.NonRetryable(),
			Category:     appErr.Category(),
			Cause:        err,
		}
		wrapped := temporal.NewApplicationErrorWithOptions(message, appErr.Type(), options)

		return wrapped
	}

	wrapped := fmt.Errorf("%s: %w", message, err)

	return wrapped
}

// Root returns the innermost ApplicationError, the one with the original
// message and details, or nil if there is none.
func Root(err error) *temporal.ApplicationError {
	var root *temporal.ApplicationError

	for ; err != nil; err = errors.Unwrap(err) {
		if appErr, ok := err.(*temporal.ApplicationError); ok { //nolint:errorlint // the loop unwraps
			root = appErr
		}
	}

	return root
}

// caller describes the function that called Wrapf.
func caller() string {
	pc, file, line, ok := runtime.Caller(2)
	if !ok {
		return "unknown"
	}

	function := filepath.Base(runtime.FuncForPC(pc).Name()) // drops the module path
	place := fmt.Sprintf("%s (%s:%d)", function, filepath.Base(file), line)

	return place
}
