// Package eventbudget bounds how long one EVENT can spend in the relay before
// the client gets its OK.
//
// khatru answers an EVENT only after every RejectEvent hook, its own NIP-09
// deletion lookups, the store (or replace: query, delete, store) and every
// OnEventSaved hook have returned. None of those has a deadline: the context
// they get is the whole connection's, which lives until the client hangs up.
// When the shared Postgres slowed down on 2026-12-01 (tombstone lookup p99 from
// ~0.5s to ~5s), writes took longer than client libraries wait (nostr-sdk gives
// up at ~10s), so clients saw a bare timeout with no OK at all, and could not
// tell a refusal from a write that was still in flight.
//
// A Budget gives each EVENT one shared deadline. Every stage runs under it, and
// a stage still running when it expires is abandoned: lib/pq does not unblock a
// read on context cancel, so waiting on ctx alone is not enough. The client
// then gets an explicit "error:" OK it can retry. A stage abandoned mid-store
// may still finish later, so the message says the save was not confirmed; a
// retry of a stored event is answered as a duplicate.
//
// Not covered: a kind-5 deletion request's own lookups and deletes, which
// khatru runs (handleDeleteRequest) before any RejectEvent hook, so before the
// event's clock starts; and OnEventSaved hooks registered after Apply.
package eventbudget

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/fiatjaf/khatru"
	"github.com/nbd-wtf/go-nostr"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"git.aegis-hq.xyz/coldforge/cloistr-relay/internal/commitgate"
)

var exceededTotal = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "nostr_relay_event_budget_exceeded_total",
	Help: "EVENTs whose processing budget ran out, by the stage that was still running",
}, []string{"stage"})

const (
	rejectMsg = "error: relay is overloaded and could not finish checking this event in time; try again"
	storeMsg  = "error: storage is slow and this event was not confirmed saved; try again"
)

// Budget tracks the deadline of each EVENT in flight.
//
// Hooks receive the event (or, for khatru's internal lookups, only a filter
// naming it), never a per-event context, so the deadline is found by key: the
// event id, and for replaceable/addressable events also its address, which is
// what khatru's replace and deletion-by-address lookups name.
type Budget struct {
	limit time.Duration

	mu       sync.Mutex
	inflight map[string]time.Time
	// orphaned holds addresses whose old version may still be deleted by an
	// abandoned replace delete; their new version must be stored regardless.
	orphaned map[string]bool
	begins   int
}

// New returns a Budget allowing limit per EVENT.
func New(limit time.Duration) *Budget {
	return &Budget{limit: limit, inflight: make(map[string]time.Time), orphaned: make(map[string]bool)}
}

// Apply wraps every write-path hook registered on r so far. Call it once,
// after all RejectEvent, StoreEvent, QueryEvents, DeleteEvent and OnEventSaved
// handlers are registered, and before metrics and observability wrap
// RejectEvent (so their "event rejected" log records budget refusals too).
func (b *Budget) Apply(r *khatru.Relay) {
	rejects := []func(context.Context, *nostr.Event) (bool, string){b.begin}
	for _, h := range r.RejectEvent {
		rejects = append(rejects, b.wrapReject(h))
	}
	r.RejectEvent = rejects

	for i, h := range r.StoreEvent {
		r.StoreEvent[i] = b.wrapStore(h)
	}
	for i, h := range r.QueryEvents {
		r.QueryEvents[i] = b.wrapQuery(h)
	}
	for i, h := range r.DeleteEvent {
		r.DeleteEvent[i] = b.wrapDelete(h)
	}
	for i, h := range r.ReplaceEvent {
		r.ReplaceEvent[i] = b.wrapReplace(h)
	}
	r.OnEventSaved = []func(context.Context, *nostr.Event){b.afterSave(r.OnEventSaved), b.finish}
	// Ephemeral events run the RejectEvent hooks but never OnEventSaved.
	r.OnEphemeralEvent = append(r.OnEphemeralEvent, b.finish)
}

