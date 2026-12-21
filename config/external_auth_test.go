package config_test

import (
	"testing"

	"github.com/yshengliao/gortexa/config"
)

func TestExternalAuthValidation(t *testing.T) {
	env := func(values ...string) config.Option {
		return config.WithEnviron(func() []string { return values })
	}
	cfg, err := config.BuildForExternalAuth(env("GORTEXA_AUTH__ISSUER=", "GORTEXA_SERVER__MAX_HEADER_BYTES=32768"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.MaxHeaderBytes != 32768 || cfg.Validate() == nil {
		t.Fatal("expected header limit and unchanged JWT validation")
	}
	for _, value := range []string{
		"SERVER__ADDR=", "SERVER__TRUSTED_PROXIES=0.0.0.0/0",
		"SERVER__MAX_HEADER_BYTES=-1", "AUTH__MAX_TOKEN_AGE=-1s",
		"AUTH__AUDIENCEE=other", "AUTH__JWT_SECRET=short",
		"CACHE__TLS__SERVER_NAME=redis.example",
	} {
		if _, err := config.BuildForExternalAuth(env("GORTEXA_" + value)); err == nil {
			t.Errorf("accepted invalid %s", value)
		}
	}
}
