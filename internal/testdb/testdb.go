// Package testdb finds the Postgres the database-backed tests run against.
//
// Locally an unreachable database skips those tests, so `go test ./...` works
// without one. In CI (CI=true, which GitLab sets) it FAILS the test instead:
// a skip there turns the job green without running the tests at all, which is
// how the relay's replace tests went unrun in CI after they merged (2026-12-01).
package testdb

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	_ "github.com/lib/pq" // postgres driver
)

// Required reports whether an unreachable test database must fail the test
// rather than skip it.
func Required() bool {
	v := os.Getenv("CI")
	return v == "true" || v == "1"
}

// URL returns TEST_DATABASE_URL, or fallback when it is unset, after checking
// the database answers. Unreachable: skip locally, fail in CI.
func URL(t testing.TB, fallback string) string {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		url = fallback
	}
	if url == "" {
		unavailable(t, "TEST_DATABASE_URL not set")
		return ""
	}
	db, err := sql.Open("postgres", url)
	if err != nil {
		unavailable(t, "cannot open test database: %v", err)
		return ""
	}
	defer func() { _ = db.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		unavailable(t, "cannot reach test database: %v", err)
		return ""
	}
	return url
}

// Open is URL plus an open handle, closed when the test ends.
func Open(t testing.TB, fallback string) *sql.DB {
	t.Helper()
	url := URL(t, fallback)
	db, err := sql.Open("postgres", url)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func unavailable(t testing.TB, format string, args ...any) {
	t.Helper()
	if Required() {
		t.Fatalf(format+" (CI=true: the database-backed tests must run here, not skip)", args...)
		return
	}
	t.Skipf(format, args...)
}
