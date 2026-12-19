// Package clientip resolves rate-limit identities without changing transport peers.
package clientip

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

type Proxies []netip.Prefix

func Parse(values []string) (Proxies, error) {
	var proxies Proxies
	for i, value := range values {
		prefix, err := netip.ParsePrefix(strings.TrimSpace(value))
		if err != nil || prefix.Bits() == 0 || prefix.Addr().Is4In6() || prefix != prefix.Masked() {
			return nil, fmt.Errorf("server.trusted_proxies[%d] must be a canonical IPv4 or IPv6 CIDR with non-zero prefix length", i)
		}
		proxies = append(proxies, prefix)
	}
	return proxies, nil
}

func (p Proxies) contains(addr netip.Addr) bool {
	for _, prefix := range p {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

type forwardedKey struct{}

func Forwarded(ctx context.Context) string {
	ip, _ := ctx.Value(forwardedKey{}).(string)
	return ip
}

// Host supplies the rate-limit metadata on the private bufconn hop.
func Host(r *http.Request) string {
	if ip := Forwarded(r.Context()); ip != "" {
		return ip
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

func (p Proxies) Wrap(next http.Handler) http.Handler {
	if len(p) == 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ip := p.resolve(r); ip.IsValid() {
			r = r.WithContext(context.WithValue(r.Context(), forwardedKey{}, ip.String()))
		}
		next.ServeHTTP(w, r)
	})
}

// Only a trusted hop may attest to its immediate predecessor. Stop at the
// first untrusted address, ignoring any client-supplied prefix to its left.
func (p Proxies) resolve(r *http.Request) netip.Addr {
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil || !p.contains(peer.Addr().Unmap()) {
		return netip.Addr{}
	}
	lines := r.Header.Values("X-Forwarded-For")
	const maxHops = 32
	const maxBytes = 4096
	if len(lines) > maxHops {
		return netip.Addr{}
	}
	size := 0
	for _, line := range lines {
		size += len(line)
		if size > maxBytes {
			return netip.Addr{}
		}
	}
	hops := 0
	for i := len(lines) - 1; i >= 0; i-- {
		line := lines[i]
		for {
			hops++
			at := strings.LastIndexByte(line, ',')
			ip, err := netip.ParseAddr(strings.Trim(line[at+1:], " \t"))
			if hops > maxHops || err != nil || ip.Zone() != "" {
				return netip.Addr{}
			}
			ip = ip.Unmap()
			if !p.contains(ip) {
				return ip
			}
			if at < 0 {
				break
			}
			line = line[:at]
		}
	}
	return netip.Addr{}
}
