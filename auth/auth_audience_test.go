package auth_test

import (
	"crypto"
	"crypto/elliptic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/yshengliao/gortexa/auth"
)

var audSecret = []byte("test-secret-0123456789abcdef-0123456789")

// TestAudienceIsolation pins that a configured audience isolates services
// sharing a secret and issuer: tokens minted for one audience are rejected by
// a verifier expecting another, and by-audience verification round-trips.
func TestAudienceIsolation(t *testing.T) {
	svcA := auth.MustNewVerifier(audSecret, "gortexa", "service-a")
	svcB := auth.MustNewVerifier(audSecret, "gortexa", "service-b")

	tok, err := svcA.Sign("u1", []string{"admin"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svcA.Verify(tok); err != nil {
		t.Fatalf("same-audience verify: %v", err)
	}
	if _, err := svcB.Verify(tok); err == nil {
		t.Fatal("service B accepted a token minted for service A's audience")
	}
}

// TestAudienceUnsetKeepsLegacyBehaviour pins backwards compatibility: with no
// audience configured, tokens carry no aud claim and verification does not
// require one.
func TestAudienceUnsetKeepsLegacyBehaviour(t *testing.T) {
	v := auth.MustNewVerifier(audSecret, "gortexa")
	tok, err := v.Sign("u1", nil, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	claims, err := v.Verify(tok)
	if err != nil {
		t.Fatalf("legacy verify: %v", err)
	}
	if len(claims.Audience) != 0 {
		t.Fatalf("unexpected aud claim without configured audience: %v", claims.Audience)
	}

	// A verifier WITH an audience must reject a legacy token lacking aud.
	strict := auth.MustNewVerifier(audSecret, "gortexa", "service-a")
	if _, err := strict.Verify(tok); err == nil {
		t.Fatal("audience-requiring verifier accepted a token without aud")
	}
}

// TestLegacyAudience verifies the variadic constructors' existing behaviour.
// Applications should supply only one audience.
func TestLegacyAudience(t *testing.T) {
	key := mustEC(t, elliptic.P256())
	keys, err := auth.NewStaticKeySet(map[string]crypto.PublicKey{"key": &key.PublicKey})
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"first", "second"}, {"", "second"}} {
		hs, err := auth.NewVerifier(audSecret, "issuer", args...)
		if err != nil {
			t.Fatal(err)
		}
		es, err := auth.NewKeySetVerifier(keys, "issuer", args...)
		if err != nil {
			t.Fatal(err)
		}
		for _, aud := range []string{"first", "second"} {
			claims := jwt.RegisteredClaims{Issuer: "issuer", Audience: jwt.ClaimStrings{aud}, ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour))}
			for _, tc := range []struct {
				v      *auth.Verifier
				method jwt.SigningMethod
				key    any
			}{
				{hs, jwt.SigningMethodHS256, audSecret}, {es, jwt.SigningMethodES256, key},
			} {
				token := jwt.NewWithClaims(tc.method, claims)
				token.Header["kid"] = "key"
				raw, err := token.SignedString(tc.key)
				if err != nil {
					t.Fatal(err)
				}
				_, err = tc.v.Verify(raw)
				if (err == nil) != (args[0] == "" || aud == args[0]) {
					t.Errorf("%s audiences %q token %q: %v", tc.method.Alg(), args, aud, err)
				}
			}
		}
	}
}
