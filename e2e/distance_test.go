//go:build e2eTest

package e2e

import (
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/testsuite"

	"flight-booking/internal/safe"
)

// TestDistantTemporal fills a flight while Temporal is 20ms away from the
// worker. A worker that asks for one task at a time then falls behind, though
// it has almost nothing to do.
func TestDistantTemporal(t *testing.T) {
	t.Parallel()
	s := newStack(t, testsuite.DevServerOptions{})
	s.worker.end(t, syscall.SIGTERM)
	s.env = append(s.env, "TEMPORAL_ADDRESS="+distant(t, s.temporal.FrontendHostPort(), 20*time.Millisecond))
	s.startWorker(t).waitForLog(t, "Started Worker")

	const customers = 60
	problems := make([]error, customers)
	began := time.Now()
	var wg sync.WaitGroup
	for i := range customers {
		wg.Go(func() {
			problems[i] = safe.Call(func() error { return s.pick(fmt.Sprintf("%d%c", i/6+1, 'A'+i%6)) })
		})
	}
	wg.Wait()
	require.NoError(t, errors.Join(problems...))
	took := time.Since(began)
	t.Logf("%d customers got their seats in %s", customers, took.Round(time.Millisecond))
	require.Less(t, took, 5*time.Second)
}

func (this *stack) pick(seat string) error {
	order, err := this.send("POST", "/api/orders", `{"flightId":"LY315"}`)
	if err != nil {
		return err
	}
	r, err := this.send("PUT", "/api/orders/"+order.OrderID+"/seats", seatsBody(seat))
	if err != nil {
		return err
	}
	if r.status != 200 {
		return fmt.Errorf("seat %s: status %d %s", seat, r.status, r.raw)
	}
	return nil
}

// distant returns an address that leads to target, with a delay each way.
func distant(t *testing.T, target string, delay time.Duration) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { listener.Close() })
	go func() {
		_ = safe.Call(func() error {
			for {
				near, err := listener.Accept()
				if err != nil {
					return err
				}
				far, err := net.Dial("tcp", target)
				if err != nil {
					near.Close()
					continue
				}
				go func() { _ = safe.Call(func() error { return carry(far, near, delay) }) }()
				go func() { _ = safe.Call(func() error { return carry(near, far, delay) }) }()
			}
		})
	}()
	return listener.Addr().String()
}

// carry copies from one connection to the other. What it reads waits out the
// delay in a queue, so the delay does not limit how much gets through.
func carry(to, from net.Conn, delay time.Duration) error {
	type piece struct {
		data []byte
		due  time.Time
	}
	pieces := make(chan piece, 10000)
	go func() {
		defer to.Close()
		_ = safe.Call(func() error {
			for p := range pieces {
				time.Sleep(time.Until(p.due))
				if _, err := to.Write(p.data); err != nil {
					from.Close() // ends the reading below
					return err
				}
			}
			return nil
		})
	}()
	defer close(pieces)
	for {
		data := make([]byte, 32<<10)
		n, err := from.Read(data)
		if n > 0 {
			pieces <- piece{data[:n], time.Now().Add(delay)}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}
