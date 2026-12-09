package config

import (
	"fmt"
	"net/netip"
	"strings"
)

// NormalizeOutboundIPs trims, validates, canonicalizes, and deduplicates
// deployment outbound IP addresses and CIDRs. Each entry must parse as either
// an IP address (netip.ParseAddr, without a zone) or a CIDR prefix
// (netip.ParsePrefix), and must not be an unspecified/all-zeros address or /0
// range (0.0.0.0, ::, 0.0.0.0/0, ::/0).
func NormalizeOutboundIPs(entries []string) ([]string, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	seen := make(map[string]bool, len(entries))
	out := make([]string, 0, len(entries))
	for i, raw := range entries {
		norm, err := normalizeOutboundIPEntry(raw)
		if err != nil {
			return nil, fmt.Errorf("outbound_ips[%d]: %w", i, err)
		}
		if seen[norm] {
			continue
		}
		seen[norm] = true
		out = append(out, norm)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// ValidateOutboundIPs refuses any invalid, empty, unspecified, or /0 entry in
// outbound_ips.
func ValidateOutboundIPs(entries []string) error {
	_, err := NormalizeOutboundIPs(entries)
	return err
}

// SanitizeOutboundIPs returns the valid, canonicalized, deduplicated entries
// from entries, dropping any malformed entry defensively for public output.
func SanitizeOutboundIPs(entries []string) []string {
	if len(entries) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(entries))
	out := make([]string, 0, len(entries))
	for _, raw := range entries {
		norm, err := normalizeOutboundIPEntry(raw)
		if err != nil || seen[norm] {
			continue
		}
		seen[norm] = true
		out = append(out, norm)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func normalizeOutboundIPEntry(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("IP address or CIDR must not be empty")
	}
	if strings.Contains(s, "/") {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return "", fmt.Errorf("invalid CIDR %q (expected an IP address or CIDR such as \"203.0.113.10\" or \"203.0.113.0/24\")", raw)
		}
		if p.Addr().Is4In6() && p.Bits() >= 96 {
			p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
		}
		if p.Bits() == 0 {
			return "", fmt.Errorf("CIDR %q matches every address (/0 is not allowed)", raw)
		}
		masked := p.Masked()
		if p.Addr().IsUnspecified() || masked.Addr().IsUnspecified() {
			return "", fmt.Errorf("CIDR %q must not be an unspecified or all-zeros address range", raw)
		}
		return masked.String(), nil
	}
	addr, err := netip.ParseAddr(s)
	if err != nil || addr.Zone() != "" {
		return "", fmt.Errorf("invalid IP address %q (expected an IP address or CIDR such as \"203.0.113.10\" or \"203.0.113.0/24\")", raw)
	}
	addr = addr.Unmap()
	if addr.IsUnspecified() {
		return "", fmt.Errorf("IP address %q must not be an unspecified address (0.0.0.0 or ::)", raw)
	}
	return addr.String(), nil
}
