package billing

import (
	"encoding/json"
)

// UpdateMerchantConfigurationParams merges into the merchant's configuration:
// omitted fields keep their values. ExpectedRevision, when set, is the
// revision the caller read; a configuration changed since is refused with
// revision_mismatch. Credentials and PSPs use the PSP methods.
type UpdateMerchantConfigurationParams struct {
	ExpectedRevision *int64  `json:"expected_revision"`
	DisplayName      *string `json:"display_name,omitempty"`
	// MerchantSettings are the settings to merge, beside display_name; nil
	// keeps them all.
	*MerchantSettings
}

// MarshalJSON preserves explicit empty policy lists across both Client
// transports. MerchantSettings omitempty tags otherwise turn a clear into
// omission, which means keep.
func (p UpdateMerchantConfigurationParams) MarshalJSON() ([]byte, error) {
	type plain UpdateMerchantConfigurationParams
	body, err := json.Marshal(plain(p))
	if err != nil || p.MerchantSettings == nil {
		return body, err
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(body, &document); err != nil {
		return nil, err
	}
	for name, present := range map[string]bool{
		"billing_policies":                      p.BillingPolicies != nil,
		"billing_policy_bindings":               p.BillingPolicyBindings != nil,
		"trust_tiers":                           p.TrustTiers != nil,
		"delegated_invoker_wasted_spend_limits": p.DelegatedInvokerWastedSpendLimits != nil,
		"currencies":                            p.Currencies != nil,
	} {
		if _, exists := document[name]; present && !exists {
			document[name] = json.RawMessage("[]")
		}
	}
	return json.Marshal(document)
}

// MerchantConfigurationState is the merchant's configuration, never its
// credentials. Revision advances with every change; an update may name it.
type MerchantConfigurationState struct {
	Revision int64 `json:"revision"`
	// RefusedRevision is a newer revision of the merchant document that failed
	// its checks (its consistency.merchant_config.not_served finding says why),
	// so Revision keeps serving. Until it is gone, only an update naming it as
	// ExpectedRevision is written, replacing it; null when there is none.
	RefusedRevision *int64 `json:"refused_revision"`
	DisplayName     string `json:"display_name"`
	MerchantSettings
}

// Capabilities is what this deployment serves: each optional route group
// (admin, catalog, merchant_config, metrics, app), on or off, and the optional
// features its configuration enables.
type Capabilities struct {
	RouteGroups map[string]bool `json:"route_groups"`
	Features    map[string]bool `json:"features"`
}
