package messages

import (
	"errors"
	"fmt"
	"strings"

	"golang.org/x/text/language"
)

const (
	defaultLocale  = "en"
	maxLocaleBytes = 35
)

var errInvalidLocale = errors.New("invalid BCP-47 language tag")

// parseLocale validates and canonicalizes a BCP-47 language tag (for example
// "en", "es", "ja", or "pt-BR"). Empty or whitespace-only input returns "", nil.
func parseLocale(raw string) (string, error) {
	if strings.ContainsAny(raw, "\r\n\x00") {
		return "", fmt.Errorf("%w: %q", errInvalidLocale, raw)
	}
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if len(s) > maxLocaleBytes {
		return "", fmt.Errorf("%w: %q", errInvalidLocale, raw)
	}
	for i := range len(s) {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return "", fmt.Errorf("%w: %q", errInvalidLocale, raw)
		}
	}
	tag, err := language.Parse(s)
	if err != nil || tag == language.Und {
		return "", fmt.Errorf("%w: %q", errInvalidLocale, raw)
	}
	canonical := tag.String()
	if canonical == "" || canonical == "und" || len(canonical) > maxLocaleBytes {
		return "", fmt.Errorf("%w: %q", errInvalidLocale, raw)
	}
	return canonical, nil
}

// resolveLocale returns the first valid non-empty canonical BCP-47 tag among
// candidates, falling back to "en".
func resolveLocale(candidates ...string) string {
	for _, c := range candidates {
		if tag, err := parseLocale(c); err == nil && tag != "" {
			return tag
		}
	}
	return defaultLocale
}
