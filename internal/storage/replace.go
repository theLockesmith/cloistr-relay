package storage

import (
	"context"
	"database/sql"
	"time"

	"github.com/fiatjaf/khatru"
	"github.com/nbd-wtf/go-nostr"
)

// TombstoneOnDelete records a tombstone for every event a DeleteEvent hook
// removes. Register it AFTER the backend's own delete, so a failed delete does
// not leave a tombstone for an event that is still present.
func TombstoneOnDelete(db *sql.DB) func(context.Context, *nostr.Event) error {
	return func(ctx context.Context, evt *nostr.Event) error {
		return RecordTombstone(ctx, db, evt.ID, evt.Kind, time.Now().Unix())
	}
}

// WireReplace: placeholder, replaced in the next commit.
func WireReplace(r *khatru.Relay, db *sql.DB, after ...func(context.Context, *nostr.Event) error) {}
