package httpmw_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yshengliao/gortexa/httpmw"
)

func TestAllowCIDRs(t *testing.T) {
	for _, bad := range [][]string{nil, {"bad"}, {"192.0.2.1/24"}, {"0.0.0.0/0"}, {"::ffff:192.0.2.1/128"}} {
		if _, err := httpmw.AllowCIDRs(httpmw.CIDRConfig{Allowed: bad}); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if _, err := httpmw.AllowCIDRs(httpmw.CIDRConfig{Allowed: []string{"192.0.2.0/24"}, TrustedProxies: []string{"bad"}}); err == nil {
		t.Fatal("invalid proxy")
	}
	allow, err := httpmw.AllowCIDRs(httpmw.CIDRConfig{
		Allowed:        []string{"192.0.2.0/24", "2001:db8::5/128", "10.0.0.0/24"},
		TrustedProxies: []string{"10.0.0.0/24"},
	})
	if err != nil {
		t.Fatal(err)
	}
	const proxy = "10.0.0.1:80"
	for _, tc := range []struct {
		peer, xff string
		want      int
	}{
		{"192.0.2.1:80", "", 204},
		{"[::ffff:192.0.2.1]:80", "", 204},
		{"[2001:db8::6]:80", "", 403},
		{"198.51.100.1:80", "192.0.2.1", 403},
		{"bad", "192.0.2.1", 403},
		{proxy, "192.0.2.1, 198.51.100.1, 10.0.0.2", 403},
		{proxy, "192.0.2.1|2001:db8::5, 10.0.0.2", 204},
		{proxy, "192.0.2.1|198.51.100.1", 403},
		{proxy, "", 403},
		{proxy, "10.0.0.3", 403},
		{proxy, "192.0.2.1, unknown", 403},
		{proxy, "192.0.2.1" + strings.Repeat(",10.0.0.2", 32), 403},
		{proxy, strings.Repeat(" ", 4096) + "192.0.2.1", 403},
	} {
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = tc.peer
		if tc.xff != "" {
			req.Header["X-Forwarded-For"] = strings.Split(tc.xff, "|")
		}
		w := httptest.NewRecorder()
		allow(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.RemoteAddr != tc.peer {
				t.Error("peer changed")
			}
			w.WriteHeader(204)
		})).ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Errorf("peer %q xff %.60q: got %d want %d", tc.peer, tc.xff, w.Code, tc.want)
		}
	}
}
