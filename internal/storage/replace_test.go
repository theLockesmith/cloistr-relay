package storage_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fasthttp/websocket"
	"github.com/fiatjaf/eventstore/postgresql"
	"github.com/fiatjaf/khatru"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
	"github.com/nbd-wtf/go-nostr"

	"git.aegis-hq.xyz/coldforge/cloistr-relay/internal/eventbudget"
	"git.aegis-hq.xyz/coldforge/cloistr-relay/internal/storage"
)

// These run the relay's real write path (khatru + eventstore + tombstones)
// against Postgres, wired as main wires it, and count the commits it makes.

// --- commit counting -------------------------------------------------------

// commitCounter counts transactions that commit: explicit COMMITs, plus
// writes made outside a transaction, each of which is its own commit.
type commitCounter struct{ n atomic.Int64 }

type pqConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ExecerContext
	driver.QueryerContext
	driver.ConnPrepareContext
}

type countingConnector struct {
	driver.Connector
	c *commitCounter
}

func (cc countingConnector) Connect(ctx context.Context) (driver.Conn, error) {
	cn, err := cc.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &countingConn{pqConn: cn.(pqConn), c: cc.c}, nil
}

type countingConn struct {
	pqConn
	c    *commitCounter
	inTx bool
}

func isWrite(q string) bool {
	q = strings.ToUpper(strings.TrimSpace(q))
	for _, p := range []string{"INSERT", "DELETE", "UPDATE"} {
		if strings.HasPrefix(q, p) {
			return true
		}
	}
	return false
}

func (cn *countingConn) BeginTx(ctx context.Context, o driver.TxOptions) (driver.Tx, error) {
	tx, err := cn.pqConn.BeginTx(ctx, o)
	if err != nil {
		return nil, err
	}
	cn.inTx = true
	return &countingTx{Tx: tx, cn: cn}, nil
}

func (cn *countingConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	r, err := cn.pqConn.ExecContext(ctx, q, args)
	if err == nil && !cn.inTx && isWrite(q) {
		cn.c.n.Add(1)
	}
	return r, err
}

func (cn *countingConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	r, err := cn.pqConn.QueryContext(ctx, q, args)
	if err == nil && !cn.inTx && isWrite(q) {
		cn.c.n.Add(1)
	}
	return r, err
}

type countingTx struct {
	driver.Tx
	cn *countingConn
}

func (tx *countingTx) Commit() error {
	tx.cn.inTx = false
	err := tx.Tx.Commit()
	if err == nil {
		tx.cn.c.n.Add(1)
	}
	return err
}

func (tx *countingTx) Rollback() error {
	tx.cn.inTx = false
	return tx.Tx.Rollback()
}

// --- harness ---------------------------------------------------------------

type writePath struct {
	t       *testing.T
	admin   *sql.DB // uncounted, for setup and assertions
	commits *commitCounter
	conn    *websocket.Conn
	sk      string
	url     string
}

var schemaSeq atomic.Int64

// newWritePath serves a relay wired like main: eventstore store/delete/query,
// tombstone on delete, the republish guard, the replace path, and optionally
// the event budget, all on a fresh schema.
func newWritePath(t *testing.T, budget time.Duration) *writePath {
	t.Helper()
	url := testDBURL(t)
	admin, err := sql.Open("postgres", url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	schema := fmt.Sprintf("replace_test_%d_%d", time.Now().UnixNano(), schemaSeq.Add(1))
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec("DROP SCHEMA " + schema + " CASCADE") })
	if _, err := admin.Exec("SET search_path TO " + schema); err != nil {
		t.Fatal(err)
	}
	// Every connection in this test, counted or not, works in the schema.
	sep := "?"
	if strings.Contains(url, "?") {
		sep = "&"
	}
	scoped := url + sep + "search_path=" + schema
	_ = admin.Close()
	admin, err = sql.Open("postgres", scoped)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })

	counter := &commitCounter{}
	connector, err := pq.NewConnector(scoped)
	if err != nil {
		t.Fatal(err)
	}
	counted := sql.OpenDB(countingConnector{Connector: connector, c: counter})
	t.Cleanup(func() { _ = counted.Close() })

	backend := &postgresql.PostgresBackend{
		DB: sqlx.NewDb(counted, "postgres"), QueryLimit: 1000, QueryIDsLimit: 500,
		QueryAuthorsLimit: 500, QueryKindsLimit: 50, QueryTagsLimit: 1000,
	}
	if err := backend.Init(); err != nil {
		t.Fatal(err)
	}
	if err := storage.EnsureTombstoneTable(counted); err != nil {
		t.Fatal(err)
	}

	r := khatru.NewRelay()
	r.StoreEvent = append(r.StoreEvent, backend.SaveEvent)
	r.DeleteEvent = append(r.DeleteEvent, backend.DeleteEvent, storage.TombstoneOnDelete(counted))
	r.QueryEvents = append(r.QueryEvents, backend.QueryEvents)
	r.RejectEvent = append(r.RejectEvent, storage.RejectRepublishedDeletionEvent(func(ctx context.Context, id string) (bool, error) {
		return storage.IsTombstoned(ctx, counted, id)
	}))
	storage.WireReplace(r, counted)
	if budget > 0 {
		eventbudget.New(budget).Apply(r)
	}

	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	conn, _, err := websocket.DefaultDialer.Dial("ws://"+srv.Listener.Addr().String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return &writePath{t: t, admin: admin, commits: counter, conn: conn, sk: nostr.GeneratePrivateKey(), url: "ws://" + srv.Listener.Addr().String()}
}

