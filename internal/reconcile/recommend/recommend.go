// Package recommend carries the operator actions offered on an incident item:
// an actions map (keyed by incidents.Action name -> parameter object) plus an
// optional recommended_action hint. Approving an action
// (POST /v1/incidents/{id}/actions/{action}) reads the named action's params
// from the item's body (or the incident's evidence). A leaf package (no cycles).
package recommend

import (
	"bytes"
	"encoding/json"
	"maps"
	"strconv"

	"github.com/open-rails/openrails/billing"
)

// The incident actions offered in an item's actions map (incidents.Action).
// Params are plain JSON objects; ids travel in their typed wire spelling
// (sub_, pay_, prod_, psp_, pr_; access windows and customers as plain UUIDs).
const (
	// ActionAdoptOrRevive matches local state to what the provider reports:
	// revives a locally ended still-billing subscription, adopts an unlinked
	// provider schedule, ends a subscription the provider ended/paused/omitted,
	// or accepts the provider schedule's recurring terms.
	ActionAdoptOrRevive = "adopt_or_revive"
	// ActionCancelProviderSchedule stops the provider schedule without issuing
	// any refund (and cancels a live local duplicate subscription locally).
	ActionCancelProviderSchedule = "cancel_provider_schedule"
	// ActionCancelAndRefund stops a duplicate or still-billing schedule at its
	// provider and refunds at most its single most recent refundable charge
	// within the last month.
	ActionCancelAndRefund = "cancel_and_refund"
	// ActionCreditAndTakeover cancels a duplicate subscription, takes over an
	// eligible kept NMI schedule to engine billing, issues prepaid fiat credit
	// for the full overlap overpayment, and notifies the customer.
	ActionCreditAndTakeover = "credit_and_takeover"
	// ActionRefundCharge refunds one payment.
	ActionRefundCharge = "refund_charge"
	// ActionRevokeAccess revokes one product-access window as of a time, or
	// what a subscription grants.
	ActionRevokeAccess = "revoke_access"
	// ActionGrantAccess grants a product free (makes freeloader access
	// legitimate or restores access for a paid period).
	ActionGrantAccess = "grant_access"
	// ActionEndSubscription ends a subscription locally (as provider_ended on
	// drift.wrong_account, or merchant cancel on renewal.stalled).
	ActionEndSubscription = "end_subscription"
	// ActionSoftDeleteSubscription soft-deletes a zero-payment subscription
	// (deleted_at = now) and revokes its stale access.
	ActionSoftDeleteSubscription = "soft_delete_subscription"
)

const (
	// ActionsKey is where the per-action parameter map lives in an item's body
	// or an incident's evidence: top-level, or under "local" where a pass nests
	// its evidence (FromEvidence checks both).
	ActionsKey = "actions"
	// RecommendedActionKey is the optional UI highlight hint naming the primary
	// action key inside ActionsKey.
	RecommendedActionKey = "recommended_action"
)

// ActionOffer is the parameter object for one offered action.
type ActionOffer map[string]any

// Offers is the complete set of operator actions offered on an incident item
// and an optional primary recommended action hint.
type Offers struct {
	Actions           map[string]ActionOffer `json:"actions,omitempty"`
	RecommendedAction string                 `json:"recommended_action,omitempty"`
}

// NewOffers constructs a multi-action Offers set with an optional recommended
// action hint.
func NewOffers(recommended string, actions map[string]ActionOffer) Offers {
	cloned := make(map[string]ActionOffer, len(actions))
	for k, v := range actions {
		if k == "" {
			continue
		}
		if v == nil {
			cloned[k] = ActionOffer{}
		} else {
			cloned[k] = maps.Clone(v)
		}
	}
	return Offers{Actions: cloned, RecommendedAction: recommended}
}

// Single constructs an Offers carrying one primary action.
func Single(action string, params ActionOffer) Offers {
	if action == "" {
		return Offers{}
	}
	return NewOffers(action, map[string]ActionOffer{action: params})
}

// With returns a copy of o with action set to params.
func (o Offers) With(action string, params ActionOffer) Offers {
	if action == "" {
		return o
	}
	out := NewOffers(o.RecommendedAction, o.Actions)
	if params == nil {
		out.Actions[action] = ActionOffer{}
	} else {
		out.Actions[action] = maps.Clone(params)
	}
	return out
}

// Keeping attaches kept_access_id to the refund_charge offer of a duplicate
// purchase: its action is refused once the kept purchase has ended or been
// refunded.
func (o Offers) Keeping(access string) Offers {
	out := NewOffers(o.RecommendedAction, o.Actions)
	if p, ok := out.Actions[ActionRefundCharge]; ok {
		p["kept_access_id"] = access
	}
	return out
}

