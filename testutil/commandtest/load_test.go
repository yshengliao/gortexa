package commandtest_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yshengliao/gortexa/client"
	"github.com/yshengliao/gortexa/httpmw/idempotency"
	"github.com/yshengliao/gortexa/httpmw/signature"
	"github.com/yshengliao/gortexa/testutil/commandtest"
)

func TestProviderFaults(t *testing.T) {
	var p commandtest.Provider
	server := httptest.NewServer(&p)
	defer server.Close()
	adapter, err := client.NewSingleAttemptClient(client.AttemptConfig{Timeout: 500 * time.Millisecond, MaxResponseBytes: 64,
		Classify: func(code int, _ http.Header, b []byte) client.Outcome {
			if code == 200 && string(b) == "confirmed" {
				return client.Confirmed
			}
			return client.Unknown
		}})
	if err != nil {
		t.Fatal(err)
	}
	var lost client.AttemptResult
	for i, f := range []commandtest.Fault{commandtest.Healthy, commandtest.FailBeforeCommit, commandtest.DropAfterCommit, commandtest.Timeout, commandtest.Healthy} {
		p.Set(f)
		req, err := http.NewRequestWithContext(t.Context(), "POST", server.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Idempotency-Key", "synthetic")
		result, err := adapter.Do(req)
		calls := p.Calls()
		if len(calls) != i+1 || calls[i].Fault != f || calls[i].Key != "synthetic" || calls[i].Committed != (f == commandtest.Healthy || f == commandtest.DropAfterCommit) {
			t.Fatal(calls)
		}
		switch f {
		case commandtest.Healthy:
			if err != nil || result.Outcome != client.Confirmed {
				t.Fatal(result, err)
			}
		case commandtest.FailBeforeCommit:
			if result.StatusCode != 503 {
				t.Fatal(result)
			}
		default:
			if err == nil || result.Outcome != client.Unknown {
				t.Fatal(result, err)
			}
			if f == commandtest.DropAfterCommit {
				lost = result
			}
		}
	}
	if lost.Outcome != client.Unknown {
		t.Fatal("recovery changed an earlier unknown")
	}
}

func TestLoadPhases(t *testing.T) {
	var p commandtest.Provider
	phase := commandtest.Phase{Signers: []commandtest.Signer{{Principal: signature.Principal{Tenant: "a"}, Secret: bytes.Repeat([]byte("z"), 32)}}, Path: "/submit", Body: []byte("{}"), Count: 20, Concurrency: 4}
	for _, tc := range []struct {
		name string
		f    commandtest.Fault
		code int
	}{{"start", commandtest.Healthy, 200}, {"outage", commandtest.FailBeforeCommit, 503}, {"recovery", commandtest.Healthy, 200}} {
		p.Set(tc.f)
		phase.Name, phase.WantStatus = tc.name, tc.code
		r, err := phase.Run(t.Context(), &p)
		if err != nil || r.Name != tc.name || r.Requests != 20 || r.P50 > r.P95 || r.P95 > r.P99 {
			t.Fatal(r, err)
		}
	}
	if len(p.Calls()) != 60 {
		t.Fatal("lost calls")
	}
}

func TestReplayMix(t *testing.T) {
	a := commandtest.Signer{Principal: signature.Principal{Tenant: "first"}, Secret: bytes.Repeat([]byte("x"), 32)}
	b := commandtest.Signer{Principal: signature.Principal{Tenant: "second"}, Secret: bytes.Repeat([]byte("y"), 32)}
	for _, tc := range []struct {
		name                          string
		signers                       []commandtest.Signer
		count, percent, first, second int
	}{
		{"equal", []commandtest.Signer{a, b}, 100, 50, 25, 25},
		{"weighted", []commandtest.Signer{a, b, a}, 23, 40, 6, 3},
		{"all", []commandtest.Signer{a, b}, 9, 100, 5, 4},
		{"none", []commandtest.Signer{a, b}, 9, 0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			seen := make(map[string]bool)
			replays := make(map[string]int)
			h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				key := r.Header.Get("Idempotency-Key")
				tenant := r.Header.Get(signature.TenantHeader)
				mu.Lock()
				defer mu.Unlock()
				if seen[key] {
					w.Header().Set(idempotency.ReplayHeader, "true")
					replays[tenant]++
				}
				seen[key] = true
				_, _ = w.Write([]byte(tenant))
			})
			phase := commandtest.Phase{Name: tc.name, Signers: tc.signers, Path: "/commands", Count: tc.count, Concurrency: 8, ReplayPercent: tc.percent}
			report, err := phase.Run(t.Context(), h)
			if err != nil || len(seen) != tc.count || report.Replays != tc.first+tc.second || replays["first"] != tc.first || replays["second"] != tc.second {
				t.Fatalf("report=%+v replays=%v error=%v", report, replays, err)
			}
		})
	}
}

func TestCompareReplay(t *testing.T) {
	response := func(code int, body, content string, replay bool) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		if replay {
			w.Header().Set(idempotency.ReplayHeader, "true")
		}
		w.Header().Set("Content-Type", content)
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
		return w
	}
	a := response(201, "one", "text/plain", false)
	for _, b := range []*httptest.ResponseRecorder{
		response(200, "one", "text/plain", true), response(201, "two", "text/plain", true),
		response(201, "one", "text/html", true), response(201, "one", "text/plain", false),
	} {
		if commandtest.CompareReplay(a, b) == nil {
			t.Error("mismatch missed")
		}
	}
}

func TestRecoveryBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := commandtest.AwaitRecovery(ctx, time.Millisecond*100, func(context.Context) (bool, error) { return false, nil }); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	})
}
