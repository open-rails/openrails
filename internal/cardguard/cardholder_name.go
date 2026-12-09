package cardguard

import "strings"

// CanonicalCardholderName keeps a full cardholder name canonical, preferring
// the full name and otherwise composing the legacy parts. Only outer whitespace
// is trimmed; Unicode, punctuation, case, invoice, and internal spacing remain
// the caller's source of truth.
func CanonicalCardholderName(nameOnCard, firstName, lastName string) string {
	if full := strings.TrimSpace(nameOnCard); full != "" {
		return full
	}
	parts := make([]string, 0, 2)
	if first := strings.TrimSpace(firstName); first != "" {
		parts = append(parts, first)
	}
	if last := strings.TrimSpace(lastName); last != "" {
		parts = append(parts, last)
	}
	return strings.Join(parts, " ")
}

// CardholderNameParts projects a full cardholder name into the legacy provider
// first_name and last_name fields. An explicit full name wins; its first token
// becomes first_name and the remaining text becomes last_name. A mononym
// remains first-name-only rather than inventing a surname.
func CardholderNameParts(nameOnCard, firstName, lastName string) (string, string) {
	if strings.TrimSpace(nameOnCard) == "" {
		return strings.TrimSpace(firstName), strings.TrimSpace(lastName)
	}
	parts := strings.Fields(nameOnCard)
	if len(parts) == 0 {
		return "", ""
	}
	if len(parts) == 1 {
		return parts[0], ""
	}
	return parts[0], strings.Join(parts[1:], " ")
}
