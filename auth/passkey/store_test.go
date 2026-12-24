package passkey

import "testing"

func TestBinding(t *testing.T) {
	base := Binding{RPID: "example.org", Origin: "https://auth.example.org", Tenant: "north", Account: "a", Session: "session", Purpose: Login}
	key, err := base.digest()
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*Binding){
		func(b *Binding) { b.Origin = "https://auth.example.org.evil.invalid" },
		func(b *Binding) { b.Origin = "https://auth.example.org/" },
		func(b *Binding) { b.Origin = "https://a@auth.example.org" },
		func(b *Binding) { b.Origin = "http://auth.example.org" },
		func(b *Binding) { b.Origin = "https://auth.example.org#" },
		func(b *Binding) { b.Origin = "https://auth.example.org:" },
		func(b *Binding) { b.RPID = "org" },
		func(b *Binding) { b.RPID = "ample.org" },
		func(b *Binding) { b.Session = "" },
		func(b *Binding) { b.Account = " " },
		func(b *Binding) { b.Tenant = "" },
		func(b *Binding) { b.Purpose = StepUp },
		func(b *Binding) { b.Purpose = 99 },
		func(b *Binding) { b.Action = "transfer" },
	} {
		b := base
		change(&b)
		if _, err := b.digest(); err == nil {
			t.Fatal("invalid scope accepted")
		}
	}
	for _, change := range []func(*Binding){
		func(b *Binding) { b.Purpose = Register },
		func(b *Binding) { b.Purpose = StepUp; b.Action = "close" },
		func(b *Binding) { b.Account = "other" },
		func(b *Binding) { b.Origin = "https://example.org" },
		func(b *Binding) { b.Tenant = "nort"; b.Account = "ha" },
		func(b *Binding) { b.Session = "new" },
	} {
		b := base
		change(&b)
		if k, err := b.digest(); err != nil || k == key {
			t.Fatal("scope not bound")
		}
	}
}

func TestValidOriginDomain(t *testing.T) {
	for _, test := range []struct {
		rp, origin string
		want       bool
	}{
		{"example.org", "https://login.example.org", true},
		{"localhost", "http://localhost:8080", true},
		{"127.0.0.1", "https://127.0.0.1", false},
		{"192.0.2.1", "https://login.192.0.2.1", false},
		{"0.1", "https://127.0.0.1", false},
		{"::1", "https://[::1]", false},
		{"example.0x1", "https://example.0x1", false},
		{"example.0xg", "https://example.0xg", true},
		{"example.org", "https://123.example.org", true},
	} {
		if ValidOrigin(test.rp, test.origin) != test.want {
			t.Errorf("RP %q origin %q: want %t", test.rp, test.origin, test.want)
		}
	}
}
