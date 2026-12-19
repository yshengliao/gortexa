package auth_test

import (
	"crypto"
	"crypto/elliptic"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/golang-jwt/jwt/v5"

	apperr "github.com/yshengliao/gortexa/apperr"
	"github.com/yshengliao/gortexa/auth"
)

func signClaimsHS256(t *testing.T, claims jwt.MapClaims) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, err := tok.SignedString(secret)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// TestVerifyIATValidation covers all three cases from #141 (missing iat,
// future iat, and old iat) across disabled, WithIssuedAt, and WithMaxTokenAge
// verifier configurations.
func TestVerifyIATValidation(t *testing.T) {
	type tokenSpec struct {
		name      string
		build     func(t *testing.T, now time.Time) string
		wantDef   error // nil means accepted
		wantIAT   error
		wantAge24 error
	}

	cases := []tokenSpec{
		{
			name: "missing iat with valid exp",
			build: func(t *testing.T, now time.Time) string {
				return signClaimsHS256(t, jwt.MapClaims{
					"sub": "u",
					"iss": "gortexa",
					"exp": now.Add(time.Hour).Unix(),
				})
			},
			wantDef:   nil,
			wantIAT:   auth.ErrMissingIssuedAt,
			wantAge24: auth.ErrMissingIssuedAt,
		},
		{
			name: "future iat +10m beyond 60s leeway",
			build: func(t *testing.T, now time.Time) string {
				return signClaimsHS256(t, jwt.MapClaims{
					"sub": "u",
					"iss": "gortexa",
					"iat": now.Add(10 * time.Minute).Unix(),
					"exp": now.Add(time.Hour).Unix(),
				})
			},
			wantDef:   nil,
			wantIAT:   auth.ErrFutureIssuedAt,
			wantAge24: auth.ErrFutureIssuedAt,
		},
		{
			name: "future iat +61s just past 60s leeway",
			build: func(t *testing.T, now time.Time) string {
				return signClaimsHS256(t, jwt.MapClaims{
					"sub": "u",
					"iss": "gortexa",
					"iat": now.Add(61 * time.Second).Unix(),
					"exp": now.Add(time.Hour).Unix(),
				})
			},
			wantDef:   nil,
			wantIAT:   auth.ErrFutureIssuedAt,
			wantAge24: auth.ErrFutureIssuedAt,
		},
		{
			name: "future iat +60s at exact leeway boundary",
			build: func(t *testing.T, now time.Time) string {
				return signClaimsHS256(t, jwt.MapClaims{
					"sub": "u",
					"iss": "gortexa",
					"iat": now.Add(60 * time.Second).Unix(),
					"exp": now.Add(time.Hour).Unix(),
				})
			},
			wantDef:   nil,
			wantIAT:   nil,
			wantAge24: nil,
		},
		{
			name: "old iat -1y with exp +1y",
			build: func(t *testing.T, now time.Time) string {
				return signClaimsHS256(t, jwt.MapClaims{
					"sub": "u",
					"iss": "gortexa",
					"iat": now.Add(-365 * 24 * time.Hour).Unix(),
					"exp": now.Add(365 * 24 * time.Hour).Unix(),
				})
			},
			wantDef:   nil,
			wantIAT:   nil,
			wantAge24: auth.ErrTokenTooOld,
		},
		{
			name: "iat exactly 24h ago at max age boundary",
			build: func(t *testing.T, now time.Time) string {
				return signClaimsHS256(t, jwt.MapClaims{
					"sub": "u",
					"iss": "gortexa",
					"iat": now.Add(-24 * time.Hour).Unix(),
					"exp": now.Add(time.Hour).Unix(),
				})
			},
			wantDef:   nil,
			wantIAT:   nil,
			wantAge24: nil,
		},
		{
			name: "iat 24h+1s ago just past max age",
			build: func(t *testing.T, now time.Time) string {
				return signClaimsHS256(t, jwt.MapClaims{
					"sub": "u",
					"iss": "gortexa",
					"iat": now.Add(-24*time.Hour - time.Second).Unix(),
					"exp": now.Add(time.Hour).Unix(),
				})
			},
			wantDef:   nil,
			wantIAT:   nil,
			wantAge24: auth.ErrTokenTooOld,
		},
	}

	assertResult := func(t *testing.T, v *auth.Verifier, tok string, wantErr error) {
		t.Helper()
		_, err := v.Verify(tok)
		if wantErr == nil {
			if err != nil {
				t.Fatalf("Verify() unexpected err = %v", err)
			}
			return
		}
		if !apperr.Is(err, apperr.CatUnauthenticated) {
			t.Fatalf("Verify() err = %v, want CatUnauthenticated", err)
		}
		ae, ok := errors.AsType[*apperr.Error](err)
		if !ok || ae.Msg != "invalid or expired token" {
			t.Fatalf("client message = %v, want generic 'invalid or expired token'", err)
		}
		if !errors.Is(err, wantErr) {
			t.Fatalf("Verify() cause = %v, want errors.Is(%v)", err, wantErr)
		}
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			modes := []struct {
				name  string
				build func() (*auth.Verifier, error)
				want  error
			}{
				{"disabled", func() (*auth.Verifier, error) { return auth.NewVerifier(secret, "gortexa") }, tc.wantDef},
				{"WithIssuedAt", func() (*auth.Verifier, error) {
					return auth.NewVerifierWithOptions(secret, "gortexa", "", auth.WithIssuedAt())
				}, tc.wantIAT},
				{"WithMaxTokenAge", func() (*auth.Verifier, error) {
					return auth.NewVerifierWithOptions(secret, "gortexa", "", auth.WithMaxTokenAge(24*time.Hour))
				}, tc.wantAge24},
			}
			for _, mode := range modes {
				t.Run(mode.name, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						tok := tc.build(t, time.Now())
						v, err := mode.build()
						if err != nil {
							t.Fatal(err)
						}
						assertResult(t, v, tok, mode.want)
					})
				})
			}
		})
	}
}

