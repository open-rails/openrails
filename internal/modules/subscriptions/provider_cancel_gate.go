package subscriptions

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/findings"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments/rails"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// ErrProviderCancelHeld refuses a staff cancel that needs the provider's
// billing schedule deleted while destructive provider actions are disarmed:
// the local row would say canceled while the provider kept charging.
var ErrProviderCancelHeld = apperr.New(http.StatusConflict, billing.CodeProviderCancelHeld,
	"cancellation needs the provider's billing schedule deleted and destructive provider actions are not armed for this merchant; an operator has been notified")

// ErrPaymentMethodSameVault refuses repointing an NMI subscription at another
// card of the vault it already bills: NMI charges the vault's primary card.
var ErrPaymentMethodSameVault = apperr.New(http.StatusConflict, billing.CodePaymentMethodSameVault,
	"this card is stored in the same provider vault the subscription already bills; save it as a new payment method to use it")

// ProviderCancelHeldFindingType is the operator finding a held cancel raises,
// one per subscription.
const ProviderCancelHeldFindingType = "life.provider_cancel.held"

// NeedsProviderScheduleDelete reports whether canceling sub must delete a
// provider-owned NMI billing schedule.
func NeedsProviderScheduleDelete(sub *models.Subscription) bool {
	return sub != nil && sub.CollectionPolicy != models.CollectionPolicyEngine && rails.IsNMI(sub.Rail) && sub.RailSubscriptionID != ""
}

// needsArmedProviderStop reports whether canceling sub queues a destructive
// stop of a schedule the provider bills on its own (an NMI delete or a CCBill
// cancel).
func needsArmedProviderStop(sub *models.Subscription) bool {
	return NeedsProviderScheduleDelete(sub) || (sub != nil && sub.Rail == models.RailCCBill && sub.CollectionPolicy != models.CollectionPolicyEngine && sub.RailSubscriptionID != "")
}

// HeldStop is why a staff cancel lands now while its provider stop waits for
// the operator's arming; "" refuses the cancel instead.
type HeldStop string

const (
	HeldStopAccountDeletion HeldStop = "account_deletion"
	HeldStopDunning         HeldStop = "stop_dunning"
	// HeldStopDuplicate: a person approved canceling a subscription that bills
	// its customer a second time for a product.
	HeldStopDuplicate HeldStop = "duplicate"
)

// RequireProviderCancelArmed admits a staff cancel of sub. A cancel that
// needs a provider schedule stop while the merchant is disarmed raises the
// held finding and is refused, unless hold names why it lands anyway: then
// it is canceled locally now and its stop waits for the operator's arming
// (held=true). A customer's own cancel is not gated here and never spends
// the customer card-removal budget.
func RequireProviderCancelArmed(ctx context.Context, d *db.DB, sub *models.Subscription, hold HeldStop) (held bool, err error) {
	if !needsArmedProviderStop(sub) {
		return false, nil
	}
	verdict := destructive.New(d).CheckMerchant(ctx, sub.MerchantID)
	if verdict.Allowed {
		return false, nil
	}
	if err := raiseProviderCancelHeld(ctx, d, sub, verdict.Reason, hold); err != nil {
		return false, err
	}
	if hold != "" {
		return true, nil
	}
	return false, ErrProviderCancelHeld
}

func raiseProviderCancelHeld(ctx context.Context, d *db.DB, sub *models.Subscription, reason string, hold HeldStop) error {
	accountDeletion := hold != ""
	evidence, err := json.Marshal(map[string]any{
		"subscription_id":      billing.SubscriptionID(sub.ID).String(),
		"customer_id":          sub.CustomerID.String(),
		"rail":                 string(sub.Rail),
		"rail_subscription_id": sub.RailSubscriptionID,
		"account_deletion":     accountDeletion,
		"held_for":             string(hold),
		"gate":                 reason,
	})
	if err != nil {
		return err
	}
	action := "Staff asked to cancel a provider-billed subscription while destructive provider actions are disarmed; the provider schedule still bills. Arm destructive actions for this merchant, then cancel again."
	switch hold {
	case HeldStopDuplicate:
		action = "A duplicate subscription was canceled; it is canceled locally but its provider schedule still bills until destructive provider actions are armed for this merchant (the held delete then runs)."
	case HeldStopAccountDeletion, HeldStopDunning:
		action = "An account was deleted; its subscription is canceled locally but the provider schedule still bills until destructive provider actions are armed for this merchant (the held delete then runs)."
	}
	ctx = merchant.WithID(ctx, billing.MerchantID(sub.MerchantID))
	return d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := findings.Raise(ctx, db.NewWithPgxTx(d.Log, tx).Gen(ctx), findings.Observation{
			MerchantID: sub.MerchantID, FindingType: ProviderCancelHeldFindingType, SubjectKey: sub.ID.String(),
			Status: "requires_review", RecommendedAction: &action, Evidence: evidence,
		})
		if err != nil {
			return fmt.Errorf("raise %s finding: %w", ProviderCancelHeldFindingType, err)
		}
		return nil
	})
}

// resolveProviderCancelHeld clears the subscription from the held-cancel
// finding once a cancel with its provider delete is accepted.
func resolveProviderCancelHeld(ctx context.Context, d *db.DB, sub *models.Subscription) error {
	_, err := findings.Clear(ctx, d.Gen(ctx), sub.MerchantID, ProviderCancelHeldFindingType, sub.ID.String())
	return err
}
