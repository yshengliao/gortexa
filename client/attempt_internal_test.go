package client

import (
	"testing"
	"testing/synctest"
	"time"
)

func TestOutboundProbeGeneration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := new(attemptBreaker)
		cfg := AttemptConfig{FailureThreshold: 1, Cooldown: time.Minute}
		old, _ := b.begin(cfg)
		current, _ := b.begin(cfg)
		b.finish(cfg, current, failed)
		time.Sleep(cfg.Cooldown)
		probe, ok := b.begin(cfg)
		if !ok {
			t.Fatal("probe rejected")
		}
		b.finish(cfg, old, healthy)
		if _, ok := b.begin(cfg); ok {
			t.Fatal("stale result released probe")
		}
		b.finish(cfg, probe, healthy)
		b.finish(cfg, old, failed)
		if _, ok := b.begin(cfg); !ok {
			t.Fatal("stale failure opened circuit")
		}
	})
}
