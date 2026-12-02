package intents

import (
	"encoding/json"
	"slices"
	"sort"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/destructive"
)

// TypeNMIVaultDiscard removes the NMI vault a declined card left.
const TypeNMIVaultDiscard = "nmi_vault_discard"

// irreversibleIntentTypes are the provider writes OpenRails cannot undo: a
// subscription stopped at its provider, a vaulted card deleted, money
// refunded. The destructive-action breaker holds each at execution while its
// scope is tripped, and counts one no admitted action spent for. The schema's
// provider_intents_irreversible_idx lists the same types.
var irreversibleIntentTypes = []string{
	TypeCCBillCancelSubscription,
	TypeHyperSwitchMethodDelete,
	TypeNMIDeleteSubscription,
	TypeNMIRefund,
	TypeNMIPaymentMethodDelete,
	TypeNMIVaultDiscard,
	TypePlatformMethodDelete,
	TypeStripeCancelSubscription,
	TypeStripeRefund,
}

// IsIrreversibleIntentType reports a type the breaker holds at execution.
func IsIrreversibleIntentType(intentType string) bool {
	return slices.Contains(irreversibleIntentTypes, intentType)
}

// IrreversibleIntentTypes returns the breaker's types, sorted.
func IrreversibleIntentTypes() []string { return slices.Clone(irreversibleIntentTypes) }

// BreakerOperations are the provider operation types the breaker counts.
func BreakerOperations() destructive.ProviderOperations {
	writes := slices.DeleteFunc(IrreversibleIntentTypes(), func(t string) bool { return t == TypeNMIVaultDiscard })
	return destructive.ProviderOperations{Writes: writes, Cleanups: []string{TypeNMIVaultDiscard}}
}

// armedIntentTypes are the writes the merchant's destructive arming holds:
// the deletes convergence and operators queue.
var armedIntentTypes = map[string]struct{}{
	TypeNMIDeleteSubscription:    {},
	TypeCCBillCancelSubscription: {},
	TypeNMIPaymentMethodDelete:   {},
	TypeHyperSwitchMethodDelete:  {},
	TypePlatformMethodDelete:     {},
}

// ArmedIntentTypes returns the types destructive arming holds, sorted.
func ArmedIntentTypes() []string {
	out := make([]string, 0, len(armedIntentTypes))
	for t := range armedIntentTypes {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// spentAtAdmission reports a write whose action the breaker counted when it
// was asked for: a command's (its admitted action) or a customer's own
// cancel or card removal. Any other write is its own action, counted once
// sent.
func spentAtAdmission(in gen.BillingProviderIntent) bool {
	return in.DestructiveActionID != nil || in.Origin == string(OriginUser)
}

// writeSpend is the breaker's view of an irreversible write at execution.
func writeSpend(in gen.BillingProviderIntent) destructive.Spend {
	class := destructive.Actions
	if in.IntentType == TypeNMIVaultDiscard {
		class = destructive.DeclineCleanup
	}
	return destructive.Spend{MerchantID: in.MerchantID, Class: class, Units: 1,
		Actor: destructive.Actor{Issuer: "openrails:" + in.Origin, ID: in.IntentType}, Kind: in.IntentType, Target: "provider_intent:" + in.ID.String()}
}

// breakerTripKeys are the breaker scopes whose open trip keeps a merchant's
// irreversible writes from expiring while held.
func breakerTripKeys(merchantID uuid.UUID) []string {
	m := "merchant:" + merchantID.String()
	return []string{m, "deployment", "cleanup:" + m, "cleanup:deployment"}
}

// isChargebackStop is the NMI delete of a schedule whose charge a provider's
// notice charged back (payment protection, NMIDeletePayload.Chargeback).
func isChargebackStop(in gen.BillingProviderIntent) bool {
	if in.Origin != string(OriginProvider) || in.IntentType != TypeNMIDeleteSubscription || in.SubscriptionID == nil {
		return false
	}
	var p NMIDeletePayload
	return json.Unmarshal(in.Payload, &p) == nil && p.Chargeback != ""
}

// These rows are emitted by customer cancellation admission. Their handler
// still rechecks the captured subscription, account ownership and relevance.
func isAcceptedCustomerCancel(in gen.BillingProviderIntent) bool {
	if in.Origin != string(OriginUser) || in.ID == uuid.Nil || in.MerchantID == uuid.Nil || in.SubscriptionID == nil || *in.SubscriptionID == uuid.Nil || in.PspID == nil || *in.PspID == uuid.Nil || in.Actor == nil {
		return false
	}
	if actor, err := uuid.Parse(*in.Actor); err != nil || actor == uuid.Nil {
		return false
	}
	switch in.IntentType {
	case TypeNMIDeleteSubscription, TypeCCBillCancelSubscription, TypeStripeCancelSubscription:
		return true
	default:
		return false
	}
}
