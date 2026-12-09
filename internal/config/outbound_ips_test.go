package config

import (
	"slices"
	"testing"

	"github.com/open-rails/openrails/billing"
)

func TestNormalizeAndValidateOutboundIPs(t *testing.T) {
	t.Run("empty returns nil", func(t *testing.T) {
		got, err := NormalizeOutboundIPs(nil)
		if err != nil || got != nil {
			t.Fatalf("NormalizeOutboundIPs(nil) = (%v, %v), want (nil, nil)", got, err)
		}
		got, err = NormalizeOutboundIPs([]string{})
		if err != nil || got != nil {
			t.Fatalf("NormalizeOutboundIPs([]) = (%v, %v), want (nil, nil)", got, err)
		}
	})

	t.Run("trims canonicalizes and deduplicates preserving order", func(t *testing.T) {
		in := []string{
			" 203.0.113.10 ",
			"198.51.100.42/24",
			"::ffff:198.51.100.9/120",
			"::ffff:203.0.113.0/120",
			"2001:0db8:0000::0001",
			"203.0.113.10",
			"::ffff:203.0.113.10",
			"198.51.100.0/24",
			"2001:db8::/32",
		}
		got, err := NormalizeOutboundIPs(in)
		if err != nil {
			t.Fatalf("NormalizeOutboundIPs failed: %v", err)
		}
		want := []string{"203.0.113.10", "198.51.100.0/24", "203.0.113.0/24", "2001:db8::1", "2001:db8::/32"}
		if !slices.Equal(got, want) {
			t.Fatalf("NormalizeOutboundIPs = %v, want %v", got, want)
		}
		if err := Validate(&billing.Config{OutboundIPs: in}); err != nil {
			t.Fatalf("Validate rejected valid outbound_ips: %v", err)
		}
	})

	t.Run("rejects invalid empty unspecified and /0 entries", func(t *testing.T) {
		badCases := []string{
			"",
			"   ",
			"example.com",
			"203.0.113.999",
			"203.0.113.10/33",
			"fe80::1%eth0",
			"0.0.0.0",
			"::",
			"::ffff:0.0.0.0",
			"0.0.0.0/0",
			"::/0",
			"203.0.113.10/0",
			"0.0.0.0/32",
			"0.0.0.0/8",
			"::/128",
			"::ffff:0.0.0.0/128",
			"::ffff:0.0.0.0/96",
			"::ffff:0.0.0.0/104",
			"::ffff:203.0.113.10/96",
		}
		for _, bad := range badCases {
			if _, err := NormalizeOutboundIPs([]string{bad}); err == nil {
				t.Errorf("NormalizeOutboundIPs(%q) = nil, want error", bad)
			}
			if err := ValidateOutboundIPs([]string{bad}); err == nil {
				t.Errorf("ValidateOutboundIPs(%q) = nil, want error", bad)
			}
			if err := Validate(&billing.Config{OutboundIPs: []string{bad}}); err == nil {
				t.Errorf("Validate(OutboundIPs=%q) = nil, want error", bad)
			}
		}
	})

	t.Run("SanitizeOutboundIPs keeps only valid canonical entries", func(t *testing.T) {
		got := SanitizeOutboundIPs([]string{"0.0.0.0/0", " 203.0.113.10 ", "bad", "::", "198.51.100.9/24", "203.0.113.10"})
		want := []string{"203.0.113.10", "198.51.100.0/24"}
		if !slices.Equal(got, want) {
			t.Fatalf("SanitizeOutboundIPs = %v, want %v", got, want)
		}
		if got := SanitizeOutboundIPs([]string{"0.0.0.0", "::/0"}); got != nil {
			t.Fatalf("SanitizeOutboundIPs(all invalid) = %v, want nil", got)
		}
	})
}
