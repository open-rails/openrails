package billing

import (
	"reflect"
	"strings"
	"testing"
)

// A zero setting takes its default; a set one stays, and a bucket set to 0
// stays unlimited.
func TestWithDefaults(t *testing.T) {
	want := DefaultConfig()
	if got := (Config{}).WithDefaults(); !reflect.DeepEqual(got, want) {
		t.Fatalf("zero config: %+v, want %+v", got, want)
	}
	got := Config{
		Database:      DatabaseConfig{Schema: " Shop "},
		RateLimits:    RateLimitsConfig{Payment: &RateLimit{}, Webhook: &RateLimit{RequestsPerMinute: 5}},
		Vault:         VaultConfig{KVMount: "secret"},
		PCICompliance: " SAQ_D ",
		OutboundIPs:   []string{"203.0.113.10"},
	}.WithDefaults()
	if len(got.OutboundIPs) != 1 || got.OutboundIPs[0] != "203.0.113.10" {
		t.Errorf("outbound_ips: %v", got.OutboundIPs)
	}
	if got.Database.Schema != "shop" {
		t.Errorf("database: %+v", got.Database)
	}
	if got.PCICompliance != PCIComplianceSAQD {
		t.Errorf("pci_compliance: %q, want %q", got.PCICompliance, PCIComplianceSAQD)
	}
	if want.PCICompliance != PCIComplianceSAQA {
		t.Errorf("default pci_compliance: %q, want %q", want.PCICompliance, PCIComplianceSAQA)
	}
	if got.RateLimits.Payment.RequestsPerMinute != 0 || got.RateLimits.Webhook.RequestsPerMinute != 5 || got.RateLimits.Purchase.RequestsPerMinute != 10 {
		t.Errorf("rate limits: payment %+v, webhook %+v, purchase %+v", got.RateLimits.Payment, got.RateLimits.Webhook, got.RateLimits.Purchase)
	}
	if got.Vault != (VaultConfig{KVMount: "secret", ScopePrefix: "openrails", TransitMount: "transit"}) {
		t.Errorf("vault %+v", got.Vault)
	}
}

// Retired configuration key `currencies` fails loudly with an explicit refusal
// pointing to `pricing_units`.
func TestParseMerchantConfigurationYAMLRefusesRetiredCurrenciesKey(t *testing.T) {
	_, err := ParseMerchantConfigurationYAML([]byte("currencies:\n  - code: CREDITS\n    name: Credits\n    scale: 2\n"))
	if err == nil {
		t.Fatal("expected retired currencies key to be refused")
	}
	if !strings.Contains(err.Error(), "pricing_units") {
		t.Fatalf("refusal %q does not point to pricing_units", err.Error())
	}
}
