package storage_test

import (
	"context"
	"database/sql"
	"net/url"
	"strconv"
	"sync"
	"testing"

	"git.aegis-hq.xyz/coldforge/cloistr-relay/internal/config"
	"git.aegis-hq.xyz/coldforge/cloistr-relay/internal/storage"
)

// cfgFromURL builds the relay config main would have for the test database.
func cfgFromURL(t *testing.T, raw string, async bool) *config.Config {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(u.Port())
	if port == 0 {
		port = 5432
	}
	pw, _ := u.User.Password()
	return &config.Config{
		DBHost: u.Hostname(), DBPort: port, DBName: u.Path[1:], DBUser: u.User.Username(), DBPassword: pw,
		DBMaxOpenConns: 4, DBMaxIdleConns: 4,
		DBAsyncCommit: async,
	}
}

func showSyncCommit(t *testing.T, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) string {
	t.Helper()
	var v string
	if err := q.QueryRowContext(context.Background(), "SHOW synchronous_commit").Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// every checks the setting on n connections held at once, so it is the
// pool's setting, not one lucky connection's.
func every(t *testing.T, db *sql.DB, n int) []string {
	t.Helper()
	conns := make([]*sql.Conn, n)
	for i := range conns {
		c, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		conns[i] = c
	}
	defer func() {
		for _, c := range conns {
			_ = c.Close()
		}
	}()
	var mu sync.Mutex
	var got []string
	for _, c := range conns {
		v := showSyncCommit(t, c)
		mu.Lock()
		got = append(got, v)
		mu.Unlock()
	}
	return got
}

// With DB_ASYNC_COMMIT on, every event-store connection, including inside a
// write transaction, runs with synchronous_commit off; the raw pool (tombstone
// records for NIP-09, management, bans) keeps the server default.
func TestAsyncCommitOnEventStoreWritesOnly(t *testing.T) {
	cfg := cfgFromURL(t, testDBURL(t), true)
	backend, err := storage.NewPostgresBackend(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	raw, err := storage.NewRawConnection(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()

	for i, v := range every(t, backend.DB.DB, 4) {
		if v != "off" {
			t.Errorf("event-store connection %d: synchronous_commit = %q, want off", i, v)
		}
	}

	// Inside a write transaction, the way the store and replace run.
	tx, err := backend.DB.DB.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO event (id, pubkey, created_at, kind, tags, content, sig)
		VALUES ('asynccommit-probe', 'p', 1, 1, '[]', '', '') ON CONFLICT (id) DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	if v := showSyncCommit(t, tx); v != "off" {
		t.Errorf("inside a write transaction: synchronous_commit = %q, want off", v)
	}
	_ = tx.Rollback()

	for i, v := range every(t, raw, 4) {
		if v != "on" {
			t.Errorf("raw-pool connection %d: synchronous_commit = %q, want on (the setting must not leak beyond event writes)", i, v)
		}
	}
}

// Off by default: nothing changes unless the flag is set.
func TestAsyncCommitOffByDefault(t *testing.T) {
	cfg := cfgFromURL(t, testDBURL(t), false)
	backend, err := storage.NewPostgresBackend(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	for i, v := range every(t, backend.DB.DB, 2) {
		if v != "on" {
			t.Errorf("event-store connection %d with the flag unset: synchronous_commit = %q, want on", i, v)
		}
	}
}
