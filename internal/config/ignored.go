package config

import (
	"reflect"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/rails"
)

// RetiredMerchantKeys are keys a merchant document no longer takes, with
// what replaced them. A document naming one loads without it.
var RetiredMerchantKeys = map[string]string{
	"card_vault":             "retired: each card PSP names where its new cards go (psps.<key>.custodian)",
	"charge_psps":            "retired: a PSP takes new payments unless its takes_new_payments is false",
	"rail_merchant_accounts": "renamed psps",
	"provider_accounts":      "renamed psps",
}

// RemovedMerchantKeys are keys a merchant document no longer takes whose
// meaning changed, with what replaced them: a document naming one is
// refused.
var RemovedMerchantKeys = map[string]string{
	"billing_policies":        "per-currency usage_billing.currencies and per-customer overrides replace billing policies",
	"billing_policy_bindings": "per-currency usage_billing.currencies and per-customer overrides replace billing policies",
	"billing_policy":          "per-currency usage_billing.currencies (with delinquency_grace_days) and per-customer overrides replace billing_policy",
	"arrears_grace_days":      "moved per-currency to usage_billing.currencies[].delinquency_grace_days",
}

// GuardedTypes are the configuration types whose empty object means
// "everything": a psp_routing rule's match. A document whose match a dropped
// field empties is refused, as NormalizePSPRouting refuses rather than
// repairs.
var GuardedTypes = []reflect.Type{reflect.TypeFor[billing.PSPRoutingMatch]()}

// DocumentKeys are the keys a flat PSP or custodian declaration takes
// (billing.PSPConfig, billing.CustodianConfig); ok is false for any other
// type, and for an unknown rail or kind, which its decoder refuses.
func DocumentKeys(t reflect.Type, object map[string]any) ([]string, bool) {
	switch t {
	case reflect.TypeFor[billing.PSPConfig]():
		return PSPKeys(object)
	case reflect.TypeFor[billing.CustodianConfig]():
		return CustodianKeys(object)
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
