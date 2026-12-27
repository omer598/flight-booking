//go:build IntegrationTests || e2eTest

// Package temporaltest runs integration and end-to-end tests against a real Temporal server.
package temporaltest

import (
	"context"
	"io"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"
)

// StartServer starts a Temporal dev server on a free port and stops it when the
// test ends. extraArgs go to "temporal server start-dev".
func StartServer(t *testing.T, extraArgs ...string) client.Client {
	t.Helper()
	// With no cache, workers rebuild state from history on every task, exactly
	// as they would after a crash.
	worker.SetStickyWorkflowCacheSize(0)

	server := Start(t, testsuite.DevServerOptions{ExtraArgs: extraArgs})

	return server.Client()
}

// Start is StartServer for tests that need the server itself. Whoever asks for
// these tests wants them to run, so a missing CLI is a failure, not a skip.
func Start(t *testing.T, options testsuite.DevServerOptions) *testsuite.DevServer {
	t.Helper()

	cli, err := exec.LookPath("temporal")
	require.NoError(t, err, "these tests need the Temporal CLI: https://docs.temporal.io/cli")

	options.ExistingPath = cli
	options.LogLevel = "error"
	options.Stdout, options.Stderr = io.Discard, io.Discard

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	server, err := testsuite.StartDevServer(ctx, options)
	require.NoError(t, err)
	t.Cleanup(func() { _ = server.Stop() })

	return server
}

// RequireReplay replays the recorded history of a workflow's latest run, which
// fails if the workflow is not deterministic.
func RequireReplay(t *testing.T, ctx context.Context, c client.Client, workflowID string, register func(worker.WorkflowReplayer)) {
	t.Helper()

	var recorded history.History

	events := c.GetWorkflowHistory(ctx, workflowID, "", false, enums.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	for events.HasNext() {
		event, err := events.Next()
		require.NoError(t, err)

		recorded.Events = append(recorded.Events, event)
	}

	replayer := worker.NewWorkflowReplayer()
	register(replayer)
	require.NoError(t, replayer.ReplayWorkflowHistory(nil, &recorded))
}
