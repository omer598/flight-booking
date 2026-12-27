//go:build IntegrationTests || e2eTest

// Package pgtest runs tests against a real PostgreSQL server.
package pgtest

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

const image = "postgres:17-alpine"

// Server is a PostgreSQL server in a Docker container of its own.
type Server struct {
	container string
	address   string
}

// Start starts a server and removes it when the test ends. Like a missing
// Temporal CLI, a missing Docker is a failure, not a skip.
func Start(t *testing.T) *Server {
	t.Helper()

	s := &Server{}
	s.container = docker(t, "run", "--detach", "--env", "POSTGRES_PASSWORD=test",
		"--publish", "127.0.0.1::5432", "--tmpfs", "/var/lib/postgresql/data", image, "-c", "fsync=off")
	t.Cleanup(func() { docker(t, "rm", "--force", "--volumes", s.container) })
	s.address = strings.Fields(docker(t, "port", s.container, "5432/tcp"))[0]
	require.Eventually(t, func() bool {
		conn, err := pgx.Connect(context.Background(), s.url("postgres"))
		if err != nil {
			return false
		}

		return conn.Close(context.Background()) == nil
	}, 60*time.Second, 100*time.Millisecond, "PostgreSQL did not start")

	return s
}

func (this *Server) url(database string) string {
	url := fmt.Sprintf("postgres://postgres:test@%s/%s?connect_timeout=2", this.address, database)

	return url
}

// NewDatabase creates an empty database and returns its URL.
func (this *Server) NewDatabase(t *testing.T, name string) string {
	t.Helper()
	Exec(t, this.url("postgres"), "CREATE DATABASE "+pgx.Identifier{name}.Sanitize())

	return this.url(name)
}

// Kill ends the server, as a crash would.
func (this *Server) Kill(t *testing.T) {
	t.Helper()
	docker(t, "kill", this.container)
}

// Refuse makes a database refuse all connections, as during an outage, until
// Accept. The data stays.
func (this *Server) Refuse(t *testing.T, name string) {
	t.Helper()
	Exec(t, this.url("postgres"), "ALTER DATABASE "+pgx.Identifier{name}.Sanitize()+" ALLOW_CONNECTIONS false")
	Exec(t, this.url("postgres"), "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = '"+name+"'")
}

func (this *Server) Accept(t *testing.T, name string) {
	t.Helper()
	Exec(t, this.url("postgres"), "ALTER DATABASE "+pgx.Identifier{name}.Sanitize()+" ALLOW_CONNECTIONS true")
}

// Exec runs SQL statements, as an operator with psql would.
func Exec(t *testing.T, url, sql string) {
	t.Helper()

	conn, err := pgx.Connect(t.Context(), url)
	require.NoError(t, err)

	defer func() { require.NoError(t, conn.Close(context.Background())) }()

	_, err = conn.Exec(t.Context(), sql)
	require.NoError(t, err)
}

// Count returns the number that a query finds.
func Count(t *testing.T, url, sql string) int {
	t.Helper()

	conn, err := pgx.Connect(t.Context(), url)
	require.NoError(t, err)

	defer func() { require.NoError(t, conn.Close(context.Background())) }()

	var n int
	require.NoError(t, conn.QueryRow(t.Context(), sql).Scan(&n))

	return n
}

func docker(t *testing.T, args ...string) string {
	t.Helper()

	output, err := exec.Command("docker", args...).CombinedOutput()
	require.NoError(t, err, "these tests need Docker: docker %s\n%s", args[0], output)

	text := strings.TrimSpace(string(output))

	return text
}
