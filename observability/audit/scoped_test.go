package audit_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/yshengliao/gortexa/httpmw/signature"
	"github.com/yshengliao/gortexa/observability/audit"
)

func TestScopedAudit(t *testing.T) {
	for _, tc := range []struct {
		operator, tenant, role string
		status                 int
	}{
		{"", "north", "tenant", 403}, {"verified", "south", "operator", 404}, {"verified", "north", "operator", 204},
	} {
		var buf bytes.Buffer
		calls := 0
		emit := func(ctx context.Context, status int) {
			calls++
			if status != tc.status {
				t.Fatal(status)
			}
			event := audit.Event{Action: "review", Outcome: audit.Denied}
			if status == 204 {
				event.Outcome = audit.Succeeded
			}
			if audit.WriteScoped(ctx, &buf, event, "order.review") != nil {
				t.Fatal("write")
			}
			if audit.WriteScoped(ctx, &buf, event, "untrusted\nvalue") == nil {
				t.Fatal("invalid permission")
			}
		}
		auth, err := signature.FromVerifier(func(*http.Request) (signature.Principal, error) {
			return signature.Principal{Tenant: "north", Operator: tc.operator}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		route := signature.OperatorOnlyWithDenial(func(*http.Request) string { return tc.tenant }, true, emit)
		req := httptest.NewRequest("GET", "/", nil)
		req.Header.Set(signature.OperatorHeader, "fake")
		w := httptest.NewRecorder()
		auth(route(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { emit(r.Context(), 204); w.WriteHeader(204) }))).ServeHTTP(w, req)
		var fields map[string]any
		if w.Code != tc.status || calls != 1 || json.Unmarshal(buf.Bytes(), &fields) != nil || fields["role"] != tc.role || fields["permission"] != "order.review" || fields["tenant"] != "north" || bytes.Contains(buf.Bytes(), []byte("fake")) {
			t.Fatal("bad scoped event")
		}
	}
	if audit.WriteScoped(t.Context(), &bytes.Buffer{}, audit.Event{Action: "authenticate", Outcome: audit.Denied}, "read") == nil {
		t.Fatal("accepted unverified role")
	}
}