// Params returns the parameter map for action if offered.
func (o Offers) Params(action string) (map[string]any, bool) {
	if len(o.Actions) == 0 {
		return nil, false
	}
	p, ok := o.Actions[action]
	if !ok {
		return nil, false
	}
	if p == nil {
		return map[string]any{}, true
	}
	return map[string]any(p), true
}

// Apply writes the offers' actions map and optional recommended_action hint
// into ev.
func (o Offers) Apply(ev map[string]any) {
	if ev == nil || len(o.Actions) == 0 {
		return
	}
	raw := make(map[string]any, len(o.Actions))
	for k, v := range o.Actions {
		if v == nil {
			raw[k] = map[string]any{}
		} else {
			raw[k] = map[string]any(maps.Clone(v))
		}
	}
	ev[ActionsKey] = raw
	if o.RecommendedAction != "" {
		ev[RecommendedActionKey] = o.RecommendedAction
	}
}

// Map renders the offers as a plain map containing actions (and optional
// recommended_action) for callers constructing an item body directly.
func (o Offers) Map() map[string]any {
	out := map[string]any{}
	o.Apply(out)
	return out
}

// FromEvidence extracts the multi-action Offers from decoded evidence; false
// when no actions map is present or it is empty. Checks top-level first, then
// nested evidence["local"].
func FromEvidence(evidence map[string]any) (Offers, bool) {
	if len(evidence) == 0 {
		return Offers{}, false
	}
	src := evidence
	raw, found := evidence[ActionsKey]
	if !found {
		if local, isMap := evidence["local"].(map[string]any); isMap {
			if localRaw, ok := local[ActionsKey]; ok {
				src = local
				raw = localRaw
				found = true
			}
		}
	}
	if !found || raw == nil {
		return Offers{}, false
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return Offers{}, false
	}
	// UseNumber, so a JSON amount literal arrives as an exact json.Number,
	// not a float64 an executor would truncate.
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var decoded map[string]ActionOffer
	if err := dec.Decode(&decoded); err != nil || len(decoded) == 0 {
		return Offers{}, false
	}
	actions := make(map[string]ActionOffer, len(decoded))
	for k, v := range decoded {
		if k == "" {
			continue
		}
		if v == nil {
			actions[k] = ActionOffer{}
		} else {
			actions[k] = v
		}
	}
	if len(actions) == 0 {
		return Offers{}, false
	}
	rec, _ := src[RecommendedActionKey].(string)
	return Offers{Actions: actions, RecommendedAction: rec}, true
}

// RefundChargeParams builds refund_charge params for payment: amount of it
// (native units), or all of it when amount is zero.
func RefundChargeParams(payment billing.PaymentID, amount int64, why billing.RefundReason) ActionOffer {
	params := ActionOffer{"refund_payment_id": payment.String(), "refund_reason": string(why)}
	if amount > 0 {
		params["amount"] = strconv.FormatInt(amount, 10)
	}
	return params
}

// RefundChargeOffer builds a single-action Offers for refund_charge.
func RefundChargeOffer(payment billing.PaymentID, amount int64, why billing.RefundReason) Offers {
	return Single(ActionRefundCharge, RefundChargeParams(payment, amount, why))
}

// CancelDuplicateParams builds duplicate-subscription cancel params (used by
// both cancel_and_refund and cancel_provider_schedule).
func CancelDuplicateParams(duplicate, kept billing.SubscriptionID) ActionOffer {
	return ActionOffer{
		"subscription_id":      duplicate.String(),
		"kept_subscription_id": kept.String(),
	}
}

// CancelDuplicateLatestParams builds duplicate-subscription cancel_and_refund
// params scoped to the single most recent refundable duplicate charge.
func CancelDuplicateLatestParams(duplicate, kept billing.SubscriptionID, latestPayment billing.PaymentID) ActionOffer {
	params := CancelDuplicateParams(duplicate, kept)
	params["refund_scope"] = "latest"
	if !latestPayment.IsZero() {
		params["refund_payment_id"] = latestPayment.String()
	}
	return params
}

// CancelProviderScheduleParams builds cancel_provider_schedule params for a
// linked or unlinked provider schedule.
func CancelProviderScheduleParams(pspID billing.PSPID, railSubID string, subID billing.SubscriptionID) ActionOffer {
	params := ActionOffer{}
	if !pspID.IsZero() {
		params["psp_id"] = pspID.String()
	}
	if railSubID != "" {
		params["rail_subscription_id"] = railSubID
	}
	if !subID.IsZero() {
		params["subscription_id"] = subID.String()
	}
	return params
}

// CancelAndRefundScheduleParams builds cancel_and_refund params for a solo
// still-billing or unlinked provider schedule with targeted payment ids.
func CancelAndRefundScheduleParams(pspID billing.PSPID, railSubID string, subID billing.SubscriptionID, paymentIDs []billing.PaymentID) ActionOffer {
	params := CancelProviderScheduleParams(pspID, railSubID, subID)
	if len(paymentIDs) > 0 {
		ids := make([]string, 0, len(paymentIDs))
		for _, id := range paymentIDs {
			if !id.IsZero() {
				ids = append(ids, id.String())
			}
		}
		if len(ids) > 0 {
			params["payment_ids"] = ids
		}
	}
	return params
}

