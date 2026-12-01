package eventbudget_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fasthttp/websocket"
	"github.com/fiatjaf/khatru"
	"github.com/nbd-wtf/go-nostr"

	"git.aegis-hq.xyz/coldforge/cloistr-relay/internal/eventbudget"
)

// budget is short so the tests are quick; slack covers scheduling. A stage
// that is never abandoned blocks for the whole test, so a missing deadline
// shows up as no OK at all within readWait.
const (
	budget   = 300 * time.Millisecond
	slack    = 700 * time.Millisecond
	readWait = 3 * time.Second
)

// stuck blocks until the test ends, ignoring its context, as a lib/pq read on
// a stalled connection does.
func stuck(t *testing.T) func() {
	t.Helper()
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	return func() { <-release }
}

func noEvents() (chan *nostr.Event, error) {
	ch := make(chan *nostr.Event)
	close(ch)
	return ch, nil
}

type client struct {
	t    *testing.T
	conn *websocket.Conn
	sk   string
}

// start serves r with the budget applied, after configure has registered its
// hooks, the same order main uses.
func start(t *testing.T, configure func(r *khatru.Relay)) *client {
	t.Helper()
	r := khatru.NewRelay()
	configure(r)
	eventbudget.New(budget).Apply(r)

	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	conn, _, err := websocket.DefaultDialer.Dial("ws://"+srv.Listener.Addr().String(), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return &client{t: t, conn: conn, sk: nostr.GeneratePrivateKey()}
}

func (c *client) event(kind int, tags nostr.Tags) nostr.Event {
	pk, _ := nostr.GetPublicKey(c.sk)
	evt := nostr.Event{PubKey: pk, CreatedAt: nostr.Now(), Kind: kind, Tags: tags, Content: "x"}
	if err := evt.Sign(c.sk); err != nil {
		c.t.Fatal(err)
	}
	return evt
}

// publish sends evt and returns its OK and how long it took to arrive.
func (c *client) publish(evt nostr.Event) (ok bool, reason string, took time.Duration) {
	c.t.Helper()
	sent := time.Now()
	if err := c.conn.WriteJSON([]any{"EVENT", evt}); err != nil {
		c.t.Fatalf("write: %v", err)
	}
	_ = c.conn.SetReadDeadline(sent.Add(readWait))
	for {
		var msg []json.RawMessage
		if err := c.conn.ReadJSON(&msg); err != nil {
			c.t.Fatalf("no OK within %v: %v", readWait, err)
		}
		var typ string
		_ = json.Unmarshal(msg[0], &typ)
		if typ != "OK" {
			continue
		}
		_ = json.Unmarshal(msg[2], &ok)
		_ = json.Unmarshal(msg[3], &reason)
		return ok, reason, time.Since(sent)
	}
}

func (c *client) wantError(evt nostr.Event) {
	c.t.Helper()
	ok, reason, took := c.publish(evt)
	if ok || !strings.HasPrefix(reason, "error:") {
		c.t.Errorf("OK = %v %q, want an error", ok, reason)
	}
	if took > budget+slack {
		c.t.Errorf("answered after %v, budget is %v", took, budget)
	}
}

func TestSlowStoreAnswersErrorWithinBudget(t *testing.T) {
	block := stuck(t)
	c := start(t, func(r *khatru.Relay) {
		r.StoreEvent = append(r.StoreEvent, func(context.Context, *nostr.Event) error { block(); return nil })
	})
	c.wantError(c.event(1, nil))
}

func TestSlowRejectHookAnswersErrorWithinBudget(t *testing.T) {
	block := stuck(t)
	c := start(t, func(r *khatru.Relay) {
		r.RejectEvent = append(r.RejectEvent, func(context.Context, *nostr.Event) (bool, string) { block(); return false, "" })
		r.StoreEvent = append(r.StoreEvent, func(context.Context, *nostr.Event) error { return nil })
	})
	c.wantError(c.event(1, nil))
}

// khatru's own NIP-09 lookup ({kinds:[5], "#e":[id]}) runs before the store.
func TestSlowDeletionLookupAnswersErrorWithinBudget(t *testing.T) {
	block := stuck(t)
	c := start(t, func(r *khatru.Relay) {
		r.QueryEvents = append(r.QueryEvents, func(context.Context, nostr.Filter) (chan *nostr.Event, error) {
			block()
			return noEvents()
		})
		r.StoreEvent = append(r.StoreEvent, func(context.Context, *nostr.Event) error { return nil })
	})
	c.wantError(c.event(1, nil))
}

// A replaceable event is stored by khatru's replace path: a limit-1 lookup of
// the previous version, then the store.
func TestSlowReplaceLookupAnswersErrorWithinBudget(t *testing.T) {
	block := stuck(t)
	c := start(t, func(r *khatru.Relay) {
		r.QueryEvents = append(r.QueryEvents, func(_ context.Context, f nostr.Filter) (chan *nostr.Event, error) {
			if f.Limit == 1 {
				block()
			}
			return noEvents()
		})
		r.StoreEvent = append(r.StoreEvent, func(context.Context, *nostr.Event) error { return nil })
	})
	c.wantError(c.event(10002, nil))
	c.wantError(c.event(30078, nostr.Tags{{"d", "settings"}}))
}

func TestSlowReplaceDeleteAnswersErrorWithinBudget(t *testing.T) {
	block := stuck(t)
	var previous nostr.Event
	c := start(t, func(r *khatru.Relay) {
		r.QueryEvents = append(r.QueryEvents, func(_ context.Context, f nostr.Filter) (chan *nostr.Event, error) {
			if f.Limit != 1 {
				return noEvents()
			}
			ch := make(chan *nostr.Event, 1)
			ch <- &previous
			close(ch)
			return ch, nil
		})
		r.DeleteEvent = append(r.DeleteEvent, func(context.Context, *nostr.Event) error { block(); return nil })
		r.StoreEvent = append(r.StoreEvent, func(context.Context, *nostr.Event) error { return nil })
	})
	previous = c.event(10002, nil)
	previous.CreatedAt -= 60
	c.wantError(c.event(10002, nil))
}

// After the store the event is saved; a slow follow-up hook must not hold
// back an OK that is true.
func TestSlowOnEventSavedStillAnswersOKWithinBudget(t *testing.T) {
	block := stuck(t)
	c := start(t, func(r *khatru.Relay) {
		r.StoreEvent = append(r.StoreEvent, func(context.Context, *nostr.Event) error { return nil })
		r.OnEventSaved = append(r.OnEventSaved, func(context.Context, *nostr.Event) { block() })
	})
	ok, reason, took := c.publish(c.event(1, nil))
	if !ok {
		t.Errorf("OK = false %q, want true", reason)
	}
	if took > budget+slack {
		t.Errorf("answered after %v, budget is %v", took, budget)
	}
}

func TestFastWriteUnchanged(t *testing.T) {
	var stored int
	c := start(t, func(r *khatru.Relay) {
		r.QueryEvents = append(r.QueryEvents, func(context.Context, nostr.Filter) (chan *nostr.Event, error) { return noEvents() })
		r.StoreEvent = append(r.StoreEvent, func(context.Context, *nostr.Event) error { stored++; return nil })
	})
	for _, evt := range []nostr.Event{c.event(1, nil), c.event(10002, nil), c.event(30078, nostr.Tags{{"d", "x"}})} {
		if ok, reason, _ := c.publish(evt); !ok {
			t.Errorf("kind %d: OK = false %q", evt.Kind, reason)
		}
	}
	if stored != 3 {
		t.Errorf("stored %d events, want 3", stored)
	}
}

// Client reads are not on the budget: a REQ slower than the budget still gets
// its events.
func TestClientQuerySlowerThanBudgetIsNotCut(t *testing.T) {
	want := nostr.Event{ID: strings.Repeat("a", 64), Kind: 1}
	c := start(t, func(r *khatru.Relay) {
		r.QueryEvents = append(r.QueryEvents, func(context.Context, nostr.Filter) (chan *nostr.Event, error) {
			time.Sleep(2 * budget)
			ch := make(chan *nostr.Event, 1)
			ch <- &want
			close(ch)
			return ch, nil
		})
	})
	if err := c.conn.WriteJSON([]any{"REQ", "s", map[string]any{"kinds": []int{1}}}); err != nil {
		t.Fatal(err)
	}
	_ = c.conn.SetReadDeadline(time.Now().Add(readWait))
	var got bool
	for {
		var msg []json.RawMessage
		if err := c.conn.ReadJSON(&msg); err != nil {
			t.Fatalf("read: %v", err)
		}
		var typ string
		_ = json.Unmarshal(msg[0], &typ)
		if typ == "EVENT" {
			got = true
		}
		if typ == "EOSE" {
			break
		}
	}
	if !got {
		t.Error("REQ returned no event")
	}
}