// detachedTimeout bounds work that outlives its event's budget: a store after
// an abandoned replace delete (wrapStore) and the after-save hooks
// (afterSave). Generous: it only has to beat a stalled connection.
const detachedTimeout = time.Minute

// address is khatru's "kind:pubkey:d" form, as its replace and #a lookups build it.
func address(kind int, pubkey, d string) string {
	return fmt.Sprintf("%d:%s:%s", kind, pubkey, d)
}

func keys(evt *nostr.Event) []string {
	ks := []string{evt.ID}
	if nostr.IsReplaceableKind(evt.Kind) || nostr.IsAddressableKind(evt.Kind) {
		d := evt.Tags.GetD()
		ks = append(ks, address(evt.Kind, evt.PubKey, d))
		if !nostr.IsAddressableKind(evt.Kind) && d != "" {
			// khatru's replace lookup for a plain replaceable kind carries no
			// d filter, so it names the address with an empty d.
			ks = append(ks, address(evt.Kind, evt.PubKey, ""))
		}
	}
	return ks
}

// begin is the first RejectEvent hook: it starts the event's clock.
func (b *Budget) begin(_ context.Context, evt *nostr.Event) (bool, string) {
	now := time.Now()
	deadline := now.Add(b.limit)
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, k := range keys(evt) {
		b.inflight[k] = deadline
	}
	// Refused and failed events never reach finish; drop their entries once
	// they are well past their deadline.
	b.begins++
	if b.begins%64 == 0 {
		for k, d := range b.inflight {
			if now.Sub(d) > b.limit {
				delete(b.inflight, k)
				delete(b.orphaned, k)
			}
		}
	}
	return false, ""
}

// finish is the last OnEventSaved hook: the event is stored, its clock stops.
func (b *Budget) finish(_ context.Context, evt *nostr.Event) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, k := range keys(evt) {
		delete(b.inflight, k)
		delete(b.orphaned, k)
	}
}

func (b *Budget) setOrphaned(key string, v bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if v {
		b.orphaned[key] = true
	} else {
		delete(b.orphaned, key)
	}
}

func (b *Budget) isOrphaned(evt *nostr.Event) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, k := range keys(evt) {
		if b.orphaned[k] {
			return true
		}
	}
	return false
}

func (b *Budget) deadline(key string) (time.Time, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	d, ok := b.inflight[key]
	return d, ok
}

// eventDeadline is the event's deadline, or a fresh one if begin never saw it
// (an event added through AddEvent from inside the relay).
func (b *Budget) eventDeadline(evt *nostr.Event) time.Time {
	if d, ok := b.deadline(evt.ID); ok {
		return d
	}
	return time.Now().Add(b.limit)
}

// run calls fn under deadline and stops waiting when it passes. ok is false if
// fn was abandoned; fn's goroutine then finishes on its own with its context
// cancelled.
func run[T any](ctx context.Context, deadline time.Time, fn func(context.Context) T) (result T, ok bool) {
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if ctx.Err() != nil {
		return result, false
	}
	ch := make(chan T, 1)
	go func() { ch <- fn(ctx) }()
	select {
	case result = <-ch:
		return result, true
	case <-ctx.Done():
		return result, false
	}
}

func exceeded(stage string, evt *nostr.Event) {
	exceededTotal.WithLabelValues(stage).Inc()
	log.Printf("event budget exceeded during %s for %s (kind %d)", stage, evt.ID, evt.Kind)
}

type rejectResult struct {
	reject bool
	msg    string
}

func (b *Budget) wrapReject(h func(context.Context, *nostr.Event) (bool, string)) func(context.Context, *nostr.Event) (bool, string) {
	return func(ctx context.Context, evt *nostr.Event) (bool, string) {
		r, ok := run(ctx, b.eventDeadline(evt), func(ctx context.Context) rejectResult {
			reject, msg := h(ctx, evt)
			return rejectResult{reject, msg}
		})
		if !ok {
			exceeded("reject", evt)
			return true, rejectMsg
		}
		return r.reject, r.msg
	}
}

