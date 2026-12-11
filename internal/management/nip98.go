package management

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/nbd-wtf/go-nostr"
)

const (
	// NIP-98 auth event kind
	AuthEventKind = 27235

	// Maximum age for auth events (60 seconds as per NIP-98)
	MaxAuthEventAge = 60 * time.Second

	// maxAuthBody is the largest request body an auth event can cover.
	maxAuthBody = 1 << 20
)

var (
	ErrMissingAuth   = errors.New("missing Nostr authorization header")
	ErrInvalidAuth   = errors.New("invalid authorization format")
	ErrInvalidEvent  = errors.New("invalid auth event")
	ErrExpiredAuth   = errors.New("auth event expired")
	ErrInvalidURL    = errors.New("auth event URL mismatch")
	ErrInvalidMethod = errors.New("auth event method mismatch")
	ErrInvalidSig    = errors.New("auth event signature invalid")
	ErrNotAdmin      = errors.New("pubkey not authorized as admin")
	ErrPayload       = errors.New("auth event payload hash missing or not for this body")
	ErrUsedAuth      = errors.New("auth event already used")
	ErrReuseCheck    = errors.New("could not check the auth event, try again")
)

// UsedEvents records auth events, so that each is accepted once. Store does it
// in the database, which every relay pod shares.
type UsedEvents interface {
	// UseAuthEvent records id until the given time. It reports false when id
	// was already recorded.
	UseAuthEvent(ctx context.Context, id string, until time.Time) (bool, error)
}

// ValidateNIP98Auth validates a NIP-98 HTTP Auth event from the Authorization header
// Returns the authenticated pubkey or an error
//
// The event is good for one request: its URL, its method and, through the
// payload tag, its body. The body can still be read afterwards.
func ValidateNIP98Auth(r *http.Request, adminPubkeys []string, used UsedEvents) (string, error) {
	authHeader := r.Header.Get("Authorization")
	if authHeader == "" {
		return "", ErrMissingAuth
	}

	if !strings.HasPrefix(authHeader, "Nostr ") {
		return "", ErrInvalidAuth
	}

	// Decode base64 event
	eventB64 := strings.TrimPrefix(authHeader, "Nostr ")
	eventJSON, err := base64.StdEncoding.DecodeString(eventB64)
	if err != nil {
		return "", ErrInvalidAuth
	}

	// Parse event
	var event nostr.Event
	if err := json.Unmarshal(eventJSON, &event); err != nil {
		return "", ErrInvalidEvent
	}

	// Validate event kind (must be 27235)
	if event.Kind != AuthEventKind {
		return "", ErrInvalidEvent
	}

	// Validate timestamp (must be within 60 seconds)
	eventTime := event.CreatedAt.Time()
	now := time.Now()
	if now.Sub(eventTime) > MaxAuthEventAge || eventTime.Sub(now) > MaxAuthEventAge {
		return "", ErrExpiredAuth
	}

	// Validate "u" tag (URL must match)
	uTag := event.Tags.Find("u")
	if len(uTag) < 2 {
		return "", ErrInvalidURL
	}
	if !originMatches(uTag[1], r) {
		return "", ErrInvalidURL
	}

	// Validate "method" tag (HTTP method must match)
	methodTag := event.Tags.Find("method")
	if len(methodTag) < 2 {
		return "", ErrInvalidMethod
	}
	if strings.ToUpper(methodTag[1]) != r.Method {
		return "", ErrInvalidMethod
	}

	// Validate the id, which the signature check ignores and reuse is tracked by
	if !event.CheckID() {
		return "", ErrInvalidEvent
	}

	// Validate signature
	valid, err := event.CheckSignature()
	if err != nil || !valid {
		return "", ErrInvalidSig
	}

	// Validate pubkey is in admin list
	if !slices.Contains(adminPubkeys, event.PubKey) {
		return "", ErrNotAdmin
	}

	if err := checkPayload(r, event.Tags); err != nil {
		return "", err
	}

	// Last, so only an event that would be accepted is recorded. It is kept well
	// past the moment it turns too old, to allow for clocks that differ.
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	fresh, err := used.UseAuthEvent(ctx, event.ID, event.CreatedAt.Time().Add(5*MaxAuthEventAge))
	if err != nil {
		log.Printf("Admin auth reuse check failed: %v", err)
		return "", ErrReuseCheck
	}
	if !fresh {
		return "", ErrUsedAuth
	}

	return event.PubKey, nil
}

// checkPayload requires a body to match the event's payload tag, its SHA-256.
// Without a body the tag may be left out.
func checkPayload(r *http.Request, tags nostr.Tags) error {
	var body []byte
	if r.Body != nil {
		original := r.Body
		var err error
		body, err = io.ReadAll(io.LimitReader(original, maxAuthBody+1))
		r.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(body), original), original}
		if err != nil || len(body) > maxAuthBody {
			return ErrPayload
		}
	}
	payload := tags.Find("payload")
	if len(payload) < 2 {
		if len(body) > 0 {
			return ErrPayload
		}
		return nil
	}
	sum := sha256.Sum256(body)
	if !strings.EqualFold(payload[1], hex.EncodeToString(sum[:])) {
		return ErrPayload
	}
	return nil
}

var authOrigins atomic.Pointer[[]string]

// SetAuthOrigins sets the origins, such as https://relay.example.org, that an
// admin auth event's URL may name. Until it is called no event is accepted.
// The request's own Host and X-Forwarded-* headers are not used: they come from
// the client, so an event signed for another relay could be sent here.
func SetAuthOrigins(origins []string) {
	o := slices.Clone(origins)
	authOrigins.Store(&o)
}

// AuthOriginsForRelay returns the origins of a relay served at relayURL (ws or
// wss): its own host, and for a host starting "relay." the admin host
// "relay-admin." beside it.
func AuthOriginsForRelay(relayURL string) []string {
	u, err := url.Parse(relayURL)
	if err != nil || u.Host == "" {
		return nil
	}
	scheme := "https"
	if u.Scheme == "ws" || u.Scheme == "http" {
		scheme = "http"
	}
	origins := []string{scheme + "://" + u.Host}
	if rest, ok := strings.CutPrefix(u.Host, "relay."); ok {
		origins = append(origins, scheme+"://relay-admin."+rest)
	}
	return origins
}

// originMatches reports whether u is this request's path on a configured origin.
func originMatches(u string, r *http.Request) bool {
	origins := authOrigins.Load()
	return origins != nil && slices.Contains(*origins, strings.TrimSuffix(u, r.URL.Path)) &&
		strings.HasSuffix(u, r.URL.Path)
}
