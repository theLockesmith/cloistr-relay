package management

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/nbd-wtf/go-nostr"
)

// acceptAll is a UsedEvents that has seen nothing.
type acceptAll struct{}

func (acceptAll) UseAuthEvent(context.Context, string, time.Time) (bool, error) { return true, nil }

func TestMain(m *testing.M) {
	SetAuthOrigins([]string{"http://localhost:3334", "http://relay.test"})
	os.Exit(m.Run())
}

func TestValidateNIP98Auth(t *testing.T) {
	// Generate a test key pair
	sk := nostr.GeneratePrivateKey()
	pk, _ := nostr.GetPublicKey(sk)

	adminPubkeys := []string{pk}

	t.Run("missing auth header", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "http://localhost:3334/management", nil)
		_, err := ValidateNIP98Auth(req, adminPubkeys, acceptAll{})
		if err != ErrMissingAuth {
			t.Errorf("expected ErrMissingAuth, got %v", err)
		}
	})

	t.Run("invalid auth format", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "http://localhost:3334/management", nil)
		req.Header.Set("Authorization", "Bearer invalid")
		_, err := ValidateNIP98Auth(req, adminPubkeys, acceptAll{})
		if err != ErrInvalidAuth {
			t.Errorf("expected ErrInvalidAuth, got %v", err)
		}
	})

	t.Run("invalid base64", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "http://localhost:3334/management", nil)
		req.Header.Set("Authorization", "Nostr not-valid-base64!")
		_, err := ValidateNIP98Auth(req, adminPubkeys, acceptAll{})
		if err != ErrInvalidAuth {
			t.Errorf("expected ErrInvalidAuth, got %v", err)
		}
	})

	t.Run("wrong event kind", func(t *testing.T) {
		event := nostr.Event{
			Kind:      1, // Wrong kind, should be 27235
			CreatedAt: nostr.Timestamp(time.Now().Unix()),
			PubKey:    pk,
			Tags: nostr.Tags{
				{"u", "http://localhost:3334/management"},
				{"method", "POST"},
			},
		}
		_ = event.Sign(sk)

		eventJSON, _ := json.Marshal(event)
		encoded := base64.StdEncoding.EncodeToString(eventJSON)

		req := httptest.NewRequest(http.MethodPost, "http://localhost:3334/management", nil)
		req.Header.Set("Authorization", "Nostr "+encoded)
		_, err := ValidateNIP98Auth(req, adminPubkeys, acceptAll{})
		if err != ErrInvalidEvent {
			t.Errorf("expected ErrInvalidEvent, got %v", err)
		}
	})

	t.Run("expired auth event", func(t *testing.T) {
		event := nostr.Event{
			Kind:      AuthEventKind,
			CreatedAt: nostr.Timestamp(time.Now().Add(-2 * time.Minute).Unix()), // Too old
			PubKey:    pk,
			Tags: nostr.Tags{
				{"u", "http://localhost:3334/management"},
				{"method", "POST"},
			},
		}
		_ = event.Sign(sk)

		eventJSON, _ := json.Marshal(event)
		encoded := base64.StdEncoding.EncodeToString(eventJSON)

		req := httptest.NewRequest(http.MethodPost, "http://localhost:3334/management", nil)
		req.Header.Set("Authorization", "Nostr "+encoded)
		_, err := ValidateNIP98Auth(req, adminPubkeys, acceptAll{})
		if err != ErrExpiredAuth {
			t.Errorf("expected ErrExpiredAuth, got %v", err)
		}
	})

	t.Run("missing u tag", func(t *testing.T) {
		event := nostr.Event{
			Kind:      AuthEventKind,
			CreatedAt: nostr.Timestamp(time.Now().Unix()),
			PubKey:    pk,
			Tags: nostr.Tags{
				{"method", "POST"},
			},
		}
		_ = event.Sign(sk)

		eventJSON, _ := json.Marshal(event)
		encoded := base64.StdEncoding.EncodeToString(eventJSON)

		req := httptest.NewRequest(http.MethodPost, "http://localhost:3334/management", nil)
		req.Header.Set("Authorization", "Nostr "+encoded)
		_, err := ValidateNIP98Auth(req, adminPubkeys, acceptAll{})
		if err != ErrInvalidURL {
			t.Errorf("expected ErrInvalidURL, got %v", err)
		}
	})

	t.Run("url mismatch", func(t *testing.T) {
		event := nostr.Event{
			Kind:      AuthEventKind,
			CreatedAt: nostr.Timestamp(time.Now().Unix()),
			PubKey:    pk,
			Tags: nostr.Tags{
				{"u", "http://other-host:3334/management"},
				{"method", "POST"},
			},
		}
		_ = event.Sign(sk)

		eventJSON, _ := json.Marshal(event)
		encoded := base64.StdEncoding.EncodeToString(eventJSON)

		req := httptest.NewRequest(http.MethodPost, "http://localhost:3334/management", nil)
		req.Header.Set("Authorization", "Nostr "+encoded)
		_, err := ValidateNIP98Auth(req, adminPubkeys, acceptAll{})
		if err != ErrInvalidURL {
			t.Errorf("expected ErrInvalidURL, got %v", err)
		}
	})

	t.Run("method mismatch", func(t *testing.T) {
		event := nostr.Event{
			Kind:      AuthEventKind,
			CreatedAt: nostr.Timestamp(time.Now().Unix()),
			PubKey:    pk,
			Tags: nostr.Tags{
				{"u", "http://localhost:3334/management"},
				{"method", "GET"}, // Should be POST
			},
		}
		_ = event.Sign(sk)

		eventJSON, _ := json.Marshal(event)
		encoded := base64.StdEncoding.EncodeToString(eventJSON)

		req := httptest.NewRequest(http.MethodPost, "http://localhost:3334/management", nil)
		req.Header.Set("Authorization", "Nostr "+encoded)
		_, err := ValidateNIP98Auth(req, adminPubkeys, acceptAll{})
		if err != ErrInvalidMethod {
			t.Errorf("expected ErrInvalidMethod, got %v", err)
		}
	})

	t.Run("non-admin pubkey", func(t *testing.T) {
		otherSk := nostr.GeneratePrivateKey()
		otherPk, _ := nostr.GetPublicKey(otherSk)

		event := nostr.Event{
			Kind:      AuthEventKind,
			CreatedAt: nostr.Timestamp(time.Now().Unix()),
			PubKey:    otherPk,
			Tags: nostr.Tags{
				{"u", "http://localhost:3334/management"},
				{"method", "POST"},
			},
		}
		_ = event.Sign(otherSk)

		eventJSON, _ := json.Marshal(event)
		encoded := base64.StdEncoding.EncodeToString(eventJSON)

		req := httptest.NewRequest(http.MethodPost, "http://localhost:3334/management", nil)
		req.Header.Set("Authorization", "Nostr "+encoded)
		_, err := ValidateNIP98Auth(req, adminPubkeys, acceptAll{})
		if err != ErrNotAdmin {
			t.Errorf("expected ErrNotAdmin, got %v", err)
		}
	})

	t.Run("valid auth", func(t *testing.T) {
		event := nostr.Event{
			Kind:      AuthEventKind,
			CreatedAt: nostr.Timestamp(time.Now().Unix()),
			PubKey:    pk,
			Tags: nostr.Tags{
				{"u", "http://localhost:3334/management"},
				{"method", "POST"},
			},
		}
		_ = event.Sign(sk)

		eventJSON, _ := json.Marshal(event)
		encoded := base64.StdEncoding.EncodeToString(eventJSON)

		req := httptest.NewRequest(http.MethodPost, "http://localhost:3334/management", nil)
		req.Header.Set("Authorization", "Nostr "+encoded)
		pubkey, err := ValidateNIP98Auth(req, adminPubkeys, acceptAll{})
		if err != nil {
			t.Errorf("expected no error, got %v", err)
		}
		if pubkey != pk {
			t.Errorf("expected pubkey %s, got %s", pk, pubkey)
		}
	})
}