func (b *Budget) wrapStore(h func(context.Context, *nostr.Event) error) func(context.Context, *nostr.Event) error {
	return func(ctx context.Context, evt *nostr.Event) error {
		err, ok := run(ctx, b.eventDeadline(evt), func(ctx context.Context) error { return h(ctx, evt) })
		if !ok {
			exceeded("store", evt)
			if b.isOrphaned(evt) {
				// The old version's delete was abandoned, not stopped, and may
				// still land; refusing this store outright could leave the
				// address with no version at all. Store it anyway, detached
				// from the client, which is still told to retry.
				go func() {
					ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), detachedTimeout)
					defer cancel()
					if err := h(ctx, evt); err != nil {
						log.Printf("event budget: detached store of %s after abandoned replace failed: %v", evt.ID, err)
					}
				}()
			}
			return errors.New(storeMsg)
		}
		return err
	}
}

func (b *Budget) wrapDelete(h func(context.Context, *nostr.Event) error) func(context.Context, *nostr.Event) error {
	return func(ctx context.Context, previous *nostr.Event) error {
		// Only the delete khatru makes while replacing an event in flight is
		// on the budget; NIP-09 deletion requests are not.
		key := address(previous.Kind, previous.PubKey, previous.Tags.GetD())
		d, inflight := b.deadline(key)
		if !inflight {
			return h(ctx, previous)
		}
		// Mark first: once the delete starts it may land even if abandoned.
		// khatru ignores this hook's error and goes on to the store.
		b.setOrphaned(key, true)
		err, ok := run(ctx, d, func(ctx context.Context) error { return h(ctx, previous) })
		if !ok {
			exceeded("replace_delete", previous)
			return context.DeadlineExceeded
		}
		b.setOrphaned(key, false)
		return err
	}
}

// wrapReplace bounds a ReplaceEvent hook (the single-transaction replace).
//
// The hook runs on a context the deadline does not cancel, carrying a commit
// gate: cancelling a lib/pq transaction mid-statement neither unblocks it nor
// says whether it committed, while the gate settles that race exactly. At the
// deadline the gate is abandoned; a transaction that has not yet claimed its
// commit then rolls back at its next step, so the previous version stays and
// the client's "try again" is literally true. If the commit was already
// claimed, it may still land: the client is told the save was not confirmed,
// and its retry is answered as a duplicate.
func (b *Budget) wrapReplace(h func(context.Context, *nostr.Event) error) func(context.Context, *nostr.Event) error {
	return func(ctx context.Context, evt *nostr.Event) error {
		deadline := b.eventDeadline(evt)
		if time.Until(deadline) <= 0 {
			exceeded("replace", evt)
			return errors.New(storeMsg)
		}
		gate := commitgate.New()
		done := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), detachedTimeout)
			defer cancel()
			done <- h(commitgate.With(ctx, gate), evt)
		}()
		timer := time.NewTimer(time.Until(deadline))
		defer timer.Stop()
		select {
		case err := <-done:
			return err
		case <-timer.C:
			if gate.Abandon() {
				exceeded("replace", evt)
			} else {
				exceeded("replace_commit", evt)
			}
			return errors.New(storeMsg)
		}
	}
}

// afterSave runs the after-save hooks in order, detached from the budget.
//
// The event is stored by the time they run, and the client is about to be
// told OK true, so they must run to completion: they record group membership,
// invites, trust and settings, and a skipped one is a write acknowledged and
// silently lost. So they always start, even past the deadline, on a context
// the deadline cannot cancel (with detachedTimeout of its own, keeping the
// connection's values such as the authed pubkey); only the client's wait is
// cut at the deadline. They stay one sequence, so a slow hook never ends up
// running alongside the one after it.
func (b *Budget) afterSave(hooks []func(context.Context, *nostr.Event)) func(context.Context, *nostr.Event) {
	return func(ctx context.Context, evt *nostr.Event) {
		deadline := b.eventDeadline(evt)
		done := make(chan struct{})
		go func() {
			defer close(done)
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), detachedTimeout)
			defer cancel()
			for _, h := range hooks {
				h(ctx, evt)
			}
		}()
		select {
		case <-done:
		case <-time.After(time.Until(deadline)):
			exceeded("after_save", evt)
		}
	}
}

