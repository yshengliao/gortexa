// Package audit records signed HTTP operations without accepting request data.
package audit

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"time"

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

var errInvalid = errors.New("audit: invalid event or missing verified identity")

// Record logs a validated event. A nil error does not confirm delivery.
// Use Write when the caller must detect a failed or partial write.
// Record uses a dedicated logger without pre-bound user attributes. Only
// denials can be anonymous. Never pass a raw URL or credential as a target.
func Record(ctx context.Context, logger *slog.Logger, e Event) error {
	if logger == nil {
		return errInvalid
	}
	attrs, err := attributes(ctx, e)
	if err != nil {
		return err
	}
	logger.LogAttrs(ctx, slog.LevelInfo, "audit", attrs...)
	return nil
}

// Write emits one newline-terminated JSON event in a single call to dst.Write.
// Supply an initialised writer and serialise shared access. Write reports short writes
// and sink failures without disclosing sink details. It does not flush, retry or
// guarantee durable storage. A failed write may already have emitted bytes.
func Write(ctx context.Context, dst io.Writer, e Event) error {
	return write(ctx, dst, e, "")
}

// WriteScoped adds a role derived from the verified principal and a permission
// name from the application's authorisation policy. Never pass a request
// field as permission. Use Write for anonymous authentication denials.
func WriteScoped(ctx context.Context, dst io.Writer, e Event, permission string) error {
	if !identifier(permission) {
		return errInvalid
	}
	return write(ctx, dst, e, permission)
}

func write(ctx context.Context, dst io.Writer, e Event, permission string) error {
	if dst == nil {
		return errors.New("audit: nil writer")
	}
	attrs, err := attributes(ctx, e)
	if err != nil {
		return err
	}
	if permission != "" {
		p, ok := signature.FromContext(ctx)
		if !ok {
			return errInvalid
		}
		role := "tenant"
		if p.IsOperator() {
			role = "operator"
		}
		attrs = append(attrs, slog.String("role", role), slog.String("permission", permission))
	}
	r := slog.NewRecord(time.Now(), slog.LevelInfo, "audit", 0)
	r.AddAttrs(attrs...)
	return slog.NewJSONHandler(checkedWriter{dst}, nil).Handle(ctx, r)
}

// The JSON handler checks the writer error but discards the byte count.
type checkedWriter struct{ dst io.Writer }

func (w checkedWriter) Write(p []byte) (int, error) {
	n, err := w.dst.Write(p)
	if err != nil || n < 0 || n > len(p) {
		return n, errors.New("audit: write failed")
	}
	if n != len(p) {
		return n, io.ErrShortWrite
	}
	return n, nil
}

func attributes(ctx context.Context, e Event) ([]slog.Attr, error) {
	p, ok := signature.FromContext(ctx)
	if !identifier(e.Action) || e.TargetID != "" && !identifier(e.TargetID) ||
		(e.Outcome != Denied && (!ok || e.Outcome != Succeeded && e.Outcome != Failed)) {
		return nil, errInvalid
	}
	id, _ := requestid.From(ctx)
	var tid string
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		tid = sc.TraceID().String()
	}
	return []slog.Attr{
		slog.String("actor", p.Actor()), slog.String("tenant", p.Tenant),
		slog.String("action", e.Action), slog.String("target_id", e.TargetID),
		slog.String("outcome", string(e.Outcome)), slog.String("request_id", id), slog.String("trace_id", tid),
	}, nil
}
