// Package command shares input limits and safe failures between command middleware.
package command

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"

	"github.com/yshengliao/gortexa/apperr"
	"github.com/yshengliao/gortexa/internal/requestid"
)

var ErrSize = errors.New("request too large")
var ErrInput = errors.New("invalid request")

func ValidLimit(n int64) bool { return n > 0 && n < math.MaxInt64 }

// Body closes the original stream and restores exactly the bytes that were read.
func Body(r *http.Request, max int64) ([]byte, error) {
	if !ValidLimit(max) || r.ContentLength > max {
		return nil, ErrSize
	}
	if r.Body == nil {
		return nil, nil
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, max+1))
	_ = r.Body.Close()
	if int64(len(b)) > max {
		return nil, ErrSize
	}
	if err != nil {
		return nil, ErrInput
	}
	r.Body = io.NopCloser(bytes.NewReader(b))
	return b, nil
}

// Reject ambiguous single-value fields, including different case spellings.
func Field(h http.Header, name string) (string, bool) {
	var v string
	for k, vs := range h {
		if !strings.EqualFold(k, name) {
			continue
		}
		if k != http.CanonicalHeaderKey(name) || v != "" || len(vs) != 1 || vs[0] == "" {
			return "", false
		}
		v = vs[0]
	}
	return v, true
}

// Preserve the order of multiple values of the same key.
func Query(u *url.URL) (string, error) {
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return "", ErrInput
	}
	return q.Encode(), nil
}

func Fail(w http.ResponseWriter, r *http.Request, status int) {
	cat := apperr.CatInvalidArgument
	switch status {
	case 401:
		cat = apperr.CatUnauthenticated
	case 403:
		cat = apperr.CatPermissionDenied
	case 404:
		cat = apperr.CatNotFound
	case 409:
		cat = apperr.CatAborted
	case 413:
		cat = apperr.CatResourceExhausted
	case 500:
		cat = apperr.CatInternal
	case 503:
		cat = apperr.CatUnavailable
	}
	_, body := apperr.ToHTTP(apperr.New(cat, http.StatusText(status)))
	body.RequestID, _ = requestid.From(r.Context())
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
