// Package spanattr bounds untrusted string attributes before they reach OTel.
package spanattr

import (
	"strings"
	"unicode/utf8"
)

// MaxRunes is the SDK's code point limit for a 4 KiB UTF-8 budget.
const MaxRunes = 4096 / utf8.UTFMax

// Compact detaches truncated values from their potentially much larger backing
// storage. SDK truncation alone may retain the entire JSON string until export.
func Compact(s string) string {
	if len(s) <= MaxRunes {
		return s
	}
	n := 0
	for i := range s {
		if n == MaxRunes {
			return strings.Clone(s[:i])
		}
		n++
	}
	return s
}
