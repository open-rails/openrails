package bootstrap

import (
	"context"
	"fmt"
	"maps"
	"strings"

	"github.com/goccy/go-yaml"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/merchantbootstrap"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
)

// DumpMerchantConfig reads a merchant's configuration from Vault, through
// directory, and returns it in the push-merchant-config YAML shape.
// Credentials (PSP and custodian secrets, alert webhook URLs)
// are never exported, so alert webhooks are omitted; a redacted dump
// re-applies without a placeholder standing in for a real value. With a
// manifest as the configuration, the manifest is the dump.
func DumpMerchantConfig(ctx context.Context, cfg *billing.Config, directory *merchants.Service, slug string) (*BillingConfig, error) {
	if directory == nil {
		return nil, fmt.Errorf("dump-merchant-config requires the merchant configuration")
	}
	slug = strings.ToLower(strings.TrimSpace(slug))
	if slug == "" {
		return nil, fmt.Errorf("merchant slug is required")
	}
	if config.MerchantConfigKVMount(cfg) == "" {
		return nil, fmt.Errorf("merchant configuration is read from the manifest; the manifest is the dump")
	}
	selected, err := directory.GetBySlug(ctx, slug)
	if err != nil {
		return nil, fmt.Errorf("lookup merchant %q: %w", slug, err)
	}
	set, err := directory.Config().Get(ctx, selected.ID)
	if err != nil {
		return nil, err
	}
	return &BillingConfig{Version: merchantbootstrap.BootstrapManifestVersion, Merchants: map[string]MerchantConfig{
		selected.Slug: {MerchantDocument: dumpDeclaration(set, selected.Slug)},
	}}, nil
}

// dumpDeclaration is a configuration as its manifest declares it: its
// documents, without credentials.
func dumpDeclaration(set merchantdocs.Set, slug string) billing.MerchantDocument {
	doc := set.Merchant.Value
	out := billing.MerchantDocument{DisplayName: doc.DisplayName, MerchantSettings: doc.MerchantSettings}
	if out.DisplayName == "" {
		out.DisplayName = slug
	}
	if set.HasMessages {
		messages := set.Messages.Value
		out.Messages = &messages
	}
	for _, key := range set.CustodianKeys() {
		c := set.Custodians[key].Value
		if out.CardVaults == nil {
			out.CardVaults = map[string]billing.CardVaultDeclaration{}
		}
		out.CardVaults[key] = billing.CardVaultDeclaration{Kind: billing.CardVaultKind(c.Kind), Environment: billing.Environment(c.Environment), AccountID: c.AccountID, Archived: c.Archived, Settings: maps.Clone(c.Settings)}
	}
	for _, key := range set.TaxProviderKeys() {
		tp := set.TaxProviders[key].Value
		if out.TaxProviders == nil {
			out.TaxProviders = map[string]billing.TaxProviderDeclaration{}
		}
		out.TaxProviders[key] = billing.TaxProviderDeclaration{
			Kind:        billing.TaxProviderKind(tp.Kind),
			Environment: billing.Environment(tp.Environment),
			Active:      tp.Active,
			Archived:    tp.Archived,
			Settings:    maps.Clone(tp.Settings),
		}
	}
	for _, key := range set.ShippingProviderKeys() {
		sp := set.ShippingProviders[key].Value
		if out.ShippingProviders == nil {
			out.ShippingProviders = map[string]billing.ShippingProviderDeclaration{}
		}
		out.ShippingProviders[key] = billing.ShippingProviderDeclaration{
			Kind:        billing.ShippingProviderKind(sp.Kind),
			Environment: billing.Environment(sp.Environment),
			Active:      sp.Active,
			Archived:    sp.Archived,
			Settings:    maps.Clone(sp.Settings),
		}
	}
	for _, key := range set.PSPKeys() {
		p := set.PSPs[key].Value
		if out.PSPs == nil {
			out.PSPs = map[string]billing.PSPConfig{}
		}
		cfg := billing.PSPConfig{Rail: billing.Rail(p.Rail), Environment: billing.Environment(p.Environment), AccountID: p.AccountID, Archived: p.Archived, CardVault: p.Custodian, Settings: maps.Clone(p.Settings)}
		if !p.TakesNewPayments {
			cfg.TakesNewPayments = new(bool)
		}
		out.PSPs[key] = cfg
	}
	return out
}

// MarshalMerchantManifest renders a config manifest to YAML, the canonical
// dump output: each merchant's amounts written with their currency.
func MarshalMerchantManifest(m *BillingConfig) ([]byte, error) {
	native, err := yaml.Marshal(m)
	if err != nil {
		return nil, err
	}
	var tree map[string]any
	if err := yaml.Unmarshal(native, &tree); err != nil {
		return nil, err
	}
	merchants, _ := tree["merchants"].(map[string]any)
	for key, entry := range merchants {
		if entry, ok := entry.(map[string]any); ok {
			if err := config.WriteMerchantAmounts(entry); err != nil {
				return nil, fmt.Errorf("merchants.%s.%w", key, err)
			}
		}
	}
	return yaml.Marshal(tree)
}