func TestVerifySignRoundTripWithIATOptions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v, err := auth.NewVerifierWithOptions(
			secret,
			"gortexa",
			"svc",
			auth.WithIssuedAt(),
			auth.WithMaxTokenAge(time.Hour),
		)
		if err != nil {
			t.Fatal(err)
		}
		tok, err := v.Sign("user-1", []string{"admin"}, 48*time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := v.Verify(tok); err != nil {
			t.Fatalf("freshly signed token rejected: %v", err)
		}
		time.Sleep(time.Hour + time.Second)
		if _, err := v.Verify(tok); !errors.Is(err, auth.ErrTokenTooOld) {
			t.Fatalf("aged token err = %v, want ErrTokenTooOld", err)
		}
	})
}

func TestKeySetVerifierWithIATOptions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ec := mustEC(t, elliptic.P256())
		ks, err := auth.NewStaticKeySet(map[string]crypto.PublicKey{"k1": &ec.PublicKey})
		if err != nil {
			t.Fatal(err)
		}
		v, err := auth.NewKeySetVerifierWithOptions(ks, "gortexa", "", auth.WithMaxTokenAge(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		signEC := func(claims jwt.MapClaims) string {
			tok := jwt.NewWithClaims(jwt.SigningMethodES256, claims)
			tok.Header["kid"] = "k1"
			s, err := tok.SignedString(ec)
			if err != nil {
				t.Fatal(err)
			}
			return s
		}

		now := time.Now()
		missing := signEC(jwt.MapClaims{"sub": "u", "iss": "gortexa", "exp": now.Add(time.Hour).Unix()})
		if _, err := v.Verify(missing); !errors.Is(err, auth.ErrMissingIssuedAt) {
			t.Fatalf("missing iat err = %v, want ErrMissingIssuedAt", err)
		}
		old := signEC(jwt.MapClaims{
			"sub": "u",
			"iss": "gortexa",
			"iat": now.Add(-2 * time.Hour).Unix(),
			"exp": now.Add(time.Hour).Unix(),
		})
		if _, err := v.Verify(old); !errors.Is(err, auth.ErrTokenTooOld) {
			t.Fatalf("old iat err = %v, want ErrTokenTooOld", err)
		}
		future := signEC(jwt.MapClaims{
			"sub": "u",
			"iss": "gortexa",
			"iat": now.Add(10 * time.Minute).Unix(),
			"exp": now.Add(time.Hour).Unix(),
		})
		if _, err := v.Verify(future); !errors.Is(err, auth.ErrFutureIssuedAt) {
			t.Fatalf("future iat err = %v, want ErrFutureIssuedAt", err)
		}
		fresh := signEC(jwt.MapClaims{
			"sub": "u",
			"iss": "gortexa",
			"iat": now.Unix(),
			"exp": now.Add(time.Hour).Unix(),
		})
		if _, err := v.Verify(fresh); err != nil {
			t.Fatalf("fresh token rejected: %v", err)
		}
	})
}

func TestNewVerifierWithInvalidMaxTokenAge(t *testing.T) {
	ec := mustEC(t, elliptic.P256())
	ks, err := auth.NewStaticKeySet(map[string]crypto.PublicKey{"k1": &ec.PublicKey})
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []time.Duration{0, -time.Minute} {
		if _, err := auth.NewVerifierWithOptions(secret, "gortexa", "", auth.WithMaxTokenAge(d)); err == nil {
			t.Fatalf("NewVerifierWithOptions(WithMaxTokenAge(%v)) = nil, want error", d)
		}
		if _, err := auth.NewKeySetVerifierWithOptions(ks, "gortexa", "", auth.WithMaxTokenAge(d)); err == nil {
			t.Fatalf("NewKeySetVerifierWithOptions(WithMaxTokenAge(%v)) = nil, want error", d)
		}
	}
}

func TestVerifyIATFailurePrecedenceAndSignatureCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v, err := auth.NewVerifierWithOptions(secret, "gortexa", "", auth.WithIssuedAt())
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		// Both expired (>60s past exp) and future iat (>60s ahead): expired wins.
		expAndFuture := signClaimsHS256(t, jwt.MapClaims{
			"sub": "u",
			"iss": "gortexa",
			"iat": now.Add(10 * time.Minute).Unix(),
			"exp": now.Add(-5 * time.Minute).Unix(),
		})
		if _, err := v.Verify(expAndFuture); !errors.Is(err, auth.ErrExpiredToken) {
			t.Fatalf("expired+future iat err = %v, want ErrExpiredToken", err)
		}

		// Forged signature with future iat must not attribute ErrFutureIssuedAt.
		future := signClaimsHS256(t, jwt.MapClaims{
			"sub": "u",
			"iss": "gortexa",
			"iat": now.Add(10 * time.Minute).Unix(),
			"exp": now.Add(time.Hour).Unix(),
		})
		if _, err := v.Verify(future + "tampered"); !apperr.Is(err, apperr.CatUnauthenticated) || errors.Is(err, auth.ErrFutureIssuedAt) {
			t.Fatalf("tampered future-iat err = %v, want generic Unauthenticated without ErrFutureIssuedAt", err)
		}
	})
}
