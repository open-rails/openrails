package config

import (
	"fmt"
	"strings"

	"github.com/open-rails/openrails/billing"
)

// ValidatePCICompliance refuses any deployment PCI compliance level outside
// the empty default, saq_a, and saq_d.
func ValidatePCICompliance(level billing.PCICompliance) error {
	normalized := billing.PCICompliance(strings.ToLower(strings.TrimSpace(string(level))))
	switch normalized {
	case "", billing.PCIComplianceSAQA, billing.PCIComplianceSAQD:
		return nil
	default:
		return fmt.Errorf("pci_compliance %q is invalid: must be %q or %q", level, billing.PCIComplianceSAQA, billing.PCIComplianceSAQD)
	}
}

// DirectCardEnabled reports whether the deployment opts into SAQ D ephemeral
// direct-card pass-through. Nil or any value other than saq_d fails closed.
func DirectCardEnabled(cfg *billing.Config) bool {
	if cfg == nil {
		return false
	}
	return billing.PCICompliance(strings.ToLower(strings.TrimSpace(string(cfg.PCICompliance)))) == billing.PCIComplianceSAQD
}
