// Package requestid shares request identity across HTTP and gRPC.
package requestid

import (
	"context"
	"crypto/rand"
	"encoding/hex"
)

type key struct{}

func With(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, key{}, id)
}

func From(ctx context.Context) (string, bool) {
	id, ok := ctx.Value(key{}).(string)
	return id, ok && id != ""
}

func New() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// maxRequestIDLen bounds a client-supplied request id. UUID/hex ids fit easily;
// the cap stops an unbounded id from being stored, logged, and reflected.
const maxRequestIDLen = 128

// Valid reports whether s is a safe-to-reflect request id: non-empty,
// within maxRequestIDLen, and limited to an unambiguous, log-safe charset. The
// gateway/MCP layers reuse it before echoing a client-supplied X-Request-Id.
func Valid(s string) bool {
	if s == "" || len(s) > maxRequestIDLen {
		return false
	}
	for _, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '-', c == '_', c == '.':
		default:
			return false
		}
	}
	return true
}
