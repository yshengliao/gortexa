package config

import (
	"errors"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

// WithOTLP returns settings for both trace and metric gRPC exporters. Supply
// either an absolute URL with an explicit port, or a bare host and port.
// Keep OTLPInsecure explicit since it also controls the log exporter.
func (c ObservConfig) WithOTLP(endpoint, host, port string) (ObservConfig, error) {
	invalid := errors.New("config: expected a single OTLP gRPC host and port or matching HTTP(S) URL without a path")
	if endpoint != "" {
		scheme := "https"
		if c.OTLPInsecure {
			scheme = "http"
		}
		u, err := url.Parse(endpoint)
		if host != "" || port != "" || err != nil || u.User != nil || u.Opaque != "" || strings.ContainsAny(endpoint, "?#%") ||
			(u.Path != "" && u.Path != "/") || u.Scheme != scheme {
			return c, invalid
		}
		host, port = u.Hostname(), u.Port()
		if u.Host != net.JoinHostPort(host, port) {
			return c, invalid
		}
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 || !collectorHost(host) {
		return c, invalid
	}
	target := net.JoinHostPort(host, strconv.FormatUint(n, 10))
	c.TracingOTLP, c.MetricsOTLP = target, target
	return c, nil
}

func collectorHost(s string) bool {
	if addr, err := netip.ParseAddr(s); err == nil {
		return addr.Zone() == ""
	}
	if len(s) > 254 {
		return false
	}
	for _, label := range strings.Split(strings.TrimSuffix(s, "."), ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			valid := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-'
			if !valid {
				return false
			}
		}
	}
	return true
}
