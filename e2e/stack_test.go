//go:build e2eTest

// Package e2e tests the product the way its users meet it: the real server and
// worker programs, a real Temporal server, and a real browser. It knows nothing
// about the code inside.
package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/testsuite"

	"flight-booking/internal/catalog"
	"flight-booking/internal/safe"
	"flight-booking/internal/temporaltest"
)

// The demo flights that the tests use.
var (
	london     = catalog.Demo()[0].ID
	paris      = catalog.Demo()[1].ID
	athens     = catalog.Demo()[2].ID
	laterLY315 = catalog.Demo()[3].ID // the same flight number as london, a week later
)

var binaries string

// TestMain builds the programs once. With E2E_COVERDIR set, they record there
// which of their code ran.
func TestMain(m *testing.M) {
	os.Exit(func() int {
		var err error
		if binaries, err = os.MkdirTemp("", "flight-e2e"); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		defer os.RemoveAll(binaries)

		args := []string{"build", "-o", binaries}
		if os.Getenv("E2E_COVERDIR") != "" {
			args = append(args, "-cover", "-coverpkg=flight-booking/...")
		}

		build := exec.Command("go", append(args, "flight-booking/cmd/server", "flight-booking/cmd/worker")...)
		if output, err := build.CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "build: %v\n%s", err, output)
			return 1
		}

		return m.Run()
	}())
}

// program is a running server or worker.
type program struct {
	name   string
	cmd    *exec.Cmd
	log    *logBuffer
	exited chan struct{}
}

type logBuffer struct {
	mu   sync.Mutex
	data bytes.Buffer
}

func (this *logBuffer) Write(p []byte) (int, error) {
	this.mu.Lock()
	defer this.mu.Unlock()

	return this.data.Write(p)
}

func (this *logBuffer) String() string {
	this.mu.Lock()
	defer this.mu.Unlock()

	return this.data.String()
}

func start(t *testing.T, name string, env ...string) *program {
	t.Helper()
	p, err := launch(t, name, env...)
	require.NoError(t, err)

	return p
}

// launch is start for other goroutines, which must not end the test.
func launch(t *testing.T, name string, env ...string) (*program, error) {
	t.Helper()

	p := &program{name: name, log: &logBuffer{}, exited: make(chan struct{})}
	p.cmd = exec.Command(filepath.Join(binaries, name))

	p.cmd.Env = append(os.Environ(), "LOG_LEVEL=info", "GOCOVERDIR="+os.Getenv("E2E_COVERDIR"))
	p.cmd.Env = append(p.cmd.Env, env...)

	p.cmd.Stdout, p.cmd.Stderr = p.log, p.log
	if err := p.cmd.Start(); err != nil {
		return nil, err
	}

	safe.Go(func() error {
		defer close(p.exited)
		return p.cmd.Wait()
	})
	t.Cleanup(func() {
		p.end(t, syscall.SIGTERM)

		if t.Failed() {
			lines := strings.Split(p.log.String(), "\n")
			t.Logf("last lines of the %s log:\n%s", name, strings.Join(lines[max(0, len(lines)-15):], "\n"))
		}
	})

	return p, nil
}

// end signals the program, waits for it, and returns its exit code.
func (this *program) end(t *testing.T, signal syscall.Signal) int {
	t.Helper()

	_ = this.cmd.Process.Signal(signal)

	return this.wait(t)
}

func (this *program) wait(t *testing.T) int {
	t.Helper()

	select {
	case <-this.exited:
	case <-time.After(20 * time.Second):
		_ = this.cmd.Process.Kill()
		t.Errorf("%s did not stop", this.name)
	}

	return this.cmd.ProcessState.ExitCode()
}

func (this *program) waitForLog(t *testing.T, text string) {
	t.Helper()
	require.Eventually(t, func() bool { return strings.Contains(this.log.String(), text) },
		10*time.Second, 50*time.Millisecond, "%s never logged %q", this.name, text)
}

// stack is the whole product, with a Temporal server of its own.
type stack struct {
	url      string
	env      []string
	temporal *testsuite.DevServer
	server   *program
	worker   *program // the first one
}

