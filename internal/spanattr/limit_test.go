package spanattr

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestCompact(t *testing.T) {
	for _, s := range []string{"x", "字", "𐍈"} {
		prefix := strings.Repeat(s, MaxRunes)
		if got := Compact(prefix + "tail"); got != prefix || !utf8.ValidString(got) || len(got) > 4096 {
			t.Fatalf("bad truncation for %s: %d bytes", s, len(got))
		}
		if Compact(s) != s {
			t.Fatal("changed short attribute")
		}
	}
}
