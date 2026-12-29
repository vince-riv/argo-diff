package config

import "strings"

// minPartialRedactLen is the shortest value RedactValue shows any characters of.
const minPartialRedactLen = 12

// RedactValue keeps the first 2 and last 1 characters of a secret, so an operator can tell which
// value is in use: "ABC_SOMETHING_XYZ" becomes "AB[REDACTED]Z". A shorter value is redacted whole,
// since three characters would be too much of it. Surrounding whitespace (eg: the newline that ends a
// PEM key) is ignored.
func RedactValue(value string) string {
	r := []rune(strings.TrimSpace(value))
	if len(r) < minPartialRedactLen {
		return "[REDACTED]"
	}
	return string(r[:2]) + "[REDACTED]" + string(r[len(r)-1:])
}
