package management

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/nbd-wtf/go-nostr"
)

const (
	listBans = `{"method":"listbannedpubkeys","params":[]}`
	banKey   = `{"method":"banpubkey","params":["abababababababababababababababababababababababababababababababab"]}`
)

// authFor signs a request to /management. A nil payload leaves the tag out.
func authFor(t *testing.T, sk, method string, payload *string) nostr.Event {
	t.Helper()
	ev := nostr.Event{Kind: AuthEventKind, CreatedAt: nostr.Now(), Tags: nostr.Tags{
		{"u", "http://relay.test/management"}, {"method", method}, {"nonce", nostr.GeneratePrivateKey()}}}
	if payload != nil {
		sum := sha256.Sum256([]byte(*payload))
		ev.Tags = append(ev.Tags, nostr.Tag{"payload", hex.EncodeToString(sum[:])})
	}
	if err := ev.Sign(sk); err != nil {
		t.Fatal(err)
	}
	return ev
}

func manage(h http.Handler, ev nostr.Event, body string) *httptest.ResponseRecorder {
	b, _ := json.Marshal(ev)
	r := httptest.NewRequest(http.MethodPost, "http://relay.test/management", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/nostr+json+rpc")
	r.Header.Set("Authorization", "Nostr "+base64.StdEncoding.EncodeToString(b))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// twoPods is the management API as two relay pods serve it: separate handlers
// and stores on one database.
func twoPods(t *testing.T) (podA, podB http.Handler, store *Store, sk string) {
	t.Helper()
	sk = nostr.GeneratePrivateKey()
	pk, _ := nostr.GetPublicKey(sk)
	a, b := NewStore(testDB(t)), NewStore(testDB(t))
	if err := a.Init(); err != nil {
		t.Fatal(err)
	}
	if err := b.Init(); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec(`DELETE FROM management_banned_pubkeys; DELETE FROM management_used_auth_events`); err != nil {
		t.Fatal(err)
	}
	return NewHandler(a, []string{pk}), NewHandler(b, []string{pk}), a, sk
}

func TestManagementAuthCoversTheBody(t *testing.T) {
	pod, _, store, sk := twoPods(t)
	signedFor := listBans
	for name, ev := range map[string]nostr.Event{
		"signed for another command": authFor(t, sk, "POST", &signedFor),
		"no payload tag":             authFor(t, sk, "POST", nil),
	} {
		if w := manage(pod, ev, banKey); w.Code != http.StatusUnauthorized {
			t.Errorf("%s: %d %s, want 401", name, w.Code, w.Body)
		}
	}
	if bans, err := store.ListBannedPubkeys(100, 0); err != nil || len(bans) != 0 {
		t.Errorf("a refused command ran: bans %v, %v", bans, err)
	}
	body := banKey
	if w := manage(pod, authFor(t, sk, "POST", &body), banKey); w.Code != http.StatusOK {
		t.Errorf("signed for this command: %d %s, want 200", w.Code, w.Body)
	}
	if bans, err := store.ListBannedPubkeys(100, 0); err != nil || len(bans) != 1 {
		t.Errorf("the accepted command did not run: bans %v, %v", bans, err)
	}
}

func TestManagementAuthIsAcceptedOnceAcrossPods(t *testing.T) {
	podA, podB, _, sk := twoPods(t)
	body := listBans
	ev := authFor(t, sk, "POST", &body)
	if w := manage(podA, ev, body); w.Code != http.StatusOK {
		t.Fatalf("first use: %d %s", w.Code, w.Body)
	}
	for name, pod := range map[string]http.Handler{"same pod": podA, "other pod": podB} {
		if w := manage(pod, ev, body); w.Code != http.StatusUnauthorized {
			t.Errorf("second use, %s: %d, want 401", name, w.Code)
		}
		// The signature does not cover the id field.
		renamed := ev
		renamed.ID = strings.Repeat("1", 64)
		if w := manage(pod, renamed, body); w.Code != http.StatusUnauthorized {
			t.Errorf("second use under another id, %s: %d, want 401", name, w.Code)
		}
	}

	// At the same moment on both pods, one wins.
	ev = authFor(t, sk, "POST", &body)
	var accepted atomic.Int64
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			if manage([]http.Handler{podA, podB}[i%2], ev, body).Code == http.StatusOK {
				accepted.Add(1)
			}
		})
	}
	wg.Wait()
	if accepted.Load() != 1 {
		t.Errorf("accepted %d times at once, want 1", accepted.Load())
	}
}

// Only an admin's valid event is recorded, and old records are cleared.
func TestUsedAuthRecords(t *testing.T) {
	pod, _, store, sk := twoPods(t)
	count := func() (n int) {
		if err := store.db.QueryRow(`SELECT count(*) FROM management_used_auth_events`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	body := listBans
	if w := manage(pod, authFor(t, nostr.GeneratePrivateKey(), "POST", &body), body); w.Code == http.StatusOK || count() != 0 {
		t.Errorf("a stranger's event: %d, %d recorded, want refused and 0", w.Code, count())
	}
	if _, err := store.db.Exec(`INSERT INTO management_used_auth_events VALUES ('old', now() - interval '1 minute')`); err != nil {
		t.Fatal(err)
	}
	if w := manage(pod, authFor(t, sk, "POST", &body), body); w.Code != http.StatusOK || count() != 1 {
		t.Errorf("%d, %d recorded, want 200 and only the new one", w.Code, count())
	}
}

func TestManagementAuthRefusedWithoutDatabase(t *testing.T) {
	pod, _, store, sk := twoPods(t)
	_ = store.db.Close()
	body := listBans
	if w := manage(pod, authFor(t, sk, "POST", &body), body); w.Code != http.StatusUnauthorized {
		t.Errorf("no way to check for reuse: %d %s, want 401", w.Code, w.Body)
	}
}

// The handler after the check, or the cookie path after a failed one, still
// reads the whole body.
func TestAuthLeavesTheBodyReadable(t *testing.T) {
	sk := nostr.GeneratePrivateKey()
	pk, _ := nostr.GetPublicKey(sk)
	for name, size := range map[string]int{"small": 100, "over the limit": maxAuthBody + 100} {
		body := strings.Repeat("x", size)
		ev := authFor(t, sk, "POST", &body)
		b, _ := json.Marshal(ev)
		r := httptest.NewRequest("POST", "http://relay.test/management", strings.NewReader(body))
		r.Header.Set("Authorization", "Nostr "+base64.StdEncoding.EncodeToString(b))
		_, err := ValidateNIP98Auth(r, []string{pk}, acceptAll{})
		if (err == nil) != (size <= maxAuthBody) {
			t.Errorf("%s: error %v", name, err)
		}
		if got, _ := io.ReadAll(r.Body); string(got) != body {
			t.Errorf("%s: %d of %d bytes left to read", name, len(got), size)
		}
	}
}
