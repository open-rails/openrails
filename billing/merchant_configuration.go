package billing

import (
	"bytes"
	"encoding/json"
	"reflect"
)

// UpdateMerchantConfigurationParams merges into the merchant's configuration:
// omitted fields keep their values. ExpectedRevision, when set, is the
// revision the caller read; a configuration changed since is refused with
// revision_mismatch. Credentials and PSPs use the PSP methods.
type UpdateMerchantConfigurationParams struct {
	ExpectedRevision *int64  `json:"expected_revision"`
	DisplayName      *string `json:"display_name,omitempty"`
	// clearProfile names the profile fields to clear, by their JSON names: on
	// the wire, an explicit null under profile.
	clearProfile []string
	// MerchantSettings are the settings to merge, beside display_name; nil
	// keeps them all.
	*MerchantSettings
}

// ClearProfile clears the named profile fields (logo_url, support_url, ...),
// which an omitted field never does.
func (p *UpdateMerchantConfigurationParams) ClearProfile(fields ...string) {
	p.clearProfile = append(p.clearProfile, fields...)
}

// ProfileClears are the profile fields the update clears.
func (p UpdateMerchantConfigurationParams) ProfileClears() []string { return p.clearProfile }

// UnmarshalJSON records explicit null profile fields and refuses unknown fields.
func (p *UpdateMerchantConfigurationParams) UnmarshalJSON(raw []byte) error {
	var document struct {
		Profile map[string]json.RawMessage `json:"profile"`
	}
	if err := json.Unmarshal(raw, &document); err != nil {
		return err
	}
	p.clearProfile = nil
	for name, value := range document.Profile {
		if !bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			continue
		}
		switch name {
		case "logo_url", "from_email", "support_url", "subscribe_url", "billing_url", "terms_url", "privacy_url", "statement_descriptor":
			p.clearProfile = append(p.clearProfile, name)
		default:
			return &json.UnmarshalTypeError{Value: "unknown profile field", Type: reflect.TypeFor[MerchantProfile](), Field: "profile"}
		}
	}
	type plain UpdateMerchantConfigurationParams
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode((*plain)(p))
}

// MarshalJSON preserves profile clears and explicit empty policy lists across
// both Client transports. MerchantSettings omitempty tags otherwise turn a
// clear into omission, which means keep.
func (p UpdateMerchantConfigurationParams) MarshalJSON() ([]byte, error) {
	type plain UpdateMerchantConfigurationParams
	body, err := json.Marshal(plain(p))
	if err != nil || (p.MerchantSettings == nil && len(p.clearProfile) == 0) {
		return body, err
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(body, &document); err != nil {
		return nil, err
	}
	if p.MerchantSettings != nil {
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
	}
	if len(p.clearProfile) > 0 {
		profile := map[string]json.RawMessage{}
		if raw, ok := document["profile"]; ok {
			if err := json.Unmarshal(raw, &profile); err != nil {
				return nil, err
			}
		}
		for _, name := range p.clearProfile {
			profile[name] = json.RawMessage("null")
		}
		document["profile"], err = json.Marshal(profile)
		if err != nil {
			return nil, err
		}
	}
	return json.Marshal(document)
}

// MerchantConfigurationState is the merchant's configuration, never its
// credentials. Revision advances with every change; an update may name it.
type MerchantConfigurationState struct {
	Revision int64 `json:"revision"`
	// RefusedRevision is a newer revision not served because it failed its checks (the open consistency.merchant_config.not_served finding says why); Revision keeps serving, and an update naming Revision, or none, replaces it.
	RefusedRevision *int64 `json:"refused_revision,omitempty"`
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