// The URL must be on a configured origin. Headers the client sends do not move
// it, so an event signed for another relay, such as staging, is refused.
func TestAuthOriginIsConfiguredNotTakenFromTheRequest(t *testing.T) {
	SetAuthOrigins(AuthOriginsForRelay("wss://relay.cloistr.xyz"))
	defer SetAuthOrigins([]string{"http://localhost:3334", "http://relay.test"})
	sk := nostr.GeneratePrivateKey()
	pk, _ := nostr.GetPublicKey(sk)
	for _, tc := range []struct {
		name, signed, host, fwdHost string
		ok                          bool
	}{
		{"production, as served", "https://relay.cloistr.xyz/management", "relay.cloistr.xyz", "", true},
		{"admin host", "https://relay-admin.cloistr.xyz/management", "relay-admin.cloistr.xyz", "", true},
		{"signed for staging, staging headers", "https://relay.staging.cloistr.xyz/management", "relay.staging.cloistr.xyz", "relay.staging.cloistr.xyz", false},
		{"signed for staging, production host", "https://relay.staging.cloistr.xyz/management", "relay.cloistr.xyz", "", false},
		{"plain http", "http://relay.cloistr.xyz/management", "relay.cloistr.xyz", "", false},
		{"another path", "https://relay.cloistr.xyz/other", "relay.cloistr.xyz", "", false},
		{"origin as a prefix", "https://relay.cloistr.xyz.evil.example/management", "relay.cloistr.xyz", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ev := nostr.Event{Kind: AuthEventKind, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"u", tc.signed}, {"method", "POST"}}}
			if err := ev.Sign(sk); err != nil {
				t.Fatal(err)
			}
			b, _ := json.Marshal(ev)
			req := httptest.NewRequest(http.MethodPost, "http://"+tc.host+"/management", nil)
			req.Header.Set("Authorization", "Nostr "+base64.StdEncoding.EncodeToString(b))
			req.Header.Set("X-Forwarded-Proto", "https")
			if tc.fwdHost != "" {
				req.Header.Set("X-Forwarded-Host", tc.fwdHost)
			}
			_, err := ValidateNIP98Auth(req, []string{pk}, acceptAll{})
			if (err == nil) != tc.ok {
				t.Errorf("error = %v, want accepted = %v", err, tc.ok)
			}
		})
	}
	if got := AuthOriginsForRelay("wss://git.cloistr.xyz"); len(got) != 1 || got[0] != "https://git.cloistr.xyz" {
		t.Errorf("codex relay origins = %v", got)
	}
}
