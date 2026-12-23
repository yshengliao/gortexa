package signature_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yshengliao/gortexa/httpmw/signature"
)

func TestBoundMessage(t *testing.T) {
	r := httptest.NewRequest("POST", "/v1/a%2Fb?z=a%20b&x=2&x=1", strings.NewReader("actor=impostor"))
	r.Header.Set(signature.TenantHeader, "north")
	r.Header.Set("Idempotency-Key", "order-1")
	r.Header.Set(signature.NonceHeader, "000102030405060708090a0b0c0d0e0f")
	b := signature.Binding{Profile: "settle-v3", KeyVersion: "k2", Subject: "s3", Resource: "item-4"}
	// Generated independently with Python's hmac.digest.
	for stamp, want := range map[string]string{
		"1700000000":           "7e05489d38bf7e5fdcfa8f5be0f1aeb819f147639be18c2d76fe5569a486d15e",
		"2023-11-14T22:13:20Z": "43a16dc04e64b76c2d65611a70158e45e6588bc78910fa473c292c56e4d7fbc4",
	} {
		r.Header.Set(signature.TimestampHeader, stamp)
		msg, p, at, err := signature.BoundMessage(r, b, 128)
		if err != nil || p.Tenant != "north" || at.Unix() != 1700000000 {
			t.Fatal("message", err)
		}
		mac := hmac.New(sha256.New, secret('a'))
		_, _ = mac.Write(msg)
		if hex.EncodeToString(mac.Sum(nil)) != want {
			t.Fatal("wire format drift")
		}
	}
	reject := func(max int64) {
		t.Helper()
		if _, _, _, err := signature.BoundMessage(r, b, max); err == nil {
			t.Fatal("invalid binding accepted")
		}
	}
	for _, stamp := range []string{"01700000000", "-1", "2023-11-14T22:13:20+00:00", "2023-11-14T22:13:20.1234567891Z", ""} {
		r.Header.Set(signature.TimestampHeader, stamp)
		reject(128)
	}
	r.Header.Set(signature.TimestampHeader, "1700000000")
	b.Subject = "s3\nitem"
	reject(128)
	b.Subject = ""
	r.Header.Add(signature.NonceHeader, "second")
	reject(128)
	r.Header.Set(signature.NonceHeader, strings.Repeat("0", 32))
	reject(2)
}
