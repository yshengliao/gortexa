package mcp

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	_ "github.com/yshengliao/gortexa/gen/resource/v1" // register the resource descriptors

	apperr "github.com/yshengliao/gortexa/apperr"
)

func benchBridge(b *testing.B) *Bridge {
	b.Helper()
	svcs, err := ServiceDescriptors("resource.v1.ResourceService")
	if err != nil {
		b.Fatal(err)
	}
	br, err := NewBridge(nil, svcs, apperr.Default)
	if err != nil {
		b.Fatal(err)
	}
	return br
}

// tools/list now returns the cached, pre-downgraded slice (O(1)).
func BenchmarkToolsListMemoized(b *testing.B) {
	br := benchBridge(b)
	req := rpcRequest{JSONRPC: "2.0", ID: json.RawMessage("1"), Method: "tools/list"}
	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	b.ReportAllocs()
	for b.Loop() {
		_ = br.dispatch(r, req)
	}
}

var sinkMCPTool MCPTool

// The per-tool downgrade work that memoization eliminates from the tools/list path.
func BenchmarkDowngradeMCP(b *testing.B) {
	br := benchBridge(b)
	ir := br.tools[br.order[0]]
	b.ReportAllocs()
	for b.Loop() {
		sinkMCPTool = DowngradeMCP(ir)
	}
	_ = sinkMCPTool
}

// BenchmarkBridgeHandlePost drives a full tools/list request through the HTTP
// handler (Handler → servePost → handlePost), exercising the request-body
// io.ReadAll path that Go 1.26 makes ~2x faster / ~half the allocations.
// We pad the body to ~512KB to meaningfully stress io.ReadAll's allocation
// behavior on unknown-size readers.
func BenchmarkBridgeHandlePost(b *testing.B) {
	br := benchBridge(b)
	h := br.Handler()
	padding := bytes.Repeat([]byte(" "), 512*1024)
	body := append([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":[`), padding...)
	body = append(body, []byte(`]}`)...)
	b.ReportAllocs()
	for b.Loop() {
		r := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			b.Fatalf("status %d", w.Code)
		}
	}
}

// Include request parsing, negotiation and response serialisation. Network
// scheduling is deliberately outside the measured handler cost.
func BenchmarkMCPPost(b *testing.B) {
	const ping = `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	const list = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	for _, tc := range []struct{ name, body, accept, media string }{
		{"Ping", ping, "application/json", "application/json"},
		{"List", list, "application/json", "application/json"},
		{"WeightedSSE", list, "application/json;q=0.5, text/event-stream;q=1", "text/event-stream"},
		{"Batch", "[" + ping + "," + list + "]", "*/*", "application/json"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			h := benchBridge(b).Handler()
			body := []byte(tc.body)
			b.ReportAllocs()
			for b.Loop() {
				r := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("Accept", tc.accept)
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				if w.Code != http.StatusOK || w.Header().Get("Content-Type") != tc.media || !bytes.Contains(w.Body.Bytes(), []byte(`"result"`)) {
					b.Fatalf("invalid response: %d", w.Code)
				}
			}
		})
	}
}
