package config

import "testing"

func TestRedactValue(t *testing.T) {
	for in, want := range map[string]string{
		"ABC_SOMETHING_XYZ":              "AB[REDACTED]Z",
		"ABC_SOMETHING_XYZ\n":            "AB[REDACTED]Z",
		"123456789012":                   "12[REDACTED]2",
		"12345678901":                    "[REDACTED]", // too short to show any of it
		"abc":                            "[REDACTED]",
		"":                               "[REDACTED]",
		"\u00e9\u00e8-multi-byte-\u00ea": "\u00e9\u00e8[REDACTED]\u00ea",
	} {
		if got := RedactValue(in); got != want {
			t.Errorf("RedactValue(%q) = %q, want %q", in, got, want)
		}
	}
}