func newStack(t *testing.T, temporal testsuite.DevServerOptions, env ...string) *stack {
	t.Helper()
	s := &stack{temporal: temporaltest.Start(t, temporal)}
	address := freeAddress(t)
	s.url = "http://" + address
	s.env = append([]string{
		"SERVER_ADDRESS=" + address, "TEMPORAL_ADDRESS=" + s.temporal.FrontendHostPort(),
		"HOLD_DURATION=15m", "PAYMENT_FAILURE_RATE=0", "PAYMENT_DELAY=300ms",
	}, env...)
	s.worker = s.startWorker(t)
	s.startServer(t)

	return s
}

func freeAddress(t *testing.T) string {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	defer listener.Close()

	return listener.Addr().String()
}

func (this *stack) startWorker(t *testing.T) *program {
	t.Helper()
	return start(t, "worker", this.env...)
}

func (this *stack) startServer(t *testing.T) {
	t.Helper()
	this.server = start(t, "server", this.env...)
	require.Eventually(t, func() bool {
		r, err := this.send("GET", "/api/flights/"+london+"/seats", "")
		return err == nil && r.status == 200
	}, 20*time.Second, 100*time.Millisecond, "the server is not ready")
}

// reply is any answer of the API.
type reply struct {
	status int
	raw    string

	OrderID        string         `json:"orderId"`
	Status         string         `json:"status"`
	Seats          []string       `json:"seats"`
	TotalCents     int            `json:"totalCents"`
	Bags           map[string]int `json:"bags"`
	PaymentAttempt int            `json:"paymentAttempt"`
	Error          struct {
		Code  string   `json:"code"`
		Seats []string `json:"seats"`
	} `json:"error"`
}

// httpClient keeps the cookies of all orders. Each is sent only with requests
// for its own order.
var httpClient = &http.Client{
	Timeout:   30 * time.Second,
	Jar:       newJar(),
	Transport: &http.Transport{MaxIdleConnsPerHost: 500},
}

func newJar() http.CookieJar {
	jar, _ := cookiejar.New(nil) // never fails
	return jar
}

func (this *stack) send(method, path, body string) (reply, error) {
	request, err := http.NewRequest(method, this.url+path, strings.NewReader(body))
	if err != nil {
		return reply{}, err
	}

	response, err := httpClient.Do(request)
	if err != nil {
		return reply{}, err
	}
	defer response.Body.Close()

	raw, err := io.ReadAll(response.Body)
	if err != nil {
		return reply{}, err
	}

	r := reply{status: response.StatusCode, raw: string(raw)}
	if strings.HasPrefix(r.raw, "{") {
		err = json.Unmarshal(raw, &r)
	}

	return r, err
}

func (this *stack) call(t *testing.T, method, path, body string, wantStatus int) reply {
	t.Helper()

	r, err := this.send(method, path, body)
	require.NoError(t, err)
	require.Equal(t, wantStatus, r.status, "%s %s %.100s: %s", method, path, body, r.raw)

	return r
}

func (this *stack) newOrder(t *testing.T, flight string, seats ...string) string {
	t.Helper()

	path := "/api/orders/" + this.call(t, "POST", "/api/orders", `{"flightId":"`+flight+`"}`, 201).OrderID
	if len(seats) > 0 {
		this.call(t, "PUT", path+"/seats", seatsBody(seats...), 200)
	}

	return path
}

func seatsBody(seats ...string) string {
	body, _ := json.Marshal(map[string][]string{"seats": seats})
	return string(body)
}

const goodCode = `{"code":"12345"}`

func (this *stack) waitFor(t *testing.T, path, status string) {
	t.Helper()
	require.Eventually(t, func() bool {
		last, err := this.send("GET", path, "")
		return err == nil && last.Status == status
	}, 45*time.Second, 100*time.Millisecond, "never became %s", status)
}

// seatMap returns the status of every seat, as any visitor sees it.
func (this *stack) seatMap(t *testing.T, flight string) map[string]string {
	t.Helper()
	r := this.call(t, "GET", "/api/flights/"+flight+"/seats", "", 200)

	var seats []struct{ ID, Status string }
	require.NoError(t, json.Unmarshal([]byte(r.raw), &seats))

	statuses := make(map[string]string)
	for _, seat := range seats {
		statuses[seat.ID] = seat.Status
	}

	return statuses
}
