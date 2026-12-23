package audit_test

import (
	"errors"
	"io"
	"testing"

	"github.com/yshengliao/gortexa/observability/audit"
)

type writeFunc func([]byte) (int, error)

func (f writeFunc) Write(p []byte) (int, error) { return f(p) }

func TestWriteFailures(t *testing.T) {
	event := audit.Event{Action: "authenticate", Outcome: audit.Denied}
	if err := audit.Write(t.Context(), nil, event); err == nil {
		t.Fatal("accepted nil writer")
	}
	for _, tc := range []struct {
		name  string
		short bool
		fail  bool
	}{
		{"short", true, false},
		{"short with error", true, true},
		{"full with error", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			dst := writeFunc(func(p []byte) (int, error) {
				calls++
				n := len(p)
				if tc.short {
					n--
				}
				if tc.fail {
					return n, errors.New("private sink details")
				}
				return n, nil
			})
			err := audit.Write(t.Context(), dst, event)
			if err == nil || calls != 1 {
				t.Fatalf("got %v after %d calls", err, calls)
			}
			if tc.fail && err.Error() != "audit: write failed" {
				t.Fatal("unexpected sink error message")
			}
			if !tc.fail && !errors.Is(err, io.ErrShortWrite) {
				t.Fatalf("expected short write, got %v", err)
			}
		})
	}
}

func TestWriteInvalidCount(t *testing.T) {
	for _, n := range []int{-1, 1 << 20} {
		dst := writeFunc(func([]byte) (int, error) { return n, nil })
		err := audit.Write(t.Context(), dst, audit.Event{Action: "login", Outcome: audit.Denied})
		if err == nil || errors.Is(err, io.ErrShortWrite) {
			t.Fatalf("invalid count %d: %v", n, err)
		}
	}
}

func TestWriteRejectsInvalidEventBeforeIO(t *testing.T) {
	dst := writeFunc(func([]byte) (int, error) {
		t.Fatal("invalid event reached writer")
		return 0, nil
	})
	for _, e := range []audit.Event{
		{Action: "login", Outcome: audit.Succeeded},
		{Action: "login", Outcome: audit.Failed},
		{Action: "login", Outcome: "unknown"},
		{Action: "invalid\ninput", Outcome: audit.Denied},
		{Action: "login", TargetID: "invalid\ninput", Outcome: audit.Denied},
	} {
		if err := audit.Write(t.Context(), dst, e); err == nil {
			t.Fatal("invalid event accepted")
		}
	}
}
