// Package safe keeps a panic in one goroutine from ending the whole program.
package safe

import (
	"fmt"
	"runtime/debug"
)

// Go runs f in a new goroutine and delivers its result, or its panic, as Call
// does. Only the goroutine that panics can recover, so start every one here and
// not with a go statement. The channel has room for the result, so a caller that
// does not read it leaves nothing hanging.
func Go(f func() error) <-chan error {
	result := make(chan error, 1)

	go func() { result <- Call(f) }()

	return result
}

// Call runs f and returns its error. If f panics, the panic and its stack are
// returned as an error instead. Do not use it in workflow code, where Temporal
// has to see panics itself.
func Call(f func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v\n%s", r, debug.Stack())
		}
	}()

	return f()
}
