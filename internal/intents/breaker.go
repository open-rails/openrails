package intents

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
)

// TypeNMIVaultDiscard removes the NMI vault a declined card left.
const TypeNMIVaultDiscard = "nmi_vault_discard"

// irreversibleIntentTypes are the provider writes OpenRails cannot undo: a
// subscription stopped at its provider, a vaulted card deleted, money
// refunded. The destructive-action breaker holds each at execution while its
// scope is tripped, and counts one no admitted action spent for.
// billing.actions.irreversible is a generated column mirroring this
// set and indexed by actions_irreversible_idx.
var irreversibleIntentTypes = []string{
	TypeMethodDelete,
	TypeNMIScheduleTakeover,
	TypeNMIVaultDiscard,
	TypeProviderCancel,
	TypeRefund,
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

// armedIntentTypes are the external provider write types the merchant's
// destructive arming can hold: irreversible external provider cancels,
// deletes, and refunds convergence and operators queue. Stripe cancels use
// reversible cancel_at_period_end while active and are excluded by
// isArmedIntent.
var armedIntentTypes = map[string]struct{}{
	TypeNMIScheduleTakeover: {},
	TypeProviderCancel:      {},
	TypeMethodDelete:        {},
	TypeRefund:              {},
}

// isArmedIntent reports whether the merchant's destructive arming applies to
// in. Reversible Stripe cancel_at_period_end updates on a live subscription do
// not wait on destructive arming; immediate Stripe DELETEs (unlinked schedule,
// already-ended or delinquent subscription), other provider cancels, deletes,
// takeovers, and refunds do.
func isArmedIntent(in gen.BillingAction) bool {
	switch in.IntentType {
	case TypeMethodDelete, TypeNMIScheduleTakeover, TypeRefund:
		return true
	case TypeProviderCancel:
		if in.Rail != string(models.RailStripe) {
			return true
		}
		return !isReversibleStripeCancel(in)
	default:
		return false
	}
}

// isReversibleStripeCancel reports whether in is a Stripe provider_cancel
// statically known to issue a reversible cancel_at_period_end update on a
// linked subscription.
func isReversibleStripeCancel(in gen.BillingAction) bool {
	if in.Rail != string(models.RailStripe) || in.SubscriptionID == nil || *in.SubscriptionID == uuid.Nil {
		return false
	}
	var p StripeCancelPayload
	if err := json.Unmarshal(in.Payload, &p); err != nil {
		return false
	}
	return p.Reversible
}

// WaitsOnArmingForImmediateDelete reports whether an immediate destructive
// provider DELETE for in must wait on destructive_armed (i.e. not exempted by
// customer self-cancel, chargeback stop, or explicit single-action destructive
// approval).
func WaitsOnArmingForImmediateDelete(in gen.BillingAction) bool {
	return !isAcceptedCustomerCancel(in) && !isChargebackStop(in) && !isApprovedDestructiveAction(in)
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
func spentAtAdmission(in gen.BillingAction) bool {
	return in.DestructiveActionID != nil || in.Origin == string(OriginUser)
}

// isCardRetentionAction reports an automated card-retention or merchant-purge
// method_delete action, which draws on the retention-only breaker class rather
// than the shared destructive-action breaker.
func isCardRetentionAction(in gen.BillingAction) bool {
	if in.IntentType != TypeMethodDelete || in.Origin != string(OriginSystem) || in.Actor == nil {
		return false
	}
	return *in.Actor == "openrails:automation|"+destructive.RetentionSource || *in.Actor == "openrails:automation|merchant_purge"
}

// writeSpend is the breaker's view of an irreversible write at execution. An
// approved system write is its approver's: they cannot reset a trip it opens.
func writeSpend(in gen.BillingAction) destructive.Spend {
	class := destructive.Actions
	switch {
	case in.IntentType == TypeNMIVaultDiscard:
		class = destructive.DeclineCleanup
	case isCardRetentionAction(in):
		class = destructive.CardRetention
	}
	actor, approved := approverOf(in)
	if !approved {
		actor = destructive.Actor{Issuer: "openrails:" + in.Origin, ID: in.IntentType}
	}
	return destructive.Spend{MerchantID: in.MerchantID, Class: class, Units: 1,
		Actor: actor, Kind: in.IntentType, Target: "provider_intent:" + in.ID.String()}
}

// approverOf is the person whose approval made a system write theirs, read
// from approved_by (the history's staff:<invoker key>): issuer|id for a
// foreign invoker, the deployment's own issuer left unnamed otherwise.
func approverOf(in gen.BillingAction) (destructive.Actor, bool) {
	if in.ApprovedBy == nil {
		return destructive.Actor{}, false
	}
	key, ok := strings.CutPrefix(*in.ApprovedBy, "staff:")
	if !ok || strings.TrimSpace(key) == "" {
		return destructive.Actor{}, false
	}
	if issuer, id, foreign := strings.Cut(key, "|"); foreign && issuer != "" && id != "" {
		return destructive.Actor{Issuer: issuer, ID: id}, true
	}
	return destructive.Actor{Issuer: destructive.UnqualifiedActorIssuer, ID: key}, true
}

// isChargebackStop is the NMI delete of a schedule whose charge a provider's
// notice charged back (payment protection, NMIDeletePayload.Chargeback).
func isChargebackStop(in gen.BillingAction) bool {
	if in.Origin != string(OriginProvider) || in.IntentType != TypeProviderCancel || in.Rail != string(models.RailNMI) || in.SubscriptionID == nil {
		return false
	}
	var p NMIDeletePayload
	return json.Unmarshal(in.Payload, &p) == nil && p.Chargeback != ""
}

// These rows are emitted by customer cancellation admission. Their handler
// still rechecks the captured subscription, account ownership and relevance.
func isAcceptedCustomerCancel(in gen.BillingAction) bool {
	if in.Origin != string(OriginUser) || in.ID == uuid.Nil || in.MerchantID == uuid.Nil || in.SubscriptionID == nil || *in.SubscriptionID == uuid.Nil || in.PspID == nil || *in.PspID == uuid.Nil || in.Actor == nil {
		return false
	}
	if actor, err := uuid.Parse(*in.Actor); err != nil || actor == uuid.Nil {
		return false
	}
	return in.IntentType == TypeProviderCancel
}

// MarkSent records, in the breaker's transaction and under its lock, that
// the claim holding attempt goes to the provider: the breaker counts it from
// then. A claim that lost the intent, or whose attempt is already marked,
// marks nothing.
func (s *Store) MarkSent(ctx context.Context, in gen.BillingAction) error {
	token, err := ClaimTokenForRow(ctx, in)
	if err != nil {
		return err
	}
	rows, err := s.db.Gen(ctx).MarkActionSent(ctx, gen.MarkActionSentParams{MerchantID: in.MerchantID, ID: in.ID, Attempt: in.Attempts, ClaimToken: token})
	if err != nil {
		return err
	}
	if rows != 1 {
		return fmt.Errorf("intents: attempt %d of %s is no longer in flight: %w", in.Attempts, in.ID, ErrClaimLost)
	}
	return nil
}
