// Package recommend is the machine-executable Recommendation an operator
// finding carries in its evidence; approving the finding at
// POST /v1/merchant/findings/{id}/resolve executes it. A leaf package (no cycles).
package recommend

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/open-rails/openrails/billing"
)

// Known actions. Params are plain JSON objects; ids travel in their typed
// wire spelling (sub_, pay_, prod_; customers as plain UUIDs).
const (
	// ActionCancelAndRefund cancels a local subscription (the remote cancel
	// goes through the breaker-guarded intents ledger) and refunds one payment
	// through the intents log. CCBill refunds are refused before either leg;
	// cancel-only still works.
	// Params: subscription_id (sub_<uuid>, optional); refund_payment_id
	// (pay_<uuid>, optional); at least one of the two; amount (decimal string
	// in the payment currency's native unit, optional, default the full amount).
	ActionCancelAndRefund = "cancel_and_refund"
	// ActionCancelDuplicate cancels a subscription that bills a customer a
	// second time for a product or tier group (its cancel type merchant, its
	// access ended now) and refunds its charges from when the one it
	// duplicates began. Its provider stop and refunds go through the intents
	// ledger, held while the merchant's writes are.
	// Params: subscription_id (sub_<uuid>, the duplicate); kept_subscription_id
	// (sub_<uuid>, the one the customer keeps).
	ActionCancelDuplicate = "cancel_duplicate_and_refund"
	// ActionRevokeProductAccess revokes one product-access window as of a time.
	// Params: access_id (uuid, required); as_of (RFC3339, optional = now).
	ActionRevokeProductAccess = "revoke_product_access"
	// ActionGrantProduct grants a product free (makes freeloader access
	// legitimate).
	// Params: customer_id (plain UUID, required); product_id (prod_<uuid>,
	// required); reason (string, optional — recorded as the grant note).
	ActionGrantProduct = "grant_product"
	// ActionAckResume is a plain resolution with no side effects; machinery
	// keyed off the finding status (e.g. the intents volume breaker) re-arms
	// when the finding leaves the open states. Params: none.
	ActionAckResume = "ack_resume"
)

// Actions are every action a recommendation may name.
func Actions() []string {
	return []string{ActionCancelAndRefund, ActionCancelDuplicate, ActionRevokeProductAccess, ActionGrantProduct, ActionAckResume}
}

// EvidenceKey is where a Recommendation lives inside finding evidence.
// Canonical location: top-level `evidence.recommendation`. Converge passes
// nest their Evidence map under "local", so `evidence.local.recommendation`
// is honored too (FromEvidence checks both).
const EvidenceKey = "recommendation"

// Recommendation is the machine-executable shape. Alternatives are
// informational (surfaced to the operator/dashboard); approve executes
// Action only — override_params can adjust params, never swap the action.
type Recommendation struct {
	Action       string           `json:"action"`
	Params       map[string]any   `json:"params,omitempty"`
	Alternatives []Recommendation `json:"alternatives,omitempty"`
}

// Map renders the recommendation as a plain map for embedding into an
// evidence map[string]any before JSON marshalling.
func (r Recommendation) Map() map[string]any {
	out := map[string]any{"action": r.Action}
	if len(r.Params) > 0 {
		out["params"] = r.Params
	}
	if len(r.Alternatives) > 0 {
		alts := make([]map[string]any, 0, len(r.Alternatives))
		for _, a := range r.Alternatives {
			alts = append(alts, a.Map())
		}
		out["alternatives"] = alts
	}
	return out
}

// FromEvidence extracts the structured recommendation from a finding's
// decoded evidence. ok=false when none is present or the action is empty.
func FromEvidence(evidence map[string]any) (Recommendation, bool) {
	if len(evidence) == 0 {
		return Recommendation{}, false
	}
	raw, found := evidence[EvidenceKey]
	if !found {
		if local, isMap := evidence["local"].(map[string]any); isMap {
			raw, found = local[EvidenceKey]
		}
	}
	if !found || raw == nil {
		return Recommendation{}, false
	}
	// Round-trip through JSON: evidence arrives as generic decoded maps.
	b, err := json.Marshal(raw)
	if err != nil {
		return Recommendation{}, false
	}
	// UseNumber, so a JSON amount literal arrives as an exact json.Number,
	// not a float64 an executor would truncate.
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var rec Recommendation
	if err := dec.Decode(&rec); err != nil || rec.Action == "" {
		return Recommendation{}, false
	}
	return rec, true
}

