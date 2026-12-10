package expiry

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nbd-wtf/go-nostr"

	"git.aegis-hq.xyz/coldforge/cloistr-relay/internal/handlers"
)

// The sweeper may only delete what the relay already hides. The relay reads
// the first expiration tag that parses as an integer, and a value of zero or
// less means no expiry (handlers.GetExpiration, handlers.IsExpired). These
// tests hold the SQL to that rule.

type tagCase struct {
	name string
	tags nostr.Tags
}

func tagCases(now int64) []tagCase {
	past, future := fmt.Sprint(now-86400), fmt.Sprint(now+86400)
	exp := func(values ...string) nostr.Tags {
		tags := nostr.Tags{{"t", "x"}}
		for _, v := range values {
			tags = append(tags, nostr.Tag{"expiration", v})
		}
		return tags
	}
	return []tagCase{
		{"no expiration", exp()},
		{"past", exp(past)},
		{"future", exp(future)},
		{"future then past", exp(future, past)},
		{"past then future", exp(past, future)},
		{"zero", exp("0")},
		{"zero then past", exp("0", past)},
		{"negative", exp("-5")},
		{"negative then past", exp("-5", past)},
		{"text", exp("soon")},
		{"text then past", exp("soon", past)},
		{"text then future then past", exp("soon", future, past)},
		{"empty then past", exp("", past)},
		{"no value then past", nostr.Tags{{"expiration"}, {"expiration", past}}},
		{"plus sign", exp("+" + past)},
		{"plus sign future then past", exp("+"+future, past)},
		{"leading zeros", exp("000" + past)},
		{"many leading zeros, future, then past", exp(strings.Repeat("0", 40)+future, past)},
		{"largest int64 then past", exp("9223372036854775807", past)},
		{"one over int64 then past", exp("9223372036854775808", past)},
		{"smallest int64 then past", exp("-9223372036854775808", past)},
		{"one under int64 then past", exp("-9223372036854775809", past)},
		{"200000 digits then past", exp(strings.Repeat("9", 200000), past)},
		{"space then past", exp(" "+future, past)},
		{"trailing newline then past", exp(future+"\n", past)},
		{"decimal then past", exp(future+".5", past)},
		{"non-ASCII digits then past", exp("٣٣٣", past)},
		{"word in another tag", nostr.Tags{{"t", "expiration"}, {"x", past}}},
		{"extra element", nostr.Tags{{"expiration", past, "note"}}},
	}
}

// relaySweepable is what the sweeper should do, from the relay's own code.
func relaySweepable(kind int, tags nostr.Tags, now int64, grace time.Duration) bool {
	evt := &nostr.Event{Kind: kind, Tags: tags}
	if !handlers.IsExpired(evt) {
		return false
	}
	return kind != kindGiftWrap || handlers.GetExpiration(evt) < now-int64(grace.Seconds())
}

