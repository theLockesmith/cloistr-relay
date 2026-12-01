package eventbudget

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/fiatjaf/khatru"
	"github.com/nbd-wtf/go-nostr"
)

// Refused events never reach finish, so begin must sweep their entries or the
// map grows with every refusal.
func TestInflightEntriesOfAbandonedEventsAreSwept(t *testing.T) {
	b := New(10 * time.Millisecond)
	for i := 0; i < 64; i++ {
		b.begin(context.Background(), &nostr.Event{ID: fmt.Sprintf("%064d", i), Kind: 1})
	}
	time.Sleep(30 * time.Millisecond)
	for i := 64; i < 128; i++ {
		b.begin(context.Background(), &nostr.Event{ID: fmt.Sprintf("%064d", i), Kind: 1})
	}
	b.mu.Lock()
	n := len(b.inflight)
	b.mu.Unlock()
	if n > 64 {
		t.Errorf("%d entries in flight after the old ones expired, want at most 64", n)
	}
}

func TestInternalKey(t *testing.T) {
	id := strings.Repeat("e", 64)
	pk := strings.Repeat("p", 64)
	for _, tt := range []struct {
		name string
		f    nostr.Filter
		want string
		ok   bool
	}{
		{"khatru deletion by id", nostr.Filter{Kinds: []int{5}, Tags: nostr.TagMap{"#e": {id}}}, id, true},
		{"khatru deletion by address", nostr.Filter{Kinds: []int{5}, Tags: nostr.TagMap{"#a": {"30078:" + pk + ":x"}}}, "30078:" + pk + ":x", true},
		{"khatru replace lookup", nostr.Filter{Limit: 1, Kinds: []int{10002}, Authors: []string{pk}}, "10002:" + pk + ":", true},
		{"khatru addressable replace lookup", nostr.Filter{Limit: 1, Kinds: []int{30078}, Authors: []string{pk}, Tags: nostr.TagMap{"d": {"x"}}}, "30078:" + pk + ":x", true},
		{"client REQ for deletions (decoded #e is key e)", nostr.Filter{Kinds: []int{5}, Tags: nostr.TagMap{"e": {id}}}, "", false},
		{"client REQ with limit 20", nostr.Filter{Limit: 20, Kinds: []int{1}, Authors: []string{pk}}, "", false},
		{"client REQ by kind", nostr.Filter{Kinds: []int{1}}, "", false},
	} {
		got, ok := internalKey(tt.f)
		if got != tt.want || ok != tt.ok {
			t.Errorf("%s: internalKey = %q, %v; want %q, %v", tt.name, got, ok, tt.want, tt.ok)
		}
	}
}

// Ephemeral events start a clock in begin but never reach OnEventSaved.
func TestEphemeralEventEntriesAreCleared(t *testing.T) {
	r := khatru.NewRelay()
	b := New(time.Second)
	b.Apply(r)
	evt := &nostr.Event{ID: strings.Repeat("f", 64), Kind: 20001}
	b.begin(context.Background(), evt)
	for _, h := range r.OnEphemeralEvent {
		h(context.Background(), evt)
	}
	if _, ok := b.deadline(evt.ID); ok {
		t.Error("ephemeral event still in flight after it was handled")
	}
}
