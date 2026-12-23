package httpmw

import (
	"errors"
	"net/http"

	"github.com/yshengliao/gortexa/httpmw/internal/command"
)

// ConcurrencyLimit shares a non-queuing limit across all handlers wrapped
// by the returned function. The slot belongs to the handler until it exits,
// even if the caller disconnects.
func ConcurrencyLimit(max int) (func(http.Handler) http.Handler, error) {
	if max < 1 {
		return nil, errors.New("httpmw: concurrency limit must be positive")
	}
	slots := make(chan struct{}, max)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
				next.ServeHTTP(w, r)
			default:
				command.Fail(w, r, http.StatusServiceUnavailable)
			}
		})
	}, nil
}
