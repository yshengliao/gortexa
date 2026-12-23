package audit_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/yshengliao/gortexa/httpmw"
	"github.com/yshengliao/gortexa/httpmw/signature"
	"github.com/yshengliao/gortexa/observability/audit"
)

func TestVerifiedActorOnly(t *testing.T) {
	var buf, direct bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	p := signature.Principal{Tenant: "north", Operator: "ops"}
	key := bytes.Repeat([]byte("q"), 32)
	now := time.Unix(1700000000, 0)
	mw, err := signature.New(signature.Config{Keys: map[signature.Principal][]signature.Key{
		p: {{Secret: key}}, {Tenant: "north"}: {{Secret: bytes.Repeat([]byte("s"), 32)}},
	}, MaxBodyBytes: 128, MaxAge: time.Minute, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/secretpath", strings.NewReader("actor=impostor"))
	req.Header.Set("X-Request-ID", "req-25")
	req.Header.Set("Authorization", "Bearer credential")
	sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{1}, SpanID: trace.SpanID{2}})
	req = req.WithContext(trace.ContextWithSpanContext(t.Context(), sc))
	if err := signature.Sign(req, p, key, now, 128); err != nil {
		t.Fatal(err)
	}
	e := audit.Event{Action: "case.close", TargetID: "case-1", Outcome: audit.Succeeded}
	if audit.Record(req.Context(), logger, e) == nil || buf.Len() != 0 {
		t.Fatal("unsigned identity accepted")
	}
	h := httpmw.RequestID(mw(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if err := audit.Write(r.Context(), &direct, e); err != nil {
			t.Error(err)
		}
		if err := audit.Record(r.Context(), logger, e); err != nil {
			t.Error(err)
		}
	})))
	h.ServeHTTP(httptest.NewRecorder(), req)
	var got map[string]any
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 10 || got["time"] == nil || got["actor"] != "ops" || got["tenant"] != "north" || got["action"] != "case.close" || got["target_id"] != "case-1" || got["outcome"] != "succeeded" || got["request_id"] != "req-25" || got["trace_id"] != sc.TraceID().String() {
		t.Error(got)
	}
	var written map[string]any
	if err := json.Unmarshal(direct.Bytes(), &written); err != nil || !bytes.HasSuffix(direct.Bytes(), []byte("\n")) {
		t.Fatalf("expected a JSON line: %v", err)
	}
	if len(written) != len(got) || written["time"] == nil {
		t.Fatal("unexpected audit schema")
	}
	for k, v := range got {
		if k != "time" && written[k] != v {
			t.Errorf("mismatched field %q", k)
		}
	}
	for _, value := range []string{"impostor", "credential", "secretpath", string(key), req.Header.Get(signature.SignatureHeader)} {
		if strings.Contains(buf.String(), value) || strings.Contains(direct.String(), value) {
			t.Fatal("sensitive field logged")
		}
	}
	buf.Reset()
	if err := audit.Record(req.Context(), logger, audit.Event{Action: "authenticate", Outcome: audit.Denied}); err != nil || !strings.Contains(buf.String(), `"actor":""`) {
		t.Fatal("anonymous denial")
	}
	buf.Reset()
	if err := audit.Record(req.Context(), logger, audit.Event{Action: "body\nsecret", Outcome: audit.Denied}); err == nil || buf.Len() != 0 {
		t.Fatal("accepted arbitrary payload")
	}
}
