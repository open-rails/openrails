package normalize

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

func Trim(value string) string {
	return strings.TrimSpace(value)
}

func Lower(value string) string {
	return strings.ToLower(Trim(value))
}

func FirstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := Trim(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func OptionalString(value string) *string {
	if trimmed := Trim(value); trimmed != "" {
		return &trimmed
	}
	return nil
}

func FromPtr(value *string) string {
	if value == nil {
		return ""
	}
	return Trim(*value)
}

// Strings converts a slice between string types; nil stays nil.
func Strings[To, From ~string](in []From) []To {
	if in == nil {
		return nil
	}
	out := make([]To, len(in))
	for i, v := range in {
		out[i] = To(v)
	}
	return out
}

// ContainsControlChar reports whether s contains any Unicode control character.
func ContainsControlChar(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// TruncateUTF8Bytes truncates s to at most maxBytes bytes on a valid UTF-8 rune
// boundary.
func TruncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	n := 0
	for i := range s {
		if i > maxBytes {
			break
		}
		n = i
	}
	for n > 0 && !utf8.ValidString(s[:n]) {
		n--
	}
	return s[:n]
}

// CleanText scrubs invalid UTF-8 sequences and Unicode control characters,
// trims surrounding whitespace, and truncates s to at most maxBytes UTF-8 bytes.
func CleanText(s string, maxBytes int) string {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "")
	}
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	return strings.TrimSpace(TruncateUTF8Bytes(s, maxBytes))
}
