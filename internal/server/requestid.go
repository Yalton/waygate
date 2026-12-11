package server

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"

	"github.com/waygate-ai/waygate/internal/router"
)

// requestIDHeader carries the per-request ID in both directions: a caller may
// send one, and every response returns the ID Waygate used.
const requestIDHeader = "X-Request-Id"

// withRequestID gives every request an ID, returns it in X-Request-Id and
// puts it in the request context so log lines can carry it. A caller-supplied
// ID is kept when it is short and printable, so traces can span services.
func withRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get(requestIDHeader)
		if !validRequestID(id) {
			id = newRequestID()
		}
		w.Header().Set(requestIDHeader, id)
		next.ServeHTTP(w, r.WithContext(router.WithRequestID(r.Context(), id)))
	})
}

func validRequestID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if c < 0x21 || c > 0x7e {
			return false
		}
	}
	return true
}

func newRequestID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