// dialAgain is a second client connection, same relay and key.
func (w *writePath) dialAgain() *writePath {
	w.t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial(w.url, nil)
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(func() { _ = conn.Close() })
	c := *w
	c.conn = conn
	return &c
}

func (w *writePath) event(kind int, createdAt int64, tags nostr.Tags) nostr.Event {
	pk, _ := nostr.GetPublicKey(w.sk)
	evt := nostr.Event{PubKey: pk, CreatedAt: nostr.Timestamp(createdAt), Kind: kind, Tags: tags, Content: fmt.Sprint(createdAt)}
	if err := evt.Sign(w.sk); err != nil {
		w.t.Fatal(err)
	}
	return evt
}

// publish sends evt and waits for its OK.
func (w *writePath) publish(evt nostr.Event) (bool, string) {
	w.t.Helper()
	if err := w.conn.WriteJSON([]any{"EVENT", evt}); err != nil {
		w.t.Fatal(err)
	}
	_ = w.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	for {
		var msg []json.RawMessage
		if err := w.conn.ReadJSON(&msg); err != nil {
			w.t.Fatalf("no OK for %s: %v", evt.ID, err)
		}
		var typ, id string
		_ = json.Unmarshal(msg[0], &typ)
		if typ != "OK" || len(msg) < 4 {
			continue
		}
		_ = json.Unmarshal(msg[1], &id)
		if id != evt.ID {
			continue
		}
		var ok bool
		var reason string
		_ = json.Unmarshal(msg[2], &ok)
		_ = json.Unmarshal(msg[3], &reason)
		return ok, reason
	}
}

func (w *writePath) mustPublish(evt nostr.Event) {
	w.t.Helper()
	if ok, reason := w.publish(evt); !ok {
		w.t.Fatalf("publish %d@%d refused: %s", evt.Kind, evt.CreatedAt, reason)
	}
}

// stored returns the ids stored for kind and author, newest first.
func (w *writePath) stored(kind int) []string {
	w.t.Helper()
	pk, _ := nostr.GetPublicKey(w.sk)
	rows, err := w.admin.Query(`SELECT id FROM event WHERE pubkey = $1 AND kind = $2 ORDER BY created_at DESC`, pk, kind)
	if err != nil {
		w.t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		_ = rows.Scan(&id)
		ids = append(ids, id)
	}
	return ids
}

func (w *writePath) tombstoned(id string) bool {
	w.t.Helper()
	var n int
	if err := w.admin.QueryRow(`SELECT count(*) FROM deleted_event WHERE id = $1`, id).Scan(&n); err != nil {
		w.t.Fatal(err)
	}
	return n == 1
}

func dTag(d string) nostr.Tags { return nostr.Tags{{"d", d}} }

// --- tests -----------------------------------------------------------------

// A replace is one transaction: the old version is removed (and tombstoned,
// see TestReplacedVersionCannotBeResurrected) and the new one stored in a
// single commit, leaving exactly one current version.
func TestReplaceIsOneCommitLeavingOneVersion(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind int
		tags nostr.Tags
	}{
		{"addressable", 30078, dTag("app")},
		{"replaceable", 10002, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWritePath(t, 0)
			v1 := w.event(tc.kind, 1000, tc.tags)
			w.mustPublish(v1)

			w.commits.n.Store(0)
			v2 := w.event(tc.kind, 2000, tc.tags)
			w.mustPublish(v2)

			if got := w.commits.n.Load(); got != 1 {
				t.Errorf("replace made %d commits, want 1", got)
			}
			if got := w.stored(tc.kind); len(got) != 1 || got[0] != v2.ID {
				t.Errorf("stored after replace = %v, want only the new version %s", got, v2.ID)
			}
			if !w.tombstoned(v1.ID) {
				t.Errorf("replaced version %s has no tombstone", v1.ID)
			}
			if w.tombstoned(v2.ID) {
				t.Errorf("current version %s was tombstoned", v2.ID)
			}
		})
	}
}

// A different d tag is a different address: it must not replace.
func TestReplaceLeavesOtherAddressesAlone(t *testing.T) {
	w := newWritePath(t, 0)
	a := w.event(30078, 1000, dTag("a"))
	b := w.event(30078, 2000, dTag("b"))
	w.mustPublish(a)
	w.mustPublish(b)
	if got := w.stored(30078); len(got) != 2 {
		t.Fatalf("stored = %v, want both addresses", got)
	}
	if w.tombstoned(a.ID) {
		t.Fatal("a different address was tombstoned")
	}
}

