// Package text has small helpers for the messages people read.
package text

import (
	"unicode"
	"unicode/utf8"
)

// Capitalize starts a message with a capital letter, as a sentence does.
func Capitalize(s string) string {
	r, size := utf8.DecodeRuneInString(s)
	if size == 0 {
		return s
	}

	return string(unicode.ToUpper(r)) + s[size:]
}
