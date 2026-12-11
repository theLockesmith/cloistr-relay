package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/fiatjaf/eventstore"
	"github.com/fiatjaf/khatru"
	"github.com/lib/pq"
	"github.com/nbd-wtf/go-nostr"

	"git.aegis-hq.xyz/coldforge/cloistr-relay/internal/commitgate"
	"git.aegis-hq.xyz/coldforge/cloistr-relay/internal/handlers"
)

// TombstoneOnDelete records a tombstone for every event a DeleteEvent hook
// removes. Register it AFTER the backend's own delete, so a failed delete does
// not leave a tombstone for an event that is still present.
//
// With WireReplace in place, DeleteEvent runs only for NIP-09 deletions:
// replaces no longer go through it.
func TombstoneOnDelete(db *sql.DB) func(context.Context, *nostr.Event) error {
	return func(ctx context.Context, evt *nostr.Event) error {
		return RecordTombstone(ctx, db, evt.ID, evt.Kind, time.Now().Unix())
	}
}

// ErrReplaceAbandoned is returned when the caller's commit gate was abandoned
// before the replace committed; the transaction was rolled back.
var ErrReplaceAbandoned = errors.New("replace abandoned before commit; rolled back")

// replaceLockClass namespaces the per-address advisory locks (two-int form,
// which does not overlap the single-bigint keys the DDL lock uses).
const replaceLockClass = 0x7265706c // "repl"

// WireReplace registers a ReplaceEvent hook that stores a replaceable or
// addressable event in ONE transaction on db: find the stored versions of its
// address, delete the older ones, tombstone them, insert the new one, commit.
// after runs, in order, once the commit has landed (the cross-pod publish,
// which khatru would otherwise have run as a StoreEvent hook).
//
// khatru's own replace (used when no ReplaceEvent is registered) is a lookup,
// a delete per old version, the tombstone hook per delete and the store, each
// its own autocommit: three commits on the shared WAL, and a delete that can
// land without its store, leaving the address empty. Here all of it commits or
// none of it does.
//
// Replaced versions are still tombstoned. Nothing else stops an old signed
// version from being republished and becoming current again after the current
// one is deleted by id (kind 5 with an e tag); khatru's own "a newer version
// exists" check no longer applies once the newer one is gone.
func WireReplace(r *khatru.Relay, db *sql.DB, after ...func(context.Context, *nostr.Event) error) {
	r.ReplaceEvent = append(r.ReplaceEvent, func(ctx context.Context, evt *nostr.Event) error {
		return ReplaceEvent(ctx, db, evt)
	})
	r.ReplaceEvent = append(r.ReplaceEvent, after...)
}

type storedVersion struct {
	id        string
	createdAt int64
	tags      nostr.Tags
}

// ReplaceEvent stores evt in place of the older versions of its address, in
// one transaction. It honours a commitgate on ctx: once the gate is abandoned
// it rolls back at its next step and returns ErrReplaceAbandoned, and it
// commits only after claiming the gate.
//
// It returns eventstore.ErrDupEvent, and stores nothing, when evt is already
// stored or a newer version is (khatru answers both OK, without broadcasting
// or running the after-save hooks for an event it did not store).
func ReplaceEvent(ctx context.Context, db *sql.DB, evt *nostr.Event) error {
	gate := commitgate.From(ctx)

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	d := evt.Tags.GetD()
	addr := fmt.Sprintf("%d:%s:%s", evt.Kind, evt.PubKey, d)
	// Serialise replaces of one address, so two at once cannot both see the
	// same old version and both insert.
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1, hashtext($2))`, replaceLockClass, addr); err != nil {
		return fmt.Errorf("replace lock: %w", err)
	}
	if gate.Abandoned() {
		return ErrReplaceAbandoned
	}

	// Same address match as khatru's lookup: author and kind, plus the d tag
	// (as eventstore's "d:<value>" tagvalue) for addressable kinds.
	q := `SELECT id, created_at, tags FROM event WHERE pubkey = $1 AND kind = $2`
	args := []any{evt.PubKey, evt.Kind}
	if nostr.IsAddressableKind(evt.Kind) {
		q += ` AND tagvalues && ARRAY[$3]`
		args = append(args, "d:"+d)
	}
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return fmt.Errorf("replace lookup: %w", err)
	}
	var versions []storedVersion
	for rows.Next() {
		var v storedVersion
		var tagsj []byte
		if err := rows.Scan(&v.id, &v.createdAt, &tagsj); err != nil {
			_ = rows.Close()
			return fmt.Errorf("replace lookup: %w", err)
		}
		_ = json.Unmarshal(tagsj, &v.tags)
		versions = append(versions, v)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("replace lookup: %w", err)
	}

	now := time.Now().Unix()
	var older []string
	for _, v := range versions {
		switch {
		case v.id == evt.ID:
			return eventstore.ErrDupEvent
		case isOlder(v, evt) || expired(v.tags):
			// An expired version is invisible to khatru's lookup (the relay's
			// query hook filters NIP-40 expiry), so it never blocked a newer
			// write there; it doesn't here either, and is cleaned up.
			older = append(older, v.id)
		default:
			return eventstore.ErrDupEvent // a newer version is stored
		}
	}
	if gate.Abandoned() {
		return ErrReplaceAbandoned
	}

	if len(older) > 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM event WHERE id = ANY($1)`, pq.Array(older)); err != nil {
			return fmt.Errorf("replace delete: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO deleted_event (id, kind, deleted_at) SELECT unnest($1::text[]), $2, $3
			 ON CONFLICT (id) DO NOTHING`, pq.Array(older), evt.Kind, now); err != nil {
			return fmt.Errorf("replace tombstone: %w", err)
		}
	}
	if gate.Abandoned() {
		return ErrReplaceAbandoned
	}

	tagsj, _ := json.Marshal(evt.Tags)
	res, err := tx.ExecContext(ctx, `INSERT INTO event (id, pubkey, created_at, kind, tags, content, sig)
		VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT (id) DO NOTHING`,
		evt.ID, evt.PubKey, evt.CreatedAt, evt.Kind, tagsj, evt.Content, evt.Sig)
	if err != nil {
		return fmt.Errorf("replace store: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return eventstore.ErrDupEvent
	}

	if !gate.ClaimCommit() {
		return ErrReplaceAbandoned
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("replace commit: %w", err)
	}
	committed = true
	return nil
}

// isOlder is khatru's ordering: earlier created_at, or on a tie the larger id.
func isOlder(prev storedVersion, next *nostr.Event) bool {
	return prev.createdAt < int64(next.CreatedAt) ||
		(prev.createdAt == int64(next.CreatedAt) && prev.id > next.ID)
}

// expired reports whether the relay hides an event with these tags as past its
// NIP-40 expiry. It asks the relay's own rule, so a version readers can still
// see never gives way to an older one.
func expired(tags nostr.Tags) bool {
	return handlers.IsExpired(&nostr.Event{Tags: tags})
}
