package outbox

import (
	"strings"
	"testing"
)

func TestMapping(t *testing.T) {
	m := defaultMapping
	m.ID = "custom@seq@"
	m.Pending = "WAIT"
	q, err := compile("test", m)
	if err != nil || !strings.Contains(q.claim, `"custom@seq@"`) || strings.Contains(q.claim, "WAIT") {
		t.Fatal(q, err)
	}
	for _, bad := range []func(*Mapping){
		func(m *Mapping) { m.ID = m.Sequence },
		func(m *Mapping) { m.Payload = "" },
		func(m *Mapping) { m.EventType = "event" },
		func(m *Mapping) { m.AggregateType = "entity" },
		func(m *Mapping) { m.Delivered = m.Pending },
		func(m *Mapping) { m.Parked = "\x00" },
		func(m *Mapping) { m.Version = strings.Repeat("x", 64) },
	} {
		x := m
		bad(&x)
		if _, err := compile("test", x); err == nil {
			t.Fatal("accepted ambiguous mapping", x)
		}
	}
}
