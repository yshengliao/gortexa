package config_test

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yshengliao/gortexa/config"
)

func hash(t *testing.T, v any, opts ...config.HashOption) string {
	t.Helper()
	h, err := config.EffectiveHash(v, opts...)
	if err != nil || len(h) != 64 {
		t.Fatal("invalid fingerprint", err)
	}
	return h
}

func TestEffectiveHashLayering(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	build := func(yaml string, env ...string) *config.Config {
		t.Helper()
		if err := os.WriteFile(path, []byte(yaml), 0600); err != nil {
			t.Fatal(err)
		}
		c, err := config.BuildUnvalidated(config.WithConfigFile(path), config.WithEnviron(func() []string { return env }))
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	const source = "server: {addr: ':8100', read_timeout: 1s}"
	c := build(source)
	same := build("server:\n  read_timeout: 1000ms\n  addr: ':8100'\n", "GORTEXA_SERVER__ADDR=:8100")
	changed := build(source, "GORTEXA_SERVER__ADDR=:8001")
	if hash(t, c) != hash(t, same) || hash(t, c) == hash(t, changed) {
		t.Fatal("hash did not reflect effective settings")
	}
	if hash(t, c, config.ExcludePaths("Server.Addr")) != hash(t, changed, config.ExcludePaths("Server.Addr")) {
		t.Fatal("exclusion ignored")
	}
	if _, err := config.EffectiveHash(c, config.ExcludePaths("Server.Adrr")); err == nil {
		t.Fatal("misspelled path accepted")
	}
}

func TestHashCredentialsAndOrder(t *testing.T) {
	type app struct {
		Ports    map[string]int
		Value    float64
		Password config.Secret
		Token    string `credential:"true"`
		Start    time.Time
	}
	a := app{map[string]int{"a": 1, "b": 2}, 1.25, "private-one", "private-two", time.Unix(2, 0).UTC()}
	b := app{map[string]int{"b": 2, "a": 1}, 1.25, "other", "changed", a.Start.In(time.FixedZone("different", 3600))}
	if hash(t, a) != hash(t, &b) {
		t.Fatal("credential or source order changed hash")
	}
	opt := config.DigestCredentials(bytes.Repeat([]byte{7}, 32))
	if hash(t, a, opt) == hash(t, b, opt) {
		t.Fatal("ignored credential digest")
	}
	b.Password = a.Password
	if hash(t, a, opt) == hash(t, b, opt) {
		t.Fatal("tagged credential ignored")
	}
	b.Token = a.Token
	if hash(t, a, opt) != hash(t, b, opt) {
		t.Fatal("same configuration drifted")
	}
	fp, err := config.FingerprintOf(a, "candidate", []string{"PORT", "NAME", "PORT"}, opt)
	if err != nil || fp.Hash != hash(t, a, opt) || strings.Join(fp.Overrides, ",") != "NAME,PORT" {
		t.Fatal("metadata changed hash", err)
	}
	raw, _ := json.Marshal(fp)
	if strings.Contains(string(raw), "private") {
		t.Fatal("credential leaked")
	}
	if _, err := config.EffectiveHash(a, config.DigestCredentials([]byte("short"))); err == nil {
		t.Fatal("short key accepted")
	}
}
func TestHashInvalidValues(t *testing.T) {
	cycle := map[string]any{}
	cycle["self"] = cycle
	for _, v := range []any{cycle, math.Inf(1), map[int]int{1: 1}, string([]byte{255}), make(chan int), struct {
		S string `credential:"tru"`
	}{"private"}} {
		if _, err := config.EffectiveHash(v); err == nil || strings.Contains(err.Error(), "private") {
			t.Error("expected safe error")
		}
	}
}

func TestMapPathsDoNotMaskOtherKeys(t *testing.T) {
	c := map[string]any{"db.host": "one", "db": map[string]string{"host": "two"}}
	exclude := config.ExcludePaths("db.host")
	a := hash(t, c, exclude)
	c["db.host"] = "changed"
	if hash(t, c, exclude) == a {
		t.Fatal("nested exclusion masked dotted key")
	}
	c["db.host"] = "one"
	b := hash(t, c, config.ExcludePaths("db\\.host"))
	c["db.host"] = "other"
	if hash(t, c, config.ExcludePaths("db\\.host")) != b {
		t.Fatal("escaped exclusion failed")
	}
}
