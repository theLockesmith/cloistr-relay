package eventbudget_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fiatjaf/khatru"
	"github.com/nbd-wtf/go-nostr"
)

// Reviewer test (cloistr-pr): a store that finishes just inside the budget
// leaves no time for the after-save hooks. The client is told OK true, so the
// hooks must still run.
func TestReviewAfterSaveHookRunsWhenStoreUsesTheBudget(t *testing.T) {
	var ran, ctxDead atomic.Int32
	c := start(t, func(r *khatru.Relay) {
		r.StoreEvent = append(r.StoreEvent, func(context.Context, *nostr.Event) error {
			time.Sleep(budget - 5*time.Millisecond)
			return nil
		})
		r.OnEventSaved = append(r.OnEventSaved, func(context.Context, *nostr.Event) { time.Sleep(20 * time.Millisecond) })
		r.OnEventSaved = append(r.OnEventSaved, func(ctx context.Context, _ *nostr.Event) {
			ran.Add(1)
			if ctx.Err() != nil {
				ctxDead.Add(1)
			}
		})
	})
	ok, reason, _ := c.publish(c.event(1, nil))
	time.Sleep(500 * time.Millisecond)
	t.Logf("OK=%v %q, second hook ran=%d, ran with cancelled ctx=%d", ok, reason, ran.Load(), ctxDead.Load())
	if ok && ran.Load() == 0 {
		t.Errorf("client told OK true but the after-save hook never ran")
	}
}

// Reviewer test: a hook abandoned past the deadline keeps running, but its
// context is cancelled, so a DB write it makes with ctx fails.
func TestReviewAbandonedAfterSaveHookSeesCancelledContext(t *testing.T) {
	var cancelled atomic.Bool
	done := make(chan struct{})
	c := start(t, func(r *khatru.Relay) {
		r.StoreEvent = append(r.StoreEvent, func(context.Context, *nostr.Event) error { return nil })
		r.OnEventSaved = append(r.OnEventSaved, func(ctx context.Context, _ *nostr.Event) {
			time.Sleep(budget + 50*time.Millisecond)
			cancelled.Store(ctx.Err() != nil)
			close(done)
		})
	})
	ok, _, _ := c.publish(c.event(1, nil))
	<-done
	t.Logf("OK=%v, ctx cancelled when the slow hook reached its write: %v", ok, cancelled.Load())
	if ok && cancelled.Load() {
		t.Errorf("client told OK true but the after-save hook's write runs on a cancelled context")
	}
}
