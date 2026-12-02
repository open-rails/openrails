package intents

import (
	"context"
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
// refunded. The runner gates every send and counts each logical intent once.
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

// IrreversibleIntentTypes lists operations that may wait under a breaker hold.
func IrreversibleIntentTypes() []string { return slices.Clone(irreversibleIntentTypes) }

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

// ExternalWriteActor uses the verified principal that initiated an intent.
func ExternalWriteActor(ctx context.Context, in gen.BillingProviderIntent) destructive.Actor {
	var credential string
	if in.Credential != nil {
		credential = *in.Credential
	}
	if in.ApprovedBy != nil && in.OriginatorIssuer != nil && in.OriginatorID != nil {
		return destructive.Actor{Issuer: *in.OriginatorIssuer, ID: *in.OriginatorID, Credential: credential}
	}
	if action, ok := destructive.ActionFromContext(ctx); ok && in.DestructiveActionID != nil && action.ID == *in.DestructiveActionID {
		return action.Actor
	}
	if in.OriginatorIssuer != nil && in.OriginatorID != nil {
		return destructive.Actor{Issuer: *in.OriginatorIssuer, ID: *in.OriginatorID, Credential: credential}
	}
	if in.Actor != nil && *in.Actor != "" {
		return destructive.Actor{Issuer: destructive.UnqualifiedActorIssuer, ID: *in.Actor, Credential: credential}
	}
	return destructive.Actor{Issuer: "openrails:" + in.Origin, ID: in.IntentType}
}

func writeSpend(ctx context.Context, in gen.BillingProviderIntent) destructive.Spend {
	class := destructive.Actions
	if in.IntentType == TypeNMIVaultDiscard {
		class = destructive.DeclineCleanup
	}
	return destructive.Spend{MerchantID: in.MerchantID, Class: class, Units: 1,
		Actor: ExternalWriteActor(ctx, in), Kind: in.IntentType, Target: "provider_intent:" + in.ID.String()}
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
