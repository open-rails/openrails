// Package recommend is what an incident item's action acts on: the
// incident action it is for and that action's params, carried in the item's
// body (or the incident's evidence) under EvidenceKey. Approving the action
// (POST /v1/incidents/{id}/actions/{action}) reads them. A leaf
// package (no cycles).
package recommend

import (
	"bytes"
	"encoding/json"
	"strconv"

	"github.com/open-rails/openrails/billing"
)

// The incident actions a recommendation names (incidents.Action). Params are
// plain JSON objects; ids travel in their typed wire spelling (sub_, pay_,
// prod_; access windows and customers as plain UUIDs).
const (
	// ActionRefundCharge refunds one payment.
	// Params: refund_payment_id (pay_<uuid>); amount (decimal string in the
	// payment currency's native unit, optional, default the whole charge);
	// refund_reason (billing.RefundReason, optional); kept_access_id (uuid,
	// optional: a duplicate purchase's kept one, which must still stand).
	ActionRefundCharge = "refund_charge"
	// ActionCancelAndRefund cancels a duplicate of kept_subscription_id (its
	// provider stop goes through the intents ledger) and refunds what the
	// duplicate charged since the kept one began — or, when refund_scope is
	// "latest" / refund_payment_id is named, at most that single most recent
	// duplicate charge.
	// Params: subscription_id (sub_<uuid>); kept_subscription_id (sub_<uuid>);
	// refund_scope ("latest", optional); refund_payment_id (pay_<uuid>, optional).
	ActionCancelAndRefund = "cancel_and_refund"
	// ActionRevokeAccess revokes one product-access window as of a time, or
	// what a subscription grants.
	// Params: access_id (uuid) and as_of (RFC3339, optional = now); or
	// subscription_id (sub_<uuid>) and customer_id (plain UUID).
	ActionRevokeAccess = "revoke_access"
	// ActionGrantAccess grants a product free (makes freeloader access
	// legitimate).
	// Params: customer_id (plain UUID); product_id (prod_<uuid>); reason
	// (optional, recorded as the grant note).
	ActionGrantAccess = "grant_access"
)

// EvidenceKey is where a Recommendation lives in an item's body or an
// incident's evidence: top-level, or under "local" where a pass nests its
// evidence (FromEvidence checks both).
const EvidenceKey = "recommendation"

// Recommendation is the action an item is for and what it acts on.
type Recommendation struct {
	Action string         `json:"action"`
	Params map[string]any `json:"params,omitempty"`
}

// Keeping is the recommendation for a duplicate purchase that keeps access,
// the earlier purchase: its action is refused once that one has ended or
// was refunded.
func (r Recommendation) Keeping(access string) Recommendation {
	params := make(map[string]any, len(r.Params)+1)
	for k, v := range r.Params {
		params[k] = v
	}
	params["kept_access_id"] = access
	r.Params = params
	return r
}

// Map renders the recommendation as a plain map for an evidence map.
func (r Recommendation) Map() map[string]any {
	out := map[string]any{"action": r.Action}
	if len(r.Params) > 0 {
		out["params"] = r.Params
	}
	return out
}

// FromEvidence extracts the recommendation from decoded evidence; false when
// none is present or it names no action.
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

// RefundChargeRec refunds payment for why: amount of it (native units), or
// all of it when amount is zero.
func RefundChargeRec(payment billing.PaymentID, amount int64, why billing.RefundReason) Recommendation {
	params := map[string]any{"refund_payment_id": payment.String(), "refund_reason": string(why)}
	if amount > 0 {
		params["amount"] = strconv.FormatInt(amount, 10)
	}
	return Recommendation{Action: ActionRefundCharge, Params: params}
}

// CancelDuplicateRec cancels duplicate, which bills a customer a second time
// beside kept, and refunds what it charged since kept began.
func CancelDuplicateRec(duplicate, kept billing.SubscriptionID) Recommendation {
	return Recommendation{Action: ActionCancelAndRefund, Params: map[string]any{
		"subscription_id": duplicate.String(), "kept_subscription_id": kept.String()}}
}

// CancelDuplicateLatestRec cancels duplicate beside kept and refunds only the
// single most recent refundable duplicate charge (latestPayment, when non-zero),
// never older historical cycles.
func CancelDuplicateLatestRec(duplicate, kept billing.SubscriptionID, latestPayment billing.PaymentID) Recommendation {
	params := map[string]any{
		"subscription_id":      duplicate.String(),
		"kept_subscription_id": kept.String(),
		"refund_scope":         "latest",
	}
	if !latestPayment.IsZero() {
		params["refund_payment_id"] = latestPayment.String()
	}
	return Recommendation{Action: ActionCancelAndRefund, Params: params}
}

// RevokeAccessRec revokes one product-access window as of asOf (empty: now
// at approval).
func RevokeAccessRec(accessID, asOf string) Recommendation {
	params := map[string]any{"access_id": accessID}
	if asOf != "" {
		params["as_of"] = asOf
	}
	return Recommendation{Action: ActionRevokeAccess, Params: params}
}

// RevokeSubscriptionAccessRec revokes what subscription grants customer.
func RevokeSubscriptionAccessRec(subscription billing.SubscriptionID, customer billing.CustomerID) Recommendation {
	return Recommendation{Action: ActionRevokeAccess, Params: map[string]any{
		"subscription_id": subscription.String(), "customer_id": customer.UUID().String()}}
}

// GrantAccessRec legitimizes access with a free product grant. productID may
// be zero when the source is gone.
func GrantAccessRec(customerID billing.CustomerID, productID billing.ProductID, reason string) Recommendation {
	params := map[string]any{"customer_id": customerID.String()}
	if !productID.IsZero() {
		params["product_id"] = productID.String()
	}
	if reason != "" {
		params["reason"] = reason
	}
	return Recommendation{Action: ActionGrantAccess, Params: params}
}
