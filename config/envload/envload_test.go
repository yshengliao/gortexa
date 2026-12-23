package envload_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/yshengliao/gortexa/config"
	"github.com/yshengliao/gortexa/config/envload"
)

type appConfig struct {
	DB struct {
		Host string `env:"Host" required:"true"`
		Port uint16 `env:"PORT" required:"true"`
	} `env:"DB"`
	Timeout time.Duration `env:"TIMEOUT" default:"250ms"`
	Token   config.Secret `env:"TOKEN" credential:"true"`
}

func split(s string) ([]string, error) {
	host, port, err := net.SplitHostPort(s)
	return []string{host, port}, err
}
func load(c *appConfig, m map[string]string) (envload.Report, error) {
	return envload.Load(c, envload.WithLookup(func(k string) (string, bool) { v, ok := m[k]; return v, ok }),
		envload.WithPrefix("Team_"), envload.WithSeparator("_"),
		envload.WithAlias("Team_TOKEN", "PlatformToken"),
		envload.WithSplitAlias("Endpoint", []string{"Team_DB_Host", "Team_DB_PORT"}, split))
}
func TestExactSources(t *testing.T) {
	var c appConfig
	const secret = "synthetic-private-value"
	report, err := load(&c, map[string]string{"Endpoint": "[::1]:5432", "PlatformToken": secret, "TEAM_DB_HOST": "ignored", "TIMEOUT": "1m"})
	if err != nil || c.DB.Host != "::1" || c.DB.Port != 5432 || c.Timeout != 250*time.Millisecond || c.Token.Reveal() != secret {
		t.Fatal("wrong configuration", err)
	}
	if !reflect.DeepEqual(report.Overrides(), []string{"Endpoint", "PlatformToken"}) {
		t.Fatal(report)
	}
	if len(report.Sources) != 4 || report.Sources[0].Field != "DB.Host" || report.Sources[0].Tier != envload.Alias || report.Sources[2].Tier != envload.Default {
		t.Fatal(report)
	}
	b, _ := json.Marshal([]any{report, c})
	if strings.Contains(fmt.Sprintf("%+v %#v %s", report, c, b), secret) {
		t.Fatal("credential leaked")
	}
	report, err = load(&c, map[string]string{"Team_DB_Host": "canonical", "Team_DB_PORT": "42", "Endpoint": "malformed", "Team_TOKEN": "direct", "PlatformToken": "fallback"})
	if err != nil || c.DB.Host != "canonical" || c.DB.Port != 42 || c.Token.Reveal() != "direct" || report.Sources[0].Tier != envload.Canonical {
		t.Fatal("canonical precedence", err)
	}
}
func TestAtomicErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		m      map[string]string
		target any
		key    string
	}{
		{"missing", nil, new(*envload.MissingError), "Team_DB_Host"},
		{"malformed", map[string]string{"Endpoint": "sensitive"}, new(*envload.ParseError), "Endpoint"},
		{"overflow", map[string]string{"Endpoint": "sensitive:70000"}, new(*envload.ParseError), "Endpoint"},
		{"partial", map[string]string{"Team_DB_Host": "sensitive", "Endpoint": "a:1"}, new(*envload.GroupError), "Team_DB_PORT"},
		{"empty", map[string]string{"Team_DB_Host": "", "Team_DB_PORT": "12", "Endpoint": "a:1"}, new(*envload.MissingError), "Team_DB_Host"},
		{"late-error", map[string]string{"Endpoint": "ok:1", "Team_TIMEOUT": "sensitive"}, new(*envload.ParseError), "Team_TIMEOUT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var c appConfig
			c.DB.Host = "preserve"
			before := c
			report, err := load(&c, tc.m)
			if !errors.As(err, tc.target) || !strings.Contains(err.Error(), tc.key) || strings.Contains(fmt.Sprintf("%#v %v", err, err), "sensitive") || c != before || len(report.Sources) != 0 {
				t.Fatalf("unexpected result: %v", err)
			}
		})
	}
}
func TestEmptyAsUnset(t *testing.T) {
	var dst struct {
		Host  string        `env:"HOST"`
		Other string        `env:"OTHER"`
		Port  uint16        `env:"PORT" default:"5432"`
		Token config.Secret `env:"TOKEN"`
	}
	values := map[string]string{"APP_HOST": "", "APP_OTHER": "", "APP_PORT": "", "Legacy": "backup"}
	opts := []envload.Option{
		envload.WithPrefix("APP_"),
		envload.WithLookup(func(k string) (string, bool) { v, ok := values[k]; return v, ok }),
		envload.WithAlias("APP_HOST", "Legacy"),
		envload.WithEmptyAsUnset("APP_HOST", "APP_PORT"),
	}
	report, err := envload.Load(&dst, opts...)
	if err != nil || dst.Host != "backup" || dst.Port != 5432 || dst.Other != "" ||
		!reflect.DeepEqual(report.Overrides(), []string{"APP_OTHER", "Legacy"}) {
		t.Fatal(report, err)
	}
	values["APP_HOST"] = " "
	if _, err := envload.Load(&dst, opts...); err != nil || dst.Host != " " {
		t.Fatal("whitespace must not fall back", err)
	}
	for _, key := range []string{"HOST", "APP_TOKEN", "Legacy"} {
		if _, err := envload.Load(&dst, append(opts, envload.WithEmptyAsUnset(key))...); err == nil {
			t.Fatalf("accepted invalid or credential key %q", key)
		}
	}
	var groupErr *envload.GroupError
	if _, err := envload.Load(&dst, append(opts, envload.WithGroup("APP_HOST", "APP_PORT"))...); !errors.As(err, &groupErr) {
		t.Fatal("accepted mixed sources", err)
	}
}

func TestEmptyPrefixAndGroups(t *testing.T) {
	type pair struct {
		X int `env:"X" default:"1"`
		Y int `env:"Y" default:"2"`
	}
	var c pair
	t.Setenv("X", "3")
	t.Setenv("ALT_Y", "4")
	_, err := envload.Load(&c, envload.WithPrefix(""), envload.WithAlias("Y", "ALT_Y"), envload.WithGroup("X", "Y"), envload.WithLookup(func(k string) (string, bool) {
		return map[string]string{"X": "3", "ALT_Y": "4"}[k], k == "X" || k == "ALT_Y"
	}))
	var mismatch *envload.GroupError
	if !errors.As(err, &mismatch) || c != (pair{}) {
		t.Fatal("mixed tiers accepted")
	}
	t.Setenv("Y", "4")
	if _, err := envload.Load(&c, envload.WithPrefix(""), envload.WithGroup("X", "Y")); err != nil || c != (pair{3, 4}) {
		t.Fatal(c, err)
	}
	var unsafe struct {
		Token string `env:"X" credential:"true"`
	}
	if _, err := envload.Load(&unsafe); err == nil {
		t.Fatal("unmasked credential accepted")
	}
}