// An older version arriving after a newer one is not stored, and the newer
// one is untouched. khatru does this on its own; the replace path must too.
func TestOlderVersionIsNotStored(t *testing.T) {
	w := newWritePath(t, 0)
	v2 := w.event(30078, 2000, dTag("app"))
	v1 := w.event(30078, 1000, dTag("app"))
	w.mustPublish(v2)
	w.publish(v1)
	if got := w.stored(30078); len(got) != 1 || got[0] != v2.ID {
		t.Fatalf("stored = %v, want only the newer %s", got, v2.ID)
	}
	if w.tombstoned(v2.ID) || w.tombstoned(v1.ID) {
		t.Fatal("refusing an older version tombstoned something")
	}
}

// Why replaced versions keep their tombstone: if the current version is later
// deleted by id (kind 5 with an e tag), nothing else stops an old signed
// version being republished and becoming current again.
func TestReplacedVersionCannotBeResurrected(t *testing.T) {
	w := newWritePath(t, 0)
	v1 := w.event(30078, 1000, dTag("app"))
	v2 := w.event(30078, 2000, dTag("app"))
	w.mustPublish(v1)
	w.mustPublish(v2)
	w.mustPublish(w.event(5, 3000, nostr.Tags{{"e", v2.ID}}))
	if got := w.stored(30078); len(got) != 0 {
		t.Fatalf("after deleting v2, stored = %v, want none", got)
	}
	if ok, _ := w.publish(v1); ok {
		t.Fatal("an old replaced version was accepted back after the current one was deleted")
	}
	if got := w.stored(30078); len(got) != 0 {
		t.Fatalf("old version resurrected: stored = %v", got)
	}
}

// A real NIP-09 deletion still deletes and tombstones.
func TestKind5DeletionStillTombstones(t *testing.T) {
	w := newWritePath(t, 0)
	note := w.event(1, 1000, nil)
	w.mustPublish(note)
	w.mustPublish(w.event(5, 2000, nostr.Tags{{"e", note.ID}}))
	if got := w.stored(1); len(got) != 0 {
		t.Fatalf("deleted note still stored: %v", got)
	}
	if !w.tombstoned(note.ID) {
		t.Fatal("kind-5 deletion left no tombstone")
	}
	if ok, _ := w.publish(note); ok {
		t.Fatal("deleted note accepted back")
	}
}

// When the budget abandons a replace, the whole transaction rolls back: the
// previous version is intact, the new one is not stored, nothing is
// tombstoned, and the client is told to try again.
func TestAbandonedReplaceLeavesPreviousVersionIntact(t *testing.T) {
	w := newWritePath(t, 300*time.Millisecond)
	v1 := w.event(30078, 1000, dTag("app"))
	w.mustPublish(v1)

	// Hold v1's row so the replace's delete blocks past the budget.
	blocker, err := w.admin.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := blocker.Exec(`SELECT id FROM event WHERE id = $1 FOR UPDATE`, v1.ID); err != nil {
		t.Fatal(err)
	}

	v2 := w.event(30078, 2000, dTag("app"))
	ok, reason := w.publish(v2)
	if ok || !strings.Contains(reason, "try again") {
		t.Fatalf("OK=%v %q, want an explicit try-again refusal", ok, reason)
	}
	_ = blocker.Rollback()

	// Give an abandoned-but-running transaction time to finish either way.
	time.Sleep(1500 * time.Millisecond)
	if got := w.stored(30078); len(got) != 1 || got[0] != v1.ID {
		t.Fatalf("after abandoned replace, stored = %v, want only the previous version %s", got, v1.ID)
	}
	if w.tombstoned(v1.ID) {
		t.Fatal("abandoned replace tombstoned the previous version")
	}

	// And the retry the client was told to make succeeds.
	w.mustPublish(v2)
	if got := w.stored(30078); len(got) != 1 || got[0] != v2.ID {
		t.Fatalf("after retry, stored = %v, want only %s", got, v2.ID)
	}
}

// Concurrent replaces of one address leave exactly one version: the newest.
func TestConcurrentReplacesLeaveOneVersion(t *testing.T) {
	w := newWritePath(t, 0)
	const n = 8
	evts := make([]nostr.Event, n)
	for i := range evts {
		evts[i] = w.event(30078, int64(1000+i), dTag("app"))
	}
	// Separate connections so the writes really overlap.
	srvConns := make([]*writePath, n)
	for i := range srvConns {
		srvConns[i] = w.dialAgain()
	}
	var wg sync.WaitGroup
	for i := range evts {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			srvConns[i].publish(evts[i])
		}(i)
	}
	wg.Wait()
	got := w.stored(30078)
	if len(got) != 1 || got[0] != evts[n-1].ID {
		t.Fatalf("stored = %v, want only the newest %s", got, evts[n-1].ID)
	}
}