func insertTags(t *testing.T, s *Sweeper, id string, kind int, tags nostr.Tags) {
	t.Helper()
	j, err := json.Marshal(tags)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO event (id, pubkey, created_at, kind, tags, content, sig)
		VALUES ($1, 'aabbccdd', 1, $2, $3::jsonb, '', 'deadbeef')`, id, kind, string(j)); err != nil {
		t.Fatalf("insert %s: %v", id, err)
	}
}

func TestSweep_KeepsEventsTheRelayStillServes(t *testing.T) {
	now := time.Now().Unix()
	for _, tc := range []tagCase{
		{"future expiry first, past one second", nostr.Tags{{"expiration", fmt.Sprint(now + 86400)}, {"expiration", fmt.Sprint(now - 86400)}}},
		{"expiration zero", nostr.Tags{{"expiration", "0"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if handlers.IsExpired(&nostr.Event{Kind: 1, Tags: tc.tags}) {
				t.Fatal("test premise: the relay hides this event")
			}
			db := testDB(t)
			defer func() { _ = db.Close() }()
			setupEventTable(t, db)
			for _, dryRun := range []bool{true, false} {
				sw := New(db, Config{DryRun: dryRun, GiftWrapGrace: 30 * 24 * time.Hour, BatchSize: 10, BatchPause: time.Millisecond})
				if dryRun {
					insertTags(t, sw, "served", 1, tc.tags)
				}
				res, err := sw.Sweep(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				if res.WouldDelete != 0 || res.Deleted != 0 {
					t.Errorf("dryRun=%v: WouldDelete=%d Deleted=%d, want 0 and 0", dryRun, res.WouldDelete, res.Deleted)
				}
			}
			if !eventExists(t, db, "served") {
				t.Error("deleted an event the relay still serves")
			}
		})
	}
}

// Every tag shape, as an ordinary event and as a gift wrap: the dry-run count
// and the delete both agree with the relay's own functions.
func TestSweep_MatchesRelayExpiryRule(t *testing.T) {
	db := testDB(t)
	defer func() { _ = db.Close() }()
	setupEventTable(t, db)

	now := time.Now().Unix()
	// The cases expire a day ago: past a 1-hour grace, so a wrap follows the
	// same rule as any other kind here. The 30-day grace has its own test.
	cfg := Config{DryRun: true, GiftWrapGrace: time.Hour, BatchSize: 3, BatchPause: time.Millisecond}
	sw := New(db, cfg)

	want := map[string]bool{} // id -> deleted
	wantByKind := map[int]int64{}
	for _, kind := range []int{1, kindGiftWrap} {
		for _, tc := range tagCases(now) {
			id := fmt.Sprintf("%d %s", kind, tc.name)
			insertTags(t, sw, id, kind, tc.tags)
			want[id] = relaySweepable(kind, tc.tags, now, cfg.GiftWrapGrace)
			if want[id] {
				wantByKind[kind]++
			}
		}
	}

	res, err := sw.Sweep(context.Background())
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	got := map[int]int64{}
	for _, kc := range res.Counts {
		got[kc.Kind] = kc.Count
	}
	for kind, n := range wantByKind {
		if got[kind] != n {
			t.Errorf("dry run kind %d: counted %d, the relay hides %d", kind, got[kind], n)
		}
	}

	sw.cfg.DryRun = false
	if _, err := sw.Sweep(context.Background()); err != nil {
		t.Fatalf("live run: %v", err)
	}
	for id, deleted := range want {
		if eventExists(t, db, id) == deleted {
			t.Errorf("%q: deleted=%v, the relay's rule says %v", id, !deleted, deleted)
		}
	}
}

// Kind 1059 keeps its 30 days past the expiry the relay reads, on both sides
// of the line, and a second tag does not shorten it.
func TestSweep_GiftWrapGraceFollowsTheRelaysTag(t *testing.T) {
	db := testDB(t)
	defer func() { _ = db.Close() }()
	setupEventTable(t, db)

	now := time.Now().Unix()
	const grace = 30 * 24 * time.Hour
	line := now - int64(grace.Seconds())
	inside, outside := fmt.Sprint(line+600), fmt.Sprint(line-600)

	sw := New(db, Config{GiftWrapGrace: grace, BatchSize: 10, BatchPause: time.Millisecond})
	insertTags(t, sw, "inside", kindGiftWrap, nostr.Tags{{"expiration", inside}})
	insertTags(t, sw, "outside", kindGiftWrap, nostr.Tags{{"expiration", outside}})
	insertTags(t, sw, "inside first, outside second", kindGiftWrap, nostr.Tags{{"expiration", inside}, {"expiration", outside}})
	insertTags(t, sw, "zero first, outside second", kindGiftWrap, nostr.Tags{{"expiration", "0"}, {"expiration", outside}})

	if _, err := sw.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	for id, keep := range map[string]bool{
		"inside": true, "outside": false, "inside first, outside second": true, "zero first, outside second": true,
	} {
		if eventExists(t, db, id) != keep {
			t.Errorf("%q: kept=%v, want %v", id, !keep, keep)
		}
	}
}
