package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fiatjaf/khatru"
	"github.com/nbd-wtf/go-nostr"

	"git.aegis-hq.xyz/coldforge/cloistr-relay/internal/management"
	"git.aegis-hq.xyz/coldforge/cloistr-relay/internal/testdb"
)

const listBannedPubkeys = `{"method":"listbannedpubkeys","params":[]}`

// nip86Request builds a NIP-86 request whose NIP-98 auth event is valid for
// url and body, signed by sk.
func nip86Request(t *testing.T, sk, url, contentType, body string) *http.Request {
	t.Helper()
	sum := sha256.Sum256([]byte(body))
	ev := nostr.Event{Kind: 27235, CreatedAt: nostr.Now(), Tags: nostr.Tags{
		{"u", url}, {"method", "POST"}, {"payload", hex.EncodeToString(sum[:])},
		{"nonce", nostr.GeneratePrivateKey()}}}
	if err := ev.Sign(sk); err != nil {
		t.Fatal(err)
	}
	j, _ := json.Marshal(ev)
	r := httptest.NewRequest(http.MethodPost, url, strings.NewReader(body))
	r.Header.Set("Content-Type", contentType)
	r.Header.Set("Authorization", "Nostr "+base64.StdEncoding.EncodeToString(j))
	return r
}

func serve(h http.Handler, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// relayRoutes mounts the relay and /management the way main() does.
func relayRoutes(rl *khatru.Relay, mgmt http.Handler) *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle("/", withoutBuiltinManagement(rl))
	if mgmt != nil {
		mux.Handle("/management", mgmt)
	}
	return mux
}

func TestRootNIP86_IsNotFound(t *testing.T) {
	stranger := nostr.GeneratePrivateKey()
	rl := khatru.NewRelay()
	rl.ServiceURL = "http://relay.test"

	// Premise: unwrapped, khatru answers any signed key on the root.
	if w := serve(rl, nip86Request(t, stranger, "http://relay.test/", nip86ContentType, `{"method":"supportedmethods","params":[]}`)); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"result"`) {
		t.Fatalf("test premise: bare khatru root answered %d %s, want 200 with a result", w.Code, w.Body)
	}

	mux := relayRoutes(rl, nil)
	for name, req := range map[string]*http.Request{
		"supportedmethods on /": nip86Request(t, stranger, "http://relay.test/", nip86ContentType, `{"method":"supportedmethods","params":[]}`),
		"banpubkey on /":        nip86Request(t, stranger, "http://relay.test/", nip86ContentType, `{"method":"banpubkey","params":["`+strings.Repeat("ab", 32)+`","x"]}`),
		"grantadmin on /":       nip86Request(t, stranger, "http://relay.test/", nip86ContentType, `{"method":"grantadmin","params":["`+strings.Repeat("ab", 32)+`",["banpubkey"]]}`),
		"with a charset":        nip86Request(t, stranger, "http://relay.test/", nip86ContentType+"; charset=utf-8", `{"method":"supportedmethods","params":[]}`),
		"on another path":       nip86Request(t, stranger, "http://relay.test/anything", nip86ContentType, `{"method":"supportedmethods","params":[]}`),
	} {
		if w := serve(mux, req); w.Code != http.StatusNotFound {
			t.Errorf("%s: %d %s, want 404", name, w.Code, w.Body)
		}
	}

	// The relay's other root answers are untouched.
	info := httptest.NewRequest(http.MethodGet, "http://relay.test/", nil)
	info.Header.Set("Accept", "application/nostr+json")
	if w := serve(mux, info); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "supported_nips") {
		t.Errorf("NIP-11 on /: %d %s, want 200 with relay info", w.Code, w.Body)
	}
}

func TestRootNIP86_ManagementStillServesAdminsOnly(t *testing.T) {
	db := testdb.Open(t, "")
	store := management.NewStore(db)
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	management.SetAuthOrigins([]string{"http://relay.test"})

	admin, stranger := nostr.GeneratePrivateKey(), nostr.GeneratePrivateKey()
	adminPK, _ := nostr.GetPublicKey(admin)
	mux := relayRoutes(khatru.NewRelay(), management.NewHandler(store, []string{adminPK}))

	const url = "http://relay.test/management"
	if w := serve(mux, nip86Request(t, admin, url, nip86ContentType, listBannedPubkeys)); w.Code != http.StatusOK || strings.Contains(w.Body.String(), `"error"`) {
		t.Errorf("admin on /management: %d %s, want 200 with a result", w.Code, w.Body)
	}
	if w := serve(mux, nip86Request(t, stranger, url, nip86ContentType, listBannedPubkeys)); w.Code != http.StatusUnauthorized {
		t.Errorf("stranger on /management: %d %s, want 401", w.Code, w.Body)
	}
	if w := serve(mux, nip86Request(t, admin, "http://relay.test/", nip86ContentType, listBannedPubkeys)); w.Code != http.StatusNotFound {
		t.Errorf("admin on /: %d %s, want 404", w.Code, w.Body)
	}
}