// internalKey recognises the lookups khatru makes while adding an event, and
// returns the key of the event they belong to:
//
//   - deletion by id: {kinds:[5], "#e":[id]}. The literal "#e" key never comes
//     from a client: go-nostr decodes a REQ's "#e" into the "e" key.
//   - deletion by address: {kinds:[5], "#a":[address]}, likewise.
//   - replace: {kinds:[k], authors:[pk], limit:1}, plus {"d":[d]} when
//     addressable. A client REQ can have the same shape; wrapQuery tells them
//     apart by the subscription id khatru puts on a REQ's context.
func internalKey(f nostr.Filter) (string, bool) {
	if len(f.Kinds) == 1 && f.Kinds[0] == 5 && len(f.Tags) == 1 {
		if v, ok := f.Tags["#e"]; ok && len(v) == 1 {
			return v[0], true
		}
		if v, ok := f.Tags["#a"]; ok && len(v) == 1 {
			return v[0], true
		}
	}
	if f.Limit == 1 && len(f.Kinds) == 1 && len(f.Authors) == 1 &&
		len(f.IDs) == 0 && f.Search == "" && f.Since == nil && f.Until == nil {
		switch {
		case len(f.Tags) == 0:
			return address(f.Kinds[0], f.Authors[0], ""), true
		case len(f.Tags) == 1 && len(f.Tags["d"]) == 1:
			return address(f.Kinds[0], f.Authors[0], f.Tags["d"][0]), true
		}
	}
	return "", false
}

// clientREQ reports whether ctx belongs to a client's REQ, which khatru tags
// with its subscription id; its own lookups while adding an event carry none.
// khatru.GetSubscriptionID panics when the id is absent, hence the recover.
func clientREQ(ctx context.Context) (is bool) {
	defer func() {
		if recover() != nil {
			is = false
		}
	}()
	return khatru.GetSubscriptionID(ctx) != ""
}

type queryResult struct {
	events []*nostr.Event
	err    error
}

func (b *Budget) wrapQuery(h func(context.Context, nostr.Filter) (chan *nostr.Event, error)) func(context.Context, nostr.Filter) (chan *nostr.Event, error) {
	return func(ctx context.Context, f nostr.Filter) (chan *nostr.Event, error) {
		key, internal := internalKey(f)
		if !internal || clientREQ(ctx) {
			return h(ctx, f)
		}
		d, inflight := b.deadline(key)
		if !inflight {
			return h(ctx, f)
		}
		// These lookups are small (one deletion request, one previous
		// version), so collect them whole: a deadline that only covered the
		// call, not the stream, would still hang on a stalled read.
		r, ok := run(ctx, d, func(ctx context.Context) queryResult {
			ch, err := h(ctx, f)
			if err != nil {
				return queryResult{err: err}
			}
			var evts []*nostr.Event
			for evt := range ch {
				evts = append(evts, evt)
			}
			return queryResult{events: evts}
		})
		if !ok {
			exceededTotal.WithLabelValues("lookup").Inc()
			log.Printf("event budget exceeded during lookup for %s", key)
			// khatru skips a lookup that errors; the store that follows then
			// finds the deadline passed and refuses the event.
			return nil, context.DeadlineExceeded
		}
		if r.err != nil {
			return nil, r.err
		}
		out := make(chan *nostr.Event, len(r.events))
		for _, evt := range r.events {
			out <- evt
		}
		close(out)
		return out, nil
	}
}
