package httpmw

import (
	"bufio"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"

	"github.com/felixge/httpsnoop"

	"github.com/yshengliao/gortexa/httpmw/internal/command"
)

// Recover returns an empty 500 for a panic before the response starts.
// Once a response is committed, abort it rather than append a second body.
// Neither the panic value nor a request dump is safe for logs.
func Recover(log *slog.Logger) func(http.Handler) http.Handler {
	return recovery(log, false, nil)
}

// RecoverJSON uses the client-safe error envelope for uncommitted panics.
// It has the same abort and logging behaviour as Recover.
func RecoverJSON(log *slog.Logger) func(http.Handler) http.Handler {
	return recovery(log, true, nil)
}

// RecoverWithJSON lets an application encode a public 500 response using
// only the request ID. The callback must be safe for concurrent use. An
// invalid response or a panic falls back to the standard envelope.
func RecoverWithJSON(log *slog.Logger, encode func(requestID string) []byte) func(http.Handler) http.Handler {
	return recovery(log, true, encode)
}

func publicJSON(encode func(string) []byte, id string) []byte {
	defer func() { _ = recover() }()
	b := encode(id)
	if len(b) > 64<<10 || !json.Valid(b) {
		return nil
	}
	return b
}

func recovery(log *slog.Logger, jsonBody bool, encode func(string) []byte) func(http.Handler) http.Handler {
	if log == nil {
		log = slog.Default()
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			committed := false
			defer func() {
				if v := recover(); v != nil {
					if v == http.ErrAbortHandler {
						panic(v)
					}
					id, _ := RequestIDFrom(r.Context())
					log.ErrorContext(r.Context(), "http handler panic", "request_id", id, "committed", committed)
					if committed {
						panic(http.ErrAbortHandler)
					}
					// A handler may have staged cookies, redirects or an
					// incompatible content length before panicking.
					clear(w.Header())
					if id != "" {
						w.Header().Set("X-Request-ID", id)
					}
					if encode != nil {
						if b := publicJSON(encode, id); b != nil {
							w.Header().Set("Content-Type", "application/json")
							w.Header().Set("Cache-Control", "no-store")
							w.WriteHeader(http.StatusInternalServerError)
							_, _ = w.Write(b)
							return
						}
					}
					if jsonBody {
						command.Fail(w, r, http.StatusInternalServerError)
						return
					}
					w.WriteHeader(http.StatusInternalServerError)
				}
			}()
			next.ServeHTTP(trackCommit(w, &committed), r)
		})
	}
}

// Keep optional ResponseWriter interfaces (including streaming) intact.
func trackCommit(w http.ResponseWriter, committed *bool) http.ResponseWriter {
	return httpsnoop.Wrap(w, httpsnoop.Hooks{
		WriteHeader: func(next httpsnoop.WriteHeaderFunc) httpsnoop.WriteHeaderFunc {
			return func(code int) {
				next(code)
				if code == http.StatusSwitchingProtocols || code >= 200 {
					*committed = true
				}
			}
		},
		Write: func(next httpsnoop.WriteFunc) httpsnoop.WriteFunc {
			return func(p []byte) (int, error) { *committed = true; return next(p) }
		},
		ReadFrom: func(next httpsnoop.ReadFromFunc) httpsnoop.ReadFromFunc {
			return func(src io.Reader) (int64, error) { *committed = true; return next(src) }
		},
		Flush: func(next httpsnoop.FlushFunc) httpsnoop.FlushFunc {
			return func() { *committed = true; next() }
		},
		FlushError: func(next httpsnoop.FlushErrorFunc) httpsnoop.FlushErrorFunc {
			return func() error { *committed = true; return next() }
		},
		Hijack: func(next httpsnoop.HijackFunc) httpsnoop.HijackFunc {
			return func() (net.Conn, *bufio.ReadWriter, error) {
				conn, rw, err := next()
				if err == nil {
					*committed = true
				}
				return conn, rw, err
			}
		},
	})
}
