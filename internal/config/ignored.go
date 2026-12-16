package config

import (
	"reflect"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shippingproviders"
	"github.com/open-rails/openrails/internal/taxproviders"
)

// RemovedMerchantKeys are keys a merchant document no longer takes, with
// what replaced them: a document naming one is refused loudly.
var RemovedMerchantKeys = map[string]string{
	"card_vault":                             "each card PSP names where its new cards go (psps.<key>.card_vault)",
	"charge_psps":                            "a PSP takes new payments unless its takes_new_payments is false",
	"rail_merchant_accounts":                 "renamed psps",
	"provider_accounts":                      "renamed psps",
	"billing_policies":                       billingPolicyRemoved,
	"billing_policy_bindings":                billingPolicyRemoved,
	"billing_policy":                         billingPolicyRemoved,
	"arrears_grace_days":                     "each usage_billing.currencies entry names its delinquency_grace_days",
	"delegated_invoker_wasted_spend_limits":  failedUsageRemoved,
	"trust_tiers":                            trustTiersRemoved,
	"currencies":                             "renamed pricing_units",
	"custodians":                             "renamed card_vaults",
	"psps.*.custodian":                       "renamed card_vault",
	"rebills_held":                           "rebills_held was retired; set provider writes to limited (openrails merchant writes limited) to hold automated renewals and retries while allowing customer checkouts and cancellations, or full to run them",
	"psps.*.card_entry":                      "removed: direct card pass-through is configured at the deployment level via pci_compliance: saq_d (no per-PSP toggle)",
	"psps.*.client_subacc":                   "removed: CCBill PSPs are now one per client_accnum; configure subaccounts and default_subaccount instead",
	"psps.*.datalink_account_level":          "removed: CCBill DataLink now always uses an account-level (All subaccounts) user",
	"psps.*.webhook_overlap_expires_at":      "removed: webhook secret rotation now stores per-secret expiries in retiring_webhook_secrets (or webhook_secret_ring in Vault)",
	"tax_rates":                              "built-in manual tax rates were retired; configure an external tax provider via tax.mode: external and tax_providers",
	"dunning_policy.retry_strategy":          dunningScheduleRemoved,
	"dunning_policy.tiers":                   dunningScheduleRemoved,
	"dunning_policy.transient_retry_minutes": dunningScheduleRemoved,
}

// dunningScheduleRemoved is why custom dunning schedule keys refuse a
// document: OpenRails schedules smart retries automatically without merchant
// schedule configuration.
const dunningScheduleRemoved = "dunning retry scheduling is automatic; OpenRails picks smart retry dates automatically without merchant schedule configuration"

// failedUsageRemoved is why failed usage's grace and cutoff windows refuse a
// document: OpenRails neither bills failed usage nor cuts off an invoker.
const failedUsageRemoved = "OpenRails no longer bills failed usage or cuts off delegated invokers; refuse abusive usage in the host"

// billingPolicyRemoved is why a billing policy refuses a document: its
// terms are each currency's in usage_billing, with no levels, and a trust
// system outside OpenRails sets a customer's own.
const billingPolicyRemoved = "usage_billing.currencies sets each currency's credit_limit, collection_threshold, delinquency_grace_days and delinquency_floor, with no levels; a trust system outside OpenRails sets a customer's own"

// trustTiersRemoved is why trust tiers refuse a document: OpenRails earns no
// tier from what a customer paid; a trust system outside it sets each
// customer's own limits.
const trustTiersRemoved = "OpenRails has no trust tiers: a level names an entitlement, and a trust system outside OpenRails sets each customer's own limits"

// GuardedTypes are the configuration types whose empty object means
// "everything": a psp_routing rule's match. A document whose match a dropped
// field empties is refused, as NormalizePSPRouting refuses rather than
// repairs.
var GuardedTypes = []reflect.Type{reflect.TypeFor[billing.PSPRoutingMatch]()}

// DocumentKeys are the keys a flat PSP, card vault, tax provider, or shipping
// provider declaration takes (billing.PSPConfig, billing.CardVaultDeclaration,
// billing.TaxProviderDeclaration, billing.ShippingProviderDeclaration); ok is
// false for any other type, and for an unknown rail or kind, which its decoder
// refuses.
func DocumentKeys(t reflect.Type, object map[string]any) ([]string, bool) {
	switch t {
	case reflect.TypeFor[billing.PSPConfig]():
		return PSPKeys(object)
	case reflect.TypeFor[billing.CardVaultDeclaration]():
		return CustodianKeys(object)
	case reflect.TypeFor[billing.TaxProviderDeclaration]():
		return TaxProviderKeys(object)
	case reflect.TypeFor[billing.ShippingProviderDeclaration]():
		return ShippingProviderKeys(object)
	}
	return nil, false
}

// PSPKeys are the keys a PSP document of object's rail takes.
func PSPKeys(object map[string]any) ([]string, bool) {
	rail, _ := object["rail"].(string)
	if _, ok := rails.Lookup(models.Rail(rail)); !ok {
		return nil, false
	}
	return PSPDocumentFields(models.Rail(rail)), true
}

// CustodianKeys are the keys a custodian document of object's kind takes.
func CustodianKeys(object map[string]any) ([]string, bool) {
	kind, _ := object["kind"].(string)
	if _, ok := custodians.Get(kind); !ok {
		return nil, false
	}
	return CustodianDocumentFields(kind), true
}

// TaxProviderKeys are the keys a tax provider document of object's kind takes.
func TaxProviderKeys(object map[string]any) ([]string, bool) {
	kind, _ := object["kind"].(string)
	if _, ok := taxproviders.GetDescriptor(kind); !ok {
		return nil, false
	}
	return TaxProviderDocumentFields(kind), true
}

// ShippingProviderKeys are the keys a shipping provider document of object's kind takes.
func ShippingProviderKeys(object map[string]any) ([]string, bool) {
	kind, _ := object["kind"].(string)
	if _, ok := shippingproviders.GetDescriptor(kind); !ok {
		return nil, false
	}
	return ShippingProviderDocumentFields(kind), true
}
