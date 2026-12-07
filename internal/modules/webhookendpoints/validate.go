package webhookendpoints

import (
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

const (
	minURLLen         = 8
	maxURLLen         = 2048
	maxDescriptionLen = 500
	maxEventTypes     = 64
)

var validHostEventTypes = func() map[string]struct{} {
	all := billing.HostEventTypes()
	out := make(map[string]struct{}, len(all))
	for _, et := range all {
		out[string(et)] = struct{}{}
	}
	return out
}()

func invalidWebhook(param, msg string) error {
	return apperr.New(http.StatusBadRequest, billing.CodeWebhookInvalid, msg).WithParam(param)
}

// ValidateURL checks an outbound webhook destination URL against length bounds,
// scheme and loopback rules (https everywhere; http permitted only on loopback
// hosts for local development), embedded credentials, fragments, IPv6 zone IDs,
// non-canonical numeric IPv4 encodings, and config.EndpointPolicy SSRF rules.
// The returned URL always has a lowercase scheme prefix.
func ValidateURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	n := utf8.RuneCountInString(trimmed)
	if n < minURLLen || n > maxURLLen {
		return "", invalidWebhook("url", fmt.Sprintf("url must be between %d and %d characters", minURLLen, maxURLLen))
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", invalidWebhook("url", "url is not a valid URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", invalidWebhook("url", "url must use http or https")
	}
	// Normalize scheme prefix to lowercase while preserving path/query verbatim.
	normalized := scheme + trimmed[len(u.Scheme):]

	host := u.Hostname()
	if u.Host == "" || host == "" {
		return "", invalidWebhook("url", "url must include a host")
	}
	if u.User != nil {
		return "", invalidWebhook("url", "url must not contain embedded credentials")
	}
	if u.Fragment != "" || strings.Contains(trimmed, "#") {
		return "", invalidWebhook("url", "url must not contain a fragment")
	}
	// Reject IPv6 zone identifiers (e.g. [fe80::1%25eth0]).
	if strings.Contains(host, "%") {
		return "", invalidWebhook("url", "url destination address is not allowed")
	}

	// Reject non-canonical numeric IPv4 encodings (hex, octal, integer,
	// shorthand dotted forms such as 127.1, and trailing-dot IP literals).
	if isNumericHost(host) {
		if strings.HasSuffix(host, ".") {
			return "", invalidWebhook("url", "url destination address is not allowed")
		}
		addr, parseErr := netip.ParseAddr(host)
		if parseErr != nil || !addr.Is4() {
			return "", invalidWebhook("url", "url destination address is not allowed")
		}
	}

	addr, isIP := parseCanonicalAddr(host)
	if isIP && addr.Zone() != "" {
		return "", invalidWebhook("url", "url destination address is not allowed")
	}

	if err := config.EndpointPolicy.ValidateURL(normalized); err != nil {
		return "", invalidWebhook("url", "url destination address is not allowed")
	}

	lowerHost := strings.TrimSuffix(strings.ToLower(host), ".")
	loopback := lowerHost == "localhost" || strings.HasSuffix(lowerHost, ".localhost") || (isIP && addr.Unmap().IsLoopback())
	if scheme == "http" && !loopback {
		return "", invalidWebhook("url", "url must use https (http is allowed only on loopback hosts)")
	}
	return normalized, nil
}

func parseCanonicalAddr(host string) (netip.Addr, bool) {
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false
	}
	return addr, true
}

// isNumericHost reports whether every dot-separated label of host (ignoring a
// single trailing dot) is a decimal, octal, or hexadecimal integer literal —
// the shapes POSIX inet_aton / getaddrinfo can interpret as an IPv4 address.
func isNumericHost(host string) bool {
	trimmed := strings.TrimSuffix(host, ".")
	if trimmed == "" {
		return false
	}
	labels := strings.Split(trimmed, ".")
	for _, label := range labels {
		if !isNumericLabel(label) {
			return false
		}
	}
	return true
}

func isNumericLabel(s string) bool {
	if s == "" {
		return false
	}
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		if len(s) < 3 {
			return false
		}
		for i := 2; i < len(s); i++ {
			c := s[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				return false
			}
		}
		return true
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// ValidateDescription normalizes an optional description. On create, an empty
// or blank value becomes nil. On update, nil means unchanged and an empty or
// blank value clears the description to nil.
func ValidateDescription(raw *string, isUpdate bool) (value *string, set bool, err error) {
	if raw == nil {
		return nil, false, nil
	}
	trimmed := strings.TrimSpace(*raw)
	if trimmed == "" {
		return nil, isUpdate, nil
	}
	if utf8.RuneCountInString(trimmed) > maxDescriptionLen {
		return nil, false, invalidWebhook("description", fmt.Sprintf("description must be at most %d characters", maxDescriptionLen))
	}
	return &trimmed, true, nil
}

// ValidateEventTypes validates, deduplicates, and sorts subscribed event types.
// Either ["*"] or 1..64 known billing.HostEventTypes() entries are accepted.
func ValidateEventTypes(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, invalidWebhook("event_types", "event_types must contain at least one event type")
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		et := strings.TrimSpace(item)
		if et == "" {
			return nil, invalidWebhook("event_types", "event_types must not contain empty values")
		}
		out = append(out, et)
	}
	slices.Sort(out)
	out = slices.Compact(out)
	if len(out) > maxEventTypes {
		return nil, invalidWebhook("event_types", fmt.Sprintf("event_types may contain at most %d entries", maxEventTypes))
	}
	if slices.Contains(out, "*") {
		if len(out) > 1 {
			return nil, invalidWebhook("event_types", "'*' cannot be combined with specific event types")
		}
		return out, nil
	}
	for _, et := range out {
		if _, ok := validHostEventTypes[et]; !ok {
			return nil, invalidWebhook("event_types", fmt.Sprintf("unknown event type %q", et))
		}
	}
	return out, nil
}

// ValidateStatus checks an endpoint status value.
func ValidateStatus(status billing.WebhookEndpointStatus) error {
	switch status {
	case billing.WebhookEndpointStatusEnabled, billing.WebhookEndpointStatusDisabled:
		return nil
	default:
		return invalidWebhook("status", "status must be enabled or disabled")
	}
}

// ValidateGracePeriod resolves the rotation grace period in seconds.
func ValidateGracePeriod(raw *int) (int, error) {
	if raw == nil {
		return billing.DefaultWebhookSecretGracePeriodSeconds, nil
	}
	if *raw < 0 || *raw > billing.MaxWebhookSecretGracePeriodSeconds {
		return 0, invalidWebhook("grace_period_seconds", fmt.Sprintf("grace_period_seconds must be between 0 and %d", billing.MaxWebhookSecretGracePeriodSeconds))
	}
	return *raw, nil
}
