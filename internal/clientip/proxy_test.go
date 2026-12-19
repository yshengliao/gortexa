package clientip

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestProxyChain(t *testing.T) {
	proxies, err := Parse([]string{"10.0.0.0/24", "2001:db8:1::/64"})
	if err != nil {
		t.Fatal(err)
	}
	const direct = "10.0.0.1:9000"
	for _, tc := range []struct {
		name, remote string
		lines        []string
		want         string
	}{
		{"direct", "192.0.2.1:443", []string{"198.51.100.1"}, "192.0.2.1"},
		{"missing", direct, nil, "10.0.0.1"},
		{"client prefix", direct, []string{"192.0.2.1, 198.51.100.1, 10.0.0.2"}, "198.51.100.1"},
		{"multiple lines", direct, []string{"192.0.2.1", "::ffff:198.51.100.2, 10.0.0.2"}, "198.51.100.2"},
		{"ipv6", "[2001:db8:1::2]:443", []string{"2001:db8:2::3"}, "2001:db8:2::3"},
		{"all trusted", direct, []string{"10.0.0.3,10.0.0.2"}, "10.0.0.1"},
		{"invalid hop", direct, []string{"192.0.2.1,unknown,10.0.0.2"}, "10.0.0.1"},
		{"zone", direct, []string{"fe80::1%eth0"}, "10.0.0.1"},
		{"too many", direct, []string{"192.0.2.1" + strings.Repeat(",10.0.0.2", 32)}, "10.0.0.1"},
		{"oversized", direct, []string{strings.Repeat(" ", 4096) + "192.0.2.1"}, "10.0.0.1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = tc.remote
			for _, line := range tc.lines {
				r.Header.Add("X-Forwarded-For", line)
			}
			proxies.Wrap(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				if got := Host(r); got != tc.want || r.RemoteAddr != tc.remote {
					t.Errorf("host %q, peer %q; want %q, %q", got, r.RemoteAddr, tc.want, tc.remote)
				}
			})).ServeHTTP(httptest.NewRecorder(), r)
			if Forwarded(r.Context()) != "" {
				t.Error("mutated original request")
			}
		})
	}
}

func TestNoTrustByDefault(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "10.0.0.1:9000"
	r.Header.Set("X-Forwarded-For", "192.0.2.1")
	Proxies(nil).Wrap(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if Host(r) != "10.0.0.1" {
			t.Fatal("trusted unsolicited XFF")
		}
	})).ServeHTTP(httptest.NewRecorder(), r)
}
