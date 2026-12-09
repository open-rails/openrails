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

// MarshalJSON preserves explicit empty lists and maps across both Client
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
	for name, empty := range map[string]string{"pricing_units": "[]", "limits": "{}"} {
		present := name == "pricing_units" && p.PricingUnits != nil || name == "limits" && p.Limits != nil
		if _, exists := document[name]; present && !exists {
			document[name] = json.RawMessage(empty)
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
	RefusedRevision  *int64              `json:"refused_revision"`
	Environment      MerchantEnvironment `json:"environment"`
	PairedMerchantID *MerchantID         `json:"paired_merchant_id"`
	DisplayName      string              `json:"display_name"`
	// OutboundIPs are the deployment's configured static egress IP addresses
	// or CIDRs for provider IP allowlists (such as CCBill DataLink), or omitted
	// when unset.
	OutboundIPs []string `json:"outbound_ips,omitempty"`
	MerchantSettings
}

// Capabilities is what this deployment serves: each optional route group
// (admin, catalog, merchant_config, metrics, app), on or off, and the optional
// features its configuration enables.
type Capabilities struct {
	RouteGroups map[string]bool `json:"route_groups"`
	Features    map[string]bool `json:"features"`
}
