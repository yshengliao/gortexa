// Package httpmw provides middleware for net/http handlers.
package httpmw

import (
	"fmt"
	"net/http"

	"github.com/yshengliao/gortexa/internal/clientip"
)

// CIDRConfig separates clients allowed to connect from peers trusted to
// append the address they observed to X-Forwarded-For. Both lists require
// canonical IPv4 or IPv6 networks with non-zero prefix lengths.
type CIDRConfig struct {
	Allowed        []string
	TrustedProxies []string
}

// AllowCIDRs validates the policy at startup. Direct peers cannot assert a
// forwarded identity. A trusted peer must supply a usable chain ending at
// an allowed client when read right to left. This does not authenticate tokens.
func AllowCIDRs(cfg CIDRConfig) (func(http.Handler) http.Handler, error) {
	if len(cfg.Allowed) == 0 {
		return nil, fmt.Errorf("httpmw: at least one allowed CIDR is required")
	}
	allowed, err := clientip.ParseCIDRs("allowed", cfg.Allowed)
	if err != nil {
		return nil, fmt.Errorf("httpmw: %w", err)
	}
	proxies, err := clientip.Parse(cfg.TrustedProxies)
	if err != nil {
		return nil, fmt.Errorf("httpmw: %w", err)
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			addr, _ := proxies.Resolve(r)
			if !addr.IsValid() || !allowed.Contains(addr) {
				http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
		})
	}, nil
}
