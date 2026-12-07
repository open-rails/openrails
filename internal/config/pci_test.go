package config

import (
	"strings"
	"testing"

	"github.com/open-rails/openrails/billing"
)

func TestValidatePCICompliance(t *testing.T) {
	for _, valid := range []billing.PCICompliance{"", billing.PCIComplianceSAQA, billing.PCIComplianceSAQD, " SAQ_A ", " SAQ_D "} {
		if err := ValidatePCICompliance(valid); err != nil {
			t.Errorf("ValidatePCICompliance(%q) = %v, want nil", valid, err)
		}
		cfg := billing.Config{PCICompliance: valid}
		if err := Validate(&cfg); err != nil {
			t.Errorf("Validate(PCICompliance=%q) = %v, want nil", valid, err)
		}
	}
	for _, invalid := range []billing.PCICompliance{"saq_b", "server", "browser", "true", "saq-d"} {
		if err := ValidatePCICompliance(invalid); err == nil {
			t.Errorf("ValidatePCICompliance(%q) = nil, want error", invalid)
		}
		cfg := billing.Config{PCICompliance: invalid}
		if err := Validate(&cfg); err == nil {
			t.Errorf("Validate(PCICompliance=%q) = nil, want error", invalid)
		}
	}
}

func TestDirectCardEnabled(t *testing.T) {
	if DirectCardEnabled(nil) {
		t.Fatal("nil config must disable direct card")
	}
	if DirectCardEnabled(&billing.Config{}) {
		t.Fatal("zero config must disable direct card")
	}
	if DirectCardEnabled(&billing.Config{PCICompliance: billing.PCIComplianceSAQA}) {
		t.Fatal("saq_a must disable direct card")
	}
	if DirectCardEnabled(&billing.Config{PCICompliance: "unknown"}) {
		t.Fatal("unknown value must fail closed")
	}
	if !DirectCardEnabled(&billing.Config{PCICompliance: billing.PCIComplianceSAQD}) {
		t.Fatal("saq_d must enable direct card")
	}
	if !DirectCardEnabled(&billing.Config{PCICompliance: " SAQ_D "}) {
		t.Fatal("normalized saq_d must enable direct card")
	}
}

func TestNormalizePSPDeclarationRefusesCardEntrySetting(t *testing.T) {
	_, err := NormalizePSPDeclaration("primary", billing.PSPConfig{
		Rail:      billing.RailNMI,
		AccountID: "gw-1",
		Settings:  map[string]any{"card_entry": "server"},
	})
	if err == nil {
		t.Fatal("expected card_entry setting to be refused")
	}
	if !strings.Contains(err.Error(), "card_entry") {
		t.Fatalf("error %q should name card_entry", err.Error())
	}
}

func TestParseMerchantDocumentRefusesRemovedCardEntryKey(t *testing.T) {
	_, _, err := ParseMerchantDocument([]byte("slug: acme\npsps:\n  nmi:\n    rail: nmi\n    gateway_id: gw-1\n    card_entry: server\n"))
	if err == nil {
		t.Fatal("expected removed psps.*.card_entry key to be refused")
	}
	if !strings.Contains(err.Error(), "pci_compliance: saq_d") {
		t.Fatalf("refusal %q does not point to pci_compliance: saq_d", err.Error())
	}
}
