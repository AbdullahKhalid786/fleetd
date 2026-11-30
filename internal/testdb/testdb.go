// Package testdb gives tests a real, migrated PostgreSQL database.
//
// One Postgres container (testcontainers-go) is started per test binary in
// TestMain, and every test gets its own freshly created database inside it,
// so tests are isolated from each other but don't pay for a container each.
//
// Usage, once per package:
//
//	func TestMain(m *testing.M) { os.Exit(testdb.Main(m)) }
//
// and in a test:
//
//	pool := testdb.New(t)
//
// Set FLEETD_TEST_DATABASE_URL to use an existing server instead of Docker.
package testdb

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/AbdullahKhalid786/fleetd/internal/store"
)

// Image is the Postgres version used by tests.
const Image = "postgres:17-alpine"

var (
	adminURL string       // URL of the server's default database
	dbCount  atomic.Int64 // makes database names unique within the binary
)

// Main starts Postgres, runs the package's tests, stops Postgres and
// returns the exit code for os.Exit.
func Main(m *testing.M) int {
	if u := os.Getenv("FLEETD_TEST_DATABASE_URL"); u != "" {
		adminURL = u
		return m.Run()
	}
	ctx := context.Background()
	ctr, err := postgres.Run(ctx, Image,
		postgres.WithDatabase("fleetd"),
		postgres.WithUsername("fleetd"),
		postgres.WithPassword("fleetd"),
		postgres.BasicWaitStrategies(),
	)
	if err != nil {
		fmt.Fprintln(os.Stderr, "testdb: start postgres container (is Docker running?):", err)
		return 1
	}
	defer func() {
		if err := testcontainers.TerminateContainer(ctr); err != nil {
			fmt.Fprintln(os.Stderr, "testdb: terminate container:", err)
		}
	}()
	adminURL, err = ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		fmt.Fprintln(os.Stderr, "testdb: connection string:", err)
		return 1
	}
	return m.Run()
}

// NewURL creates an empty, migrated database for this test, drops it when
// the test ends, and returns its connection URL.
func NewURL(t testing.TB) string {
	t.Helper()
	if adminURL == "" {
		t.Fatal("testdb: Main was not called from TestMain")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	name := fmt.Sprintf("test_%d_%d", os.Getpid(), dbCount.Add(1))
	admin, err := pgxpool.New(ctx, adminURL)
	if err != nil {
		t.Fatalf("testdb: connect admin: %v", err)
	}
	defer admin.Close()
	// Database names can't be query parameters; name is generated above, not user input.
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatalf("testdb: create database: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		admin, err := pgxpool.New(ctx, adminURL)
		if err != nil {
			t.Errorf("testdb: connect admin for cleanup: %v", err)
			return
		}
		defer admin.Close()
		if _, err := admin.Exec(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)"); err != nil {
			t.Errorf("testdb: drop database: %v", err)
		}
	})

	u, err := url.Parse(adminURL)
	if err != nil {
		t.Fatalf("testdb: parse admin URL: %v", err)
	}
	u.Path = "/" + name
	dbURL := u.String()

	pool, err := store.Open(ctx, dbURL)
	if err != nil {
		t.Fatalf("testdb: open: %v", err)
	}
	defer pool.Close()
	if err := store.Migrate(ctx, pool); err != nil {
		t.Fatalf("testdb: migrate: %v", err)
	}
	return dbURL
}

// New creates a migrated database for this test and returns a pool
// connected to it. The pool is closed when the test ends.
func New(t testing.TB) *pgxpool.Pool {
	t.Helper()
	dbURL := NewURL(t)
	pool, err := store.Open(context.Background(), dbURL)
	if err != nil {
		t.Fatalf("testdb: open: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}