// AdoptOrReviveParams builds adopt_or_revive params for a provider schedule
// and optional linked local subscription.
func AdoptOrReviveParams(subID billing.SubscriptionID, pspID billing.PSPID, railSubID string) ActionOffer {
	params := ActionOffer{}
	if !subID.IsZero() {
		params["subscription_id"] = subID.String()
	}
	if !pspID.IsZero() {
		params["psp_id"] = pspID.String()
	}
	if railSubID != "" {
		params["rail_subscription_id"] = railSubID
	}
	return params
}

// DuplicateSubscriptionOffers builds symmetric cancel_and_refund (scoped to
// the single most recent refundable charge within the last month) and
// cancel_provider_schedule offers for a duplicate subscription item.
func DuplicateSubscriptionOffers(duplicate, kept billing.SubscriptionID, pspID billing.PSPID, railSubID string, latestPayment billing.PaymentID, recommended string) Offers {
	cancelOnly := CancelDuplicateParams(duplicate, kept)
	if !pspID.IsZero() {
		cancelOnly["psp_id"] = pspID.String()
	}
	if railSubID != "" {
		cancelOnly["rail_subscription_id"] = railSubID
	}
	cancelRefund := CancelDuplicateLatestParams(duplicate, kept, latestPayment)
	if !pspID.IsZero() {
		cancelRefund["psp_id"] = pspID.String()
	}
	if railSubID != "" {
		cancelRefund["rail_subscription_id"] = railSubID
	}
	if recommended == "" {
		recommended = ActionCancelAndRefund
	}
	return NewOffers(recommended, map[string]ActionOffer{
		ActionCancelAndRefund:        cancelRefund,
		ActionCancelProviderSchedule: cancelOnly,
	})
}

// WithCreditAndTakeover adds the credit_and_takeover offer to duplicate
// subscription offers when the kept subscription is engine-owned or a
// convertible NMI schedule, both legs share the same currency, and there is a
// positive overlap overpayment to credit, and promotes it to the primary
// recommended action.
func (o Offers) WithCreditAndTakeover(duplicate, kept billing.SubscriptionID, pspID billing.PSPID, railSubID, currency string, creditAmount int64) Offers {
	params := CancelDuplicateParams(duplicate, kept)
	if !pspID.IsZero() {
		params["psp_id"] = pspID.String()
	}
	if railSubID != "" {
		params["rail_subscription_id"] = railSubID
	}
	if currency != "" {
		params["currency"] = currency
	}
	if creditAmount > 0 {
		params["credit_amount"] = strconv.FormatInt(creditAmount, 10)
	}
	out := NewOffers(ActionCreditAndTakeover, o.Actions)
	out.Actions[ActionCreditAndTakeover] = params
	return out
}

// RevokeAccessOffer builds a single-action Offers revoking one product-access
// window as of asOf (empty: now at approval).
func RevokeAccessOffer(accessID, asOf string) Offers {
	params := ActionOffer{"access_id": accessID}
	if asOf != "" {
		params["as_of"] = asOf
	}
	return Single(ActionRevokeAccess, params)
}

// RevokeSubscriptionAccessOffer builds a single-action Offers revoking what
// subscription grants customer.
func RevokeSubscriptionAccessOffer(subscription billing.SubscriptionID, customer billing.CustomerID) Offers {
	return Single(ActionRevokeAccess, ActionOffer{
		"subscription_id": subscription.String(),
		"customer_id":     customer.UUID().String(),
	})
}

// GrantAccessOffer builds a single-action Offers granting a product free.
func GrantAccessOffer(customerID billing.CustomerID, productID billing.ProductID, reason string) Offers {
	params := ActionOffer{"customer_id": customerID.String()}
	if !productID.IsZero() {
		params["product_id"] = productID.String()
	}
	if reason != "" {
		params["reason"] = reason
	}
	return Single(ActionGrantAccess, params)
}

// WrongAccountOffers builds offers for a subscription whose provider reports
// it does not belong to the configured account or subaccount: end_subscription
// is always offered as the default/recommended action, and
// soft_delete_subscription is offered only when the subscription has zero
// recorded payments.
func WrongAccountOffers(subID billing.SubscriptionID, pspID billing.PSPID, railSubID string, canSoftDelete bool) Offers {
	params := AdoptOrReviveParams(subID, pspID, railSubID)
	actions := map[string]ActionOffer{
		ActionEndSubscription: params,
	}
	if canSoftDelete {
		actions[ActionSoftDeleteSubscription] = params
	}
	return NewOffers(ActionEndSubscription, actions)
}
