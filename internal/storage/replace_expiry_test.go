package storage_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/nbd-wtf/go-nostr"

	"git.aegis-hq.xyz/coldforge/cloistr-relay/internal/handlers"
)

// A stored version gives way to an OLDER one only when the relay already hides
// it as expired. The rule is the relay's own (handlers.IsExpired): the first
// expiration tag that parses, and zero or less means no expiry.
func TestOlderVersionReplacesOnlyWhatTheRelayHides(t *testing.T) {
	now := time.Now().Unix()
	past, future := fmt.Sprint(now-3600), fmt.Sprint(now+86400)

	for _, k := range []struct {
		name string
		kind int
		tags nostr.Tags
	}{
		{"replaceable", 10002, nil},
		{"addressable", 30078, dTag("app")},
	} {
		for _, tc := range []struct {
			name   string
			values []string // expiration tags of the stored, newer version
			hidden bool
		}{
			{"no expiry", nil, false},
			{"future", []string{future}, false},
			{"zero", []string{"0"}, false},
			{"negative", []string{"-5"}, false},
			{"zero then past", []string{"0", past}, false},
			{"future then past", []string{future, past}, false},
			{"invalid then future", []string{"soon", future}, false},
			{"expired", []string{past}, true},
			{"past then future", []string{past, future}, true},
			{"invalid then past", []string{"soon", past}, true},
		} {
			t.Run(k.name+"/"+tc.name, func(t *testing.T) {
				tags := append(nostr.Tags{}, k.tags...)
				for _, v := range tc.values {
					tags = append(tags, nostr.Tag{"expiration", v})
				}
				w := newWritePath(t, 0)
				newer := w.event(k.kind, 2000, tags)
				older := w.event(k.kind, 1000, k.tags)
				if got := handlers.IsExpired(&newer); got != tc.hidden {
					t.Fatalf("test premise: relay hides the newer version = %v, want %v", got, tc.hidden)
				}
				w.mustPublish(newer)
				w.publish(older)

				want := newer.ID
				if tc.hidden {
					want = older.ID
				}
				if got := w.stored(k.kind); len(got) != 1 || got[0] != want {
					t.Errorf("stored = %v, want only %s (newer %s, older %s)", got, want, newer.ID, older.ID)
				}
				if got := w.tombstoned(newer.ID); got != tc.hidden {
					t.Errorf("newer version tombstoned = %v, want %v", got, tc.hidden)
				}
			})
		}
	}
}

// A genuinely newer version replaces an expired one, as before.
func TestNewerVersionReplacesAnExpiredOne(t *testing.T) {
	w := newWritePath(t, 0)
	v1 := w.event(30078, 1000, append(dTag("app"), nostr.Tag{"expiration", fmt.Sprint(time.Now().Unix() - 3600)}))
	v2 := w.event(30078, 2000, dTag("app"))
	w.mustPublish(v1)
	w.mustPublish(v2)
	if got := w.stored(30078); len(got) != 1 || got[0] != v2.ID {
		t.Fatalf("stored = %v, want only %s", got, v2.ID)
	}
}
