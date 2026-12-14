// Package testdb gives tests a real PostgreSQL. It uses TEST_DATABASE_URL when
// set (CI does), and otherwise starts a temporary server from a downloaded
// binary, without Docker.
package testdb

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strings"
	"testing"
	"uuid"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kaikrmen/hookrelay/internal/secretbox"
	"github.com/kaikrmen/hookrelay/internal/store"
)

var serverURL string

// Main is the body of TestMain for packages that need the database.
func Main(m *testing.M) int {
	serverURL = os.Getenv("TEST_DATABASE_URL")
	if serverURL != "" {
		return m.Run()
	}
	stop, err := startServer()
	if err != nil {
		fmt.Fprintln(os.Stderr, "start test database:", err)
		return 1
	}
	defer stop()
	return m.Run()
}

func startServer() (func(), error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()

	dir, err := os.MkdirTemp("", "hookrelay-pg-")
	if err != nil {
		return nil, err
	}
	server := embeddedpostgres.NewDatabase(embeddedpostgres.DefaultConfig().
		Version(embeddedpostgres.V18).Port(uint32(port)).RuntimePath(dir).Logger(io.Discard))
	if err := server.Start(); err != nil {
		return nil, err
	}
	serverURL = fmt.Sprintf("postgres://postgres:postgres@127.0.0.1:%d/postgres?sslmode=disable", port)
	return func() {
		_ = server.Stop()
		_ = os.RemoveAll(dir)
	}, nil
}

// New returns a store on its own empty database, and a plain pool on the same
// database for tests that need to look at rows or move time.
func New(t *testing.T) (*store.Store, *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	admin := connect(t, serverURL)
	name := "test_" + strings.ReplaceAll(uuid.New().String(), "-", "")
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)") })

	u, err := url.Parse(serverURL)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	box, err := secretbox.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(ctx, u.String(), 8, box)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s, connect(t, u.String())
}

func connect(t *testing.T, databaseURL string) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}
