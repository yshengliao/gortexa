package ceremony_test

import (
	"context"
	"errors"
	"testing"

	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/yshengliao/gortexa/auth/passkey"
	"github.com/yshengliao/gortexa/auth/passkey/ceremony"
)

type user string

func (u user) WebAuthnID() []byte { return []byte(u) }

func (u user) WebAuthnName() string { return "demo" }

func (u user) WebAuthnDisplayName() string { return "demo" }

func (u user) WebAuthnCredentials() []webauthn.Credential { return nil }

type tickets struct {
	saved   []byte
	failure error
}

func (s *tickets) Issue(_ context.Context, _ passkey.Binding, raw []byte) (string, error) {
	if s.failure != nil {
		return "", s.failure
	}
	s.saved = raw
	return "opaque", nil
}

func (s *tickets) Take(_ context.Context, _ passkey.Binding, _ string) ([]byte, error) {
	if s.failure != nil {
		return nil, s.failure
	}
	raw := s.saved
	s.saved = nil
	if raw == nil {
		return nil, passkey.ErrInvalid
	}
	return raw, nil
}

func TestBoundRegistration(t *testing.T) {
	ctx := t.Context()
	b := passkey.Binding{RPID: "example.org", Origin: "https://login.example.org", Session: "trusted-grant", Purpose: passkey.Register, Tenant: "north", Account: "alice"}
	s := new(tickets)
	for _, host := range []string{"127.0.0.1", "bad..example.org", "-bad.example.org"} {
		if _, err := ceremony.New(host, "demo", "https://"+host, s); err != passkey.ErrInvalid {
			t.Errorf("expected invalid RP %q", host)
		}
	}
	for _, bad := range []string{"https://wrong.example.net", "http://login.example.org", "https://login.example.org/", "https://127.0.0.1"} {
		if _, err := ceremony.New(b.RPID, "demo", bad, s); !errors.Is(err, passkey.ErrInvalid) {
			t.Fatal("invalid origin accepted")
		}
	}
	v, err := ceremony.New(b.RPID, "demo", b.Origin, s)
	if err != nil {
		t.Fatal(err)
	}
	u := user("opaque-user")
	for _, change := range []func(*passkey.Binding){
		func(x *passkey.Binding) { x.RPID = "login.example.org" },
		func(x *passkey.Binding) { x.Origin = "https://other.example.org" },
		func(x *passkey.Binding) { x.Purpose = passkey.Login },
		func(x *passkey.Binding) { x.Account = "" },
	} {
		wrong := b
		change(&wrong)
		if _, err := v.Begin(ctx, wrong, u); err != passkey.ErrInvalid || s.saved != nil {
			t.Fatal("invalid request issued a challenge")
		}
	}
	for _, raw := range [][]byte{nil, []byte("invalid-sensitive-body"), make([]byte, 65537)} {
		c, err := v.Begin(ctx, b, u)
		if err != nil || len(c.Options) == 0 || c.Handle != "opaque" || s.saved == nil {
			t.Fatal("challenge not issued", err)
		}
		if cred, err := v.Finish(ctx, b, u, c.Handle, raw); cred != nil || err != passkey.ErrInvalid || s.saved != nil {
			t.Fatal("incorrect error or unused ticket")
		}
	}
	s.failure = errors.New("sensitive-store-error")
	if _, err := v.Begin(ctx, b, u); err != passkey.ErrUnavailable {
		t.Fatal("unsafe store error")
	}
	if _, err := v.Finish(ctx, b, u, "opaque", nil); err != passkey.ErrUnavailable {
		t.Fatal("unsafe store error")
	}
}
