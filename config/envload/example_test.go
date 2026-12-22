package envload_test

import (
	"fmt"
	"net"

	"github.com/yshengliao/gortexa/config"
	"github.com/yshengliao/gortexa/config/envload"
)

func ExampleLoad() {
	var app struct {
		Host  string        `env:"HOST" required:"true"`
		Port  uint16        `env:"PORT" required:"true"`
		Token config.Secret `env:"TOKEN" credential:"true"`
	}
	// In a service, omit WithLookup to read from the process environment.
	lookup := func(k string) (string, bool) {
		return "localhost:5432", k == "DatabaseAddress"
	}
	report, err := envload.Load(&app, envload.WithPrefix("PAY_"), envload.WithLookup(lookup),
		envload.WithSplitAlias("DatabaseAddress", []string{"PAY_HOST", "PAY_PORT"}, func(s string) ([]string, error) {
			host, port, err := net.SplitHostPort(s)
			return []string{host, port}, err
		}))
	if err != nil {
		panic(err)
	}
	fp, err := config.FingerprintOf(app, "staging", report.Overrides())
	if err != nil {
		panic(err)
	}
	fmt.Println(fp.Label, fp.Overrides, len(fp.Hash))
	// Output: staging [DatabaseAddress] 64
}
