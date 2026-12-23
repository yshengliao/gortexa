package pghealth_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yshengliao/gortexa/health"
	"github.com/yshengliao/gortexa/storage/pghealth"
)

type session struct {
	recovery, readOnly bool
	err                error
}

func (s session) QueryRow(ctx context.Context, _ string, _ ...any) pgx.Row {
	if _, ok := ctx.Deadline(); !ok {
		panic("probe has no deadline")
	}
	return s
}

func (s session) Scan(dest ...any) error {
	*dest[0].(*bool), *dest[1].(*bool) = s.recovery, s.readOnly
	return s.err
}

func TestRoles(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		db                       session
		anyRole, writer, replica health.State
	}{
		{"writer", session{}, health.Healthy, health.Healthy, health.Unhealthy},
		{"read-only primary", session{readOnly: true}, health.Healthy, health.Unhealthy, health.Unhealthy},
		{"replica", session{recovery: true, readOnly: true}, health.Healthy, health.Unhealthy, health.Healthy},
		{"inconsistent", session{recovery: true}, health.Healthy, health.Unhealthy, health.Unhealthy},
		{"unavailable", session{err: errors.New("unavailable")}, health.Unhealthy, health.Unhealthy, health.Unhealthy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := pghealth.Options{Timeout: time.Second}
			probe, err := pghealth.ReadinessFrom(tc.db, opts)
			if err != nil || probe(t.Context()) != tc.anyRole {
				t.Fatalf("general check: %v", err)
			}
			replica, err := pghealth.ReplicaReadiness(tc.db, opts)
			if err != nil || replica(t.Context()) != tc.replica {
				t.Fatalf("replica check: %v", err)
			}
			opts.RequireWriter = true
			writer, err := pghealth.ReadinessFrom(tc.db, opts)
			if err != nil || writer(t.Context()) != tc.writer {
				t.Fatalf("writer check: %v", err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if probe(ctx) != health.Unhealthy {
				t.Fatal("cancelled probe succeeded")
			}
		})
	}
}

func TestAmbiguousProbe(t *testing.T) {
	opts := pghealth.Options{Timeout: time.Second}
	if _, err := pghealth.Readiness(nil, opts); err == nil {
		t.Fatal("accepted nil pool")
	}
	if _, err := pghealth.ReadinessFrom(nil, opts); err == nil {
		t.Fatal("accepted nil source")
	}
	opts.RequireWriter = true
	if _, err := pghealth.ReplicaReadiness(session{}, opts); err == nil {
		t.Fatal("accepted contradictory roles")
	}
	opts.Saturation = .8
	if _, err := pghealth.ReadinessFrom(session{}, opts); err == nil {
		t.Fatal("ignored saturation requirement")
	}
}
