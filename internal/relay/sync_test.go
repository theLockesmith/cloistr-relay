package relay

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fasthttp/websocket"
	"github.com/fiatjaf/eventstore/postgresql"
	"github.com/fiatjaf/khatru"

	"git.aegis-hq.xyz/coldforge/cloistr-relay/internal/config"
)

// The relay does not offer NIP-77, and answers a message type it does not know
// with a NOTICE, on a connection that stays usable.
func TestNoNIP77(t *testing.T) {
	cfg := &config.Config{MaxMessageSize: 1 << 16}
	for name, r := range map[string]*khatru.Relay{
		"NewRelay":            NewRelay(cfg, &postgresql.PostgresBackend{}, nil),
		"NewRelayWithOptions": NewRelayWithOptions(cfg, &postgresql.PostgresBackend{}, nil, nil, nil),
	} {
		t.Run(name, func(t *testing.T) {
			if r.Negentropy {
				t.Error("NIP-77 is on")
			}
			srv := httptest.NewServer(r)
			defer srv.Close()

			conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			for range 2 {
				if err := conn.WriteMessage(websocket.TextMessage, []byte(`["SOMETHING","x"]`)); err != nil {
					t.Fatal(err)
				}
				_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				_, msg, err := conn.ReadMessage()
				if err != nil || !strings.HasPrefix(string(msg), `["NOTICE"`) {
					t.Fatalf("answer = %s, %v, want a NOTICE", msg, err)
				}
			}

			req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
			req.Header.Set("Accept", "application/nostr+json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			var info struct {
				NIPs []int `json:"supported_nips"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&info); err != nil || len(info.NIPs) == 0 {
				t.Fatalf("relay information: %v, NIPs %v", err, info.NIPs)
			}
			for _, n := range info.NIPs {
				if n == 77 {
					t.Errorf("advertises NIP-77: %v", info.NIPs)
				}
			}
		})
	}
}
