// Package ceremony adapts go-webauthn to the single-use passkey store.
// It implements account-bound registration and authentication. The application
// owns enrolment, credential uniqueness, persistence and account recovery.
package ceremony

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/yshengliao/gortexa/auth/passkey"
)

// Verifier is configured for one RP and one exact origin.
type Verifier struct {
	rp         *webauthn.WebAuthn
	store      passkey.Store
	id, origin string
}

// New requires user verification for registration, login and step-up.
func New(id, name, origin string, store passkey.Store) (*Verifier, error) {
	if store == nil || !passkey.ValidOrigin(id, origin) {
		return nil, passkey.ErrInvalid
	}
	rp, err := webauthn.New(&webauthn.Config{RPID: id, RPDisplayName: name, RPOrigins: []string{origin}, AuthenticatorSelection: protocol.AuthenticatorSelection{UserVerification: protocol.VerificationRequired}})
	if err != nil {
		return nil, passkey.ErrInvalid
	}
	return &Verifier{rp, store, id, origin}, nil
}

// Challenge is the public response. Never log the handle or browser data.
type Challenge struct {
	Handle  string          `json:"handle"`
	Options json.RawMessage `json:"options"`
}

func (v *Verifier) valid(b passkey.Binding, u webauthn.User) bool {
	if b.RPID != v.id || b.Origin != v.origin || u == nil || b.Validate() != nil {
		return false
	}
	id := u.WebAuthnID()
	return len(id) > 0 && len(id) <= 64
}

func storeError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, passkey.ErrInvalid) {
		return passkey.ErrInvalid
	}
	return passkey.ErrUnavailable
}

// Begin uses the trusted subject and credentials from the application. Require
// independent proof of account ownership before enrolment. Bind registration
// to that authorisation and check it again when saving the new credential.
func (v *Verifier) Begin(ctx context.Context, b passkey.Binding, u webauthn.User) (Challenge, error) {
	if !v.valid(b, u) {
		return Challenge{}, passkey.ErrInvalid
	}
	var options any
	var data *webauthn.SessionData
	var err error
	if b.Purpose == passkey.Register {
		options, data, err = v.rp.BeginRegistration(u, webauthn.WithExclusions(webauthn.Credentials(u.WebAuthnCredentials()).CredentialDescriptors()))
	} else {
		if len(u.WebAuthnCredentials()) == 0 {
			return Challenge{}, passkey.ErrInvalid
		}
		options, data, err = v.rp.BeginLogin(u, webauthn.WithUserVerification(protocol.VerificationRequired))
	}
	if err != nil {
		return Challenge{}, passkey.ErrInvalid
	}
	raw, err := json.Marshal(options)
	if err != nil {
		return Challenge{}, passkey.ErrInvalid
	}
	state, err := json.Marshal(data)
	if err != nil {
		return Challenge{}, passkey.ErrInvalid
	}
	handle, err := v.store.Issue(ctx, b, state)
	if err != nil || handle == "" {
		return Challenge{}, storeError(ctx, err)
	}
	return Challenge{Handle: handle, Options: raw}, nil
}

// Finish consumes matching state before parsing. Bound the HTTP body before
// reading it. Pass the current credentials and reject a concurrent account
// change when committing the result. Persist the verified credential and
// activate or elevate the session atomically before granting access.
func (v *Verifier) Finish(ctx context.Context, b passkey.Binding, u webauthn.User, handle string, body []byte) (*webauthn.Credential, error) {
	if !v.valid(b, u) || handle == "" {
		return nil, passkey.ErrInvalid
	}
	raw, err := v.store.Take(ctx, b, handle)
	if err != nil {
		return nil, storeError(ctx, err)
	}
	var data webauthn.SessionData
	if len(body) == 0 || len(body) > 65536 || json.Unmarshal(raw, &data) != nil ||
		data.UserVerification != protocol.VerificationRequired || data.RelyingPartyID != v.id ||
		!bytes.Equal(data.UserID, u.WebAuthnID()) || data.Challenge == "" {
		return nil, passkey.ErrInvalid
	}
	var cred *webauthn.Credential
	if b.Purpose == passkey.Register {
		parsed, e := protocol.ParseCredentialCreationResponseBytes(body)
		if e != nil {
			return nil, passkey.ErrInvalid
		}
		cred, err = v.rp.CreateCredential(u, data, parsed)
	} else {
		parsed, e := protocol.ParseCredentialRequestResponseBytes(body)
		if e != nil {
			return nil, passkey.ErrInvalid
		}
		cred, err = v.rp.ValidateLogin(u, data, parsed)
	}
	if err != nil || cred == nil || !cred.Flags.UserVerified || cred.Authenticator.CloneWarning {
		return nil, passkey.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return cred, nil
}
