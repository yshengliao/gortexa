package config_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/yshengliao/gortexa/config"
)

func TestCollectorPair(t *testing.T) {
	base := config.ObservConfig{ServiceName: "test", LogsOTLP: "logs:4317", TracingOTLP: "old:4317"}
	for _, tc := range []struct {
		url, host, port, want string
		local                 bool
	}{
		{"https://otel:4317/", "", "", "otel:4317", false},
		{"http://[::1]:4317", "", "", "[::1]:4317", true},
		{"", "::1", "4317", "[::1]:4317", false},
		{"", "collector.default", "4317", "collector.default:4317", false},
		{"", "", "", "", false}, {"", "host", "", "", false}, {"", "", "4317", "", false},
		{"", "bad/host", "123", "", false}, {"", "host", "65536", "", false},
		{"https://otel:4317", "other", "123", "", false},
		{"http://otel:4317", "", "", "", false}, {"https://otel:4317", "", "", "", true},
		{"https://otel:4317/v1/traces", "", "", "", false}, {"https://otel:4317/%2f", "", "", "", false},
		{"https://value@host:4317", "", "", "", false}, {"https://host:4317?a=value", "", "", "", false},
		{"https://otel:4317#value", "", "", "", false}, {"https://otel:0", "", "", "", false},
	} {
		base.OTLPInsecure = tc.local
		got, err := base.WithOTLP(tc.url, tc.host, tc.port)
		if tc.want == "" {
			if err == nil || !reflect.DeepEqual(got, base) || strings.Contains(err.Error(), "value") {
				t.Errorf("unsafe rejection for %q %q %q", tc.url, tc.host, tc.port)
			}
		} else if err != nil || got.MetricsOTLP != tc.want || got.TracingOTLP != tc.want || got.LogsOTLP != base.LogsOTLP || got.OTLPInsecure != tc.local {
			t.Errorf("%+v %v", got, err)
		}
	}
}
