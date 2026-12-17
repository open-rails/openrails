package billing

import (
	"encoding/json"
	"net/http"

	"github.com/open-rails/openrails/catalog"
)

// UpdateMerchantConfigurationParams merges into the merchant's configuration:
// omitted fields keep their values. ExpectedRevision, when set, is the
// revision the caller read; a configuration changed since is refused with
// revision_mismatch. Credentials and PSPs use the PSP methods.
type UpdateMerchantConfigurationParams struct {
	ExpectedRevision *int64  `json:"expected_revision"`
	DisplayName      *string `json:"display_name,omitempty"`
	// MerchantSettings supplies settings other than profile and display_name.
	// A non-nil MerchantSettings.Profile is refused. Use Profile for edits.
	*MerchantSettings
	Profile *MerchantProfilePatch `json:"profile,omitempty"`
}

// MerchantProfilePatch updates the fields it names. An explicit null clears
// that field. An omitted field keeps its value.
type MerchantProfilePatch struct {
	LogoURL             catalog.Field[string] `json:"logo_url,omitzero"`
	FromEmail           catalog.Field[string] `json:"from_email,omitzero"`
	SupportURL          catalog.Field[string] `json:"support_url,omitzero"`
	SubscribeURL        catalog.Field[string] `json:"subscribe_url,omitzero"`
	BillingURL          catalog.Field[string] `json:"billing_url,omitzero"`
	TermsURL            catalog.Field[string] `json:"terms_url,omitzero"`
	PrivacyURL          catalog.Field[string] `json:"privacy_url,omitzero"`
	StatementDescriptor catalog.Field[string] `json:"statement_descriptor,omitzero"`
}

// MarshalJSON preserves explicit empty lists and maps across both Client
// transports. MerchantSettings omitempty tags otherwise turn a clear into
// omission, which means keep.
func (p UpdateMerchantConfigurationParams) MarshalJSON() ([]byte, error) {
	if p.MerchantSettings != nil && p.MerchantSettings.Profile != nil {
		return nil, &StatusError{Status: http.StatusBadRequest, ErrorDetails: ErrorDetails{
			Type: ErrorTypeInvalidRequest, Code: CodeInvalidParam, Param: new("profile"),
			Message: "set the profile patch in UpdateMerchantConfigurationParams.Profile",
		}}
	}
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

// OutboundIPsSource indicates where MerchantConfigurationState.OutboundIPs
// originated.
type OutboundIPsSource string

const (
	// OutboundIPsSourceConfigured means outbound_ips was explicitly declared on
	// the deployment (config file, environment, or Vault Deployment Settings).
	OutboundIPsSourceConfigured OutboundIPsSource = "configured"
	// OutboundIPsSourceDetected means outbound_ips was inferred automatically
	// from this server's current public IPv4 egress address.
	OutboundIPsSourceDetected OutboundIPsSource = "detected"
)

// ConfigurationApplicationStatus reports whether an acknowledged configuration
// revision was served by the engine when the write returned.
type ConfigurationApplicationStatus string

const (
	ConfigurationApplied ConfigurationApplicationStatus = "applied"
	ConfigurationPending ConfigurationApplicationStatus = "pending"
	ConfigurationRefused ConfigurationApplicationStatus = "refused"
)

// MerchantConfigurationState is the merchant's configuration, never its
// credentials. Revision advances with every change; an update may name it.
type MerchantConfigurationState struct {
	Revision int64 `json:"revision"`
	// ApplicationStatus appears on edits, where Revision names the saved revision.
	ApplicationStatus ConfigurationApplicationStatus `json:"application_status,omitempty"`
	// RefusedRevision is a newer revision of the merchant document that failed
	// its checks (its consistency.merchant_config.not_served finding says why),
	// so Revision keeps serving. Until it is gone, only an update naming it as
	// ExpectedRevision is written, replacing it; null when there is none.
	RefusedRevision  *int64              `json:"refused_revision"`
	Environment      MerchantEnvironment `json:"environment"`
	PairedMerchantID *MerchantID         `json:"paired_merchant_id"`
	DisplayName      string              `json:"display_name"`
	// OutboundIPs are the deployment's static egress IP addresses or CIDRs for
	// provider IP allowlists (such as CCBill DataLink), or this server's
	// automatically detected public IPv4 egress address when outbound_ips is
	// unset; omitted when neither is available.
	OutboundIPs []string `json:"outbound_ips,omitempty"`
	// OutboundIPsSource reports whether OutboundIPs came from deployment
	// configuration ("configured") or automatic egress detection ("detected");
	// omitted when OutboundIPs is empty.
	OutboundIPsSource OutboundIPsSource `json:"outbound_ips_source,omitempty"`
	MerchantSettings
}

// Capabilities is what this deployment serves: each optional route group
// (admin, catalog, merchant_config, metrics, app), on or off, and the optional
// features its configuration enables.
type Capabilities struct {
	RouteGroups map[string]bool `json:"route_groups"`
	Features    map[string]bool `json:"features"`
}
