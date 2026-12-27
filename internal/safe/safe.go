// Package safe keeps a panic in one goroutine from ending the whole program.
package safe

import (
	"fmt"
	"runtime/debug"
)

// Call runs f and returns its error. If f panics, the panic and its stack are
// returned as an error instead. Only the goroutine that panics can recover, so
// use it inside every new one:
//
//	go func() { done <- safe.Call(work) }()
//
// Do not use it in workflow code, where Temporal has to see panics itself.
func Call(f func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v\n%s", r, debug.Stack())
		}
	}()
	return f()
}
