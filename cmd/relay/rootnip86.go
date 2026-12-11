package main

import (
	"mime"
	"net/http"
)

// nip86ContentType marks a NIP-86 management request.
const nip86ContentType = "application/nostr+json+rpc"

// withoutBuiltinManagement answers NIP-86 requests that reach the relay's
// catch-all route with 404.
//
// khatru serves its own NIP-86 handler on every path it is mounted on, keyed
// only on the Content-Type. That handler checks the NIP-98 signature but not
// the admin list. The relay fills in none of its methods, so it can do nothing
// today, but it still answers supportedmethods to any signed key. It also
// reaches go-nostr's request decoding, which panicked on grantadmin and
// revokeadmin before the cloistr fork. The relay has one management surface,
// /management, which is registered as its own route and is not affected.
func withoutBuiltinManagement(relay http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ct := r.Header.Get("Content-Type"); ct != "" {
			if mt, _, err := mime.ParseMediaType(ct); err == nil && mt == nip86ContentType {
				http.NotFound(w, r)
				return
			}
		}
		relay.ServeHTTP(w, r)
	})
}
