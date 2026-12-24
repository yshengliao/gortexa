// Package pgmapping renders framework-owned SQL templates with quoted identifiers.
package pgmapping

import (
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

// Columns accepts a table already validated and quoted by the store constructor.
// The keys are fixed placeholders. Replacements are never expanded recursively.
func Columns(table string, fields map[string]string) (*strings.Replacer, error) {
	pairs := []string{"@table@", table}
	seen := make(map[string]bool, len(fields))
	for placeholder, name := range fields {
		if seen[name] || !Valid(name) || len(name) > 63 {
			return nil, errors.New("missing, invalid or duplicate column")
		}
		seen[name] = true
		pairs = append(pairs, "@"+placeholder+"@", pgx.Identifier{name}.Sanitize())
	}
	return strings.NewReplacer(pairs...), nil
}

// Valid reports whether a required PostgreSQL text value can be bound.
func Valid(s string) bool {
	return strings.TrimSpace(s) != "" && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}
