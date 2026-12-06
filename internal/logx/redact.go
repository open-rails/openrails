package logx

import (
	"regexp"
	"strings"
)

// RedactedPlaceholder replaces a redacted credential value.
const RedactedPlaceholder = "REDACTED"

var (
	// secretQueryValueRe matches `?name=value` / `&name=value` pairs whose name
	// is credential-bearing, in arbitrary text (error strings, log messages)
	// where the URL is not separable and cannot be parsed.
	secretQueryValueRe = regexp.MustCompile(`(?i)([?&][a-z0-9_.\-\[\]]*(?:api[-_]?key|access[-_]?token|auth|password|passwd|secret|token|signature)[a-z0-9_.\-\[\]]*=)[^&\s"'` + "`" + `]*`)
	// A card number: 13 to 19 digits, optionally grouped by spaces or dashes.
	panPattern = regexp.MustCompile(`\b\d(?:[ -]?\d){12,18}\b`)
	// A credential named by its key, in a query string, header, JSON or
	// key=value text.
	namedSecret = regexp.MustCompile(`(?i)("?\b(?:authorization|api[_-]?key|security[_-]?key|secret[_-]?key|client[_-]?secret|secret|password|passwd|private[_-]?key|card[_-]?number|ccnumber|cvv2?|cvc|access[_-]?token|refresh[_-]?token|token)\b"?\s*[:=]\s*"?)[^"&,\s}]+`)
	// A credential recognizable by its own shape: a key (secretKey), a
	// bearer or basic credential, or a URL's userinfo.
	shapedSecret = regexp.MustCompile(secretKey + `|(?i:\b(?:bearer|basic)\s+[0-9A-Za-z._~+/=-]+)|://[^/\s:@]+:[^/\s@]+@`)
	secretKeyRe  = regexp.MustCompile(secretKey)
)

// secretKey is a Stripe secret or restricted key, a Basis Theory API key, a
// webhook signing secret, a payment page secret, a customer session secret, or
// a Vault service/batch token.
const secretKey = `\b(?:(?:sk|rk)_(?:live|test)_[0-9A-Za-z_]+|key_(?:prod|test)_[0-9A-Za-z_-]+|whsec_[0-9A-Za-z_+/=-]+|pus_[0-9A-Za-z_-]+|csess_[0-9A-Za-z_-]+|hv[sb]\.[0-9A-Za-z_-]+)`

// ContainsSecretKey reports whether s holds a key Redact redacts by its shape.
func ContainsSecretKey(s string) bool { return secretKeyRe.MatchString(s) }

// RedactSecrets scrubs credential-bearing query parameters out of arbitrary
// text. Use it on anything derived from an upstream error before logging it or
// returning it to a caller.
func RedactSecrets(s string) string {
	return secretQueryValueRe.ReplaceAllString(s, "${1}"+RedactedPlaceholder)
}

// Redact is s without card numbers or credentials, credential-bearing query
// parameters (RedactSecrets) included.
func Redact(s string) string {
	s = panPattern.ReplaceAllStringFunc(s, func(m string) string {
		if luhn(m) {
			return "[card]"
		}
		return m
	})
	s = shapedSecret.ReplaceAllStringFunc(s, func(m string) string {
		if strings.HasPrefix(m, "://") {
			return "://[redacted]@"
		}
		return "[redacted]"
	})
	return namedSecret.ReplaceAllString(RedactSecrets(s), "${1}[redacted]")
}

func luhn(s string) bool {
	sum, n := 0, 0
	for i := len(s) - 1; i >= 0; i-- {
		c := s[i]
		if c < '0' || c > '9' {
			continue
		}
		d := int(c - '0')
		if n%2 == 1 {
			if d *= 2; d > 9 {
				d -= 9
			}
		}
		sum += d
		n++
	}
	return n >= 13 && sum%10 == 0
}
