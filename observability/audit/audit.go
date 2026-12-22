// Package audit records signed HTTP operations without accepting request data.
package audit

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"go.opentelemetry.io/otel/trace"

	"github.com/yshengliao/gortexa/httpmw/signature"
	"github.com/yshengliao/gortexa/internal/requestid"
)

type Outcome string

const (
	Succeeded Outcome = "succeeded"
	Denied    Outcome = "denied"
	Failed    Outcome = "failed"
)

// Event accepts a stable action name and a non-sensitive target identifier.
// The identity is always taken from the verified request context.
type Event struct {
	Action, TargetID string
	Outcome          Outcome
}

func identifier(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	for _, c := range s {
		valid := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("._-:", c)
		if !valid {
			return false
		}
	}
	return true
}

// Record uses a dedicated logger without pre-bound user attributes. Only
// denials can be anonymous. Never pass a raw URL or credential as a target.
func Record(ctx context.Context, logger *slog.Logger, e Event) error {
	p, ok := signature.FromContext(ctx)
	if logger == nil || !identifier(e.Action) || e.TargetID != "" && !identifier(e.TargetID) ||
		(e.Outcome != Denied && (!ok || e.Outcome != Succeeded && e.Outcome != Failed)) {
		return errors.New("audit: invalid event or missing verified identity")
	}
	id, _ := requestid.From(ctx)
	var tid string
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		tid = sc.TraceID().String()
	}
	logger.LogAttrs(ctx, slog.LevelInfo, "audit",
		slog.String("actor", p.Actor()), slog.String("tenant", p.Tenant),
		slog.String("action", e.Action), slog.String("target_id", e.TargetID),
		slog.String("outcome", string(e.Outcome)), slog.String("request_id", id), slog.String("trace_id", tid))
	return nil
}
