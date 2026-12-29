// Package text makes texts from outside the engine fit for the database.
package text

import (
	"strings"
	"unicode/utf8"
)

const mark = " [cut]"

// Storable replaces what a Postgres text cannot hold: a NUL, and bytes that are not UTF-8.
func Storable(s string) string {
	return strings.ReplaceAll(strings.ToValidUTF8(s, "\uFFFD"), "\x00", "\uFFFD")
}

// Cut returns at most the first most bytes of a text, and says so if there were more. Let
// the text pass the filter for secrets before, which would not find half of a value.
func Cut(s string, most int) string {
	if len(s) <= most {
		return s
	}
	for most > 0 && !utf8.RuneStart(s[most]) {
		most--
	}
	return s[:most] + mark
}