// DecodeParams decodes an operator-supplied params object with UseNumber, so
// every numeric leaf is an exact json.Number. It is the only sanctioned way to
// turn params JSON into map[string]any: a money amount that has been through a
// float64 is already a different amount.
func DecodeParams(raw []byte) (map[string]any, error) {
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

// RevokeProductAccessRec recommends revoking one window; asOf empty = now at
// approve time. alternative (usually GrantProductRec) is informational.
func RevokeProductAccessRec(accessID, asOf string, alternative *Recommendation) Recommendation {
	params := map[string]any{"access_id": accessID}
	if asOf != "" {
		params["as_of"] = asOf
	}
	rec := Recommendation{Action: ActionRevokeProductAccess, Params: params}
	if alternative != nil {
		rec.Alternatives = []Recommendation{*alternative}
	}
	return rec
}

// GrantProductRec recommends legitimizing access with a free product grant.
// productID may be zero when the source is gone (operator overrides).
func GrantProductRec(customerID billing.CustomerID, productID billing.ProductID, reason string) Recommendation {
	params := map[string]any{"customer_id": customerID.String()}
	if !productID.IsZero() {
		params["product_id"] = productID.String()
	}
	if reason != "" {
		params["reason"] = reason
	}
	return Recommendation{Action: ActionGrantProduct, Params: params}
}

// CancelAndRefundRec recommends canceling a subscription and/or refunding
// one payment. Either id may be empty (refund-only for one-off duplicates
// without a subscription; cancel-only when no payment linkage exists) — the
// executor treats both as optional but requires at least one.
func CancelAndRefundRec(subscriptionID billing.SubscriptionID, refundPaymentID billing.PaymentID) Recommendation {
	params := map[string]any{}
	if !subscriptionID.IsZero() {
		params["subscription_id"] = subscriptionID.String()
	}
	if !refundPaymentID.IsZero() {
		params["refund_payment_id"] = refundPaymentID.String()
	}
	return Recommendation{Action: ActionCancelAndRefund, Params: params}
}

// CancelDuplicateRec recommends canceling duplicate, which bills a customer
// a second time beside kept, and refunding what it charged since kept began.
func CancelDuplicateRec(duplicate, kept billing.SubscriptionID) Recommendation {
	return Recommendation{Action: ActionCancelDuplicate, Params: map[string]any{
		"subscription_id": duplicate.String(), "kept_subscription_id": kept.String()}}
}

// ApplyOverrides overlays operator override_params onto the recommendation's
// params. Overrides tune how a recommendation executes, never what it acts on:
// the object ids a recommendation names are fixed, and product_id may only fill
// a recommendation whose product source is gone. Neither input is mutated.
func ApplyOverrides(params, overrides map[string]any) (map[string]any, error) {
	merged := make(map[string]any, len(params)+len(overrides))
	for k, v := range params {
		merged[k] = v
	}
	for k, v := range overrides {
		switch k {
		case "amount", "reason", "as_of", "revoke_access":
		case "product_id":
			if _, set := params[k]; set {
				return nil, fmt.Errorf("override_params cannot change %s", k)
			}
		case "access_id", "customer_id", "subscription_id", "kept_subscription_id", "refund_payment_id":
			if current, set := params[k]; !set || fmt.Sprint(current) != fmt.Sprint(v) {
				return nil, fmt.Errorf("override_params cannot change %s", k)
			}
		default:
			return nil, fmt.Errorf("override_params cannot set %s", k)
		}
		merged[k] = v
	}
	return merged, nil
}
