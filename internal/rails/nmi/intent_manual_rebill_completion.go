package nmi

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

func (h *ManualRebillHandler) retainDecline(ctx context.Context, in gen.BillingAction, refusal intents.RecurringDecline) error {
	return intents.NewStore(h.DB).RetainRecurringDecline(ctx, in, refusal)
}

func (h *ManualRebillHandler) lifecycle(d *db.DB) *subscriptions.SubscriptionLifecycleService {
	lifecycle := subscriptions.NewSubscriptionLifecycleService(d, catalog.NewProductService(d), catalog.NewPriceService(d), entitlements.NewEntitlementService(d, h.Clock), payments.NewPaymentService(d, h.Clock), h.Clock)
	lifecycle.SetConfig(h.Config)
	lifecycle.SetProviderCancelScheduler(h.DeferDelete)
	return lifecycle
}

func (h *ManualRebillHandler) finalizeSuccess(ctx context.Context, in gen.BillingAction, p subscriptions.ManualRebillPayload, receipt intents.CollectedReceipt) intents.Outcome {
	ctx = intents.PinIntentAddress(ctx, in)
	retained, err := intents.NewStore(h.DB).RetainCollectedReceipt(ctx, in, receipt)
	if err != nil {
		return intents.Ambiguous("retain rebill receipt before local completion: " + err.Error())
	}
	outcome := intents.Succeeded(map[string]any{"transaction_id": retained.TransactionID(), "rail": p.Rail, "verified_existing": true})
	if err := hitFailpoint(ctx, in, failpoint.BeforeComplete); err != nil {
		return intents.Ambiguous(err.Error())
	}
	ctx, cancel := intents.LedgerWriteContext(ctx)
	defer cancel()
	err = h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := h.DB.NewWithPgxTx(tx)
		sub, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, p.Renewal.SubscriptionID)
		if err != nil {
			return err
		}
		current, err := intents.NewStore(d).Get(ctx, in.ID)
		if err != nil {
			return err
		}
		if current.Status == intents.StatusSucceeded {
			return intents.NewStore(d).CompleteManualRebill(ctx, in, outcome, h.now())
		}
		if err := intents.RecordRebillAttempt(ctx, d, in, p, sub, payments.Attempt{Approved: true, TransactionID: retained.TransactionID()}, h.now()); err != nil {
			return err
		}
		lifecycle := h.lifecycle(d)
		params := &subscriptions.RenewMembershipParams{Prepared: &p.Renewal, PaymentMethodID: p.PaymentMethodID, Rail: models.Rail(p.Rail), RailSubscriptionID: p.RailSubscriptionID, TransactionID: retained.TransactionID(), Amount: p.Renewal.Amount, AmountProvided: true, Currency: p.Renewal.Currency}
		_, terminal := subscriptions.TerminalCancelReason(sub)
		movedOn, err := rebillMovedOn(ctx, d, h.Clock, sub, p, retained.TransactionID())
		if err != nil {
			return err
		}
		if movedOn {
			params.PaymentMetadata = map[string]any{"refund_review": subscriptions.LateChargeReview}
		}
		if terminal || movedOn {
			err = lifecycle.RecordConfirmedChargeWithoutRenewal(ctx, params)
		} else {
			err = lifecycle.RenewMembership(ctx, params)
		}
		if err != nil {
			return err
		}
		return intents.NewStore(d).CompleteManualRebill(ctx, in, outcome, h.now())
	})
	if err != nil {
		return intents.Ambiguous("rebill paid; local completion will resume from retained receipt: " + err.Error())
	}
	return outcome
}

// rebillMovedOn reports whether sub left the period the rebill charged, as
// the engine's renewal judges it: it is neither still due at the rebill's
// boundary on its price nor renewed by this charge.
func rebillMovedOn(ctx context.Context, d *db.DB, clock clockwork.Clock, sub *models.Subscription, p subscriptions.ManualRebillPayload, transaction string) (bool, error) {
	t := p.Renewal
	if sub.CurrentPeriodEndsAt == nil {
		return true, nil
	}
	if sub.CurrentPeriodEndsAt.Equal(t.PeriodStart) && sub.PriceID == t.FromPriceID && sub.ProductID == t.FromProductID {
		return false, nil
	}
	if !sub.CurrentPeriodEndsAt.Equal(t.PeriodEnd) || sub.PriceID != t.PriceID || sub.ProductID != t.ProductID {
		return true, nil
	}
	// Renewed to the rebill's end: by this charge, or another paid it.
	_, err := payments.NewPaymentService(d, clock).GetByPSPTransactionID(ctx, models.Rail(p.Rail), transaction)
	if db.IsNotFound(err) {
		return true, nil
	}
	return false, err
}

func (h *ManualRebillHandler) finalizeDecline(ctx context.Context, in gen.BillingAction, p subscriptions.ManualRebillPayload) intents.Outcome {
	ctx = intents.PinIntentAddress(ctx, in)
	refusal, found, err := intents.LoadRecurringDecline(in)
	if err != nil || !found {
		return intents.Ambiguous("rebill has no valid retained refusal")
	}
	if err := hitFailpoint(ctx, in, failpoint.BeforeComplete); err != nil {
		return intents.Ambiguous(err.Error())
	}
	code := fmt.Sprint(refusal.ResponseCode)
	answer := refusal.Evidence()
	outcome := intents.TerminalWithEvidence("rebill declined", map[string]any{"declined": true, "response_code": refusal.ResponseCode})
	ctx, cancel := intents.LedgerWriteContext(ctx)
	defer cancel()
	err = h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := h.DB.NewWithPgxTx(tx)
		sub, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, p.Renewal.SubscriptionID)
		if err != nil {
			return err
		}
		current, err := intents.NewStore(d).Get(ctx, in.ID)
		if err != nil {
			return err
		}
		if current.Status == intents.StatusFailedTerminal {
			return intents.NewStore(d).CompleteManualRebill(ctx, in, outcome, h.now())
		}
		if err := intents.RecordRebillAttempt(ctx, d, in, p, sub, payments.Attempt{Answer: answer, TransactionID: refusal.Reference}, h.now()); err != nil {
			return err
		}
		c, _, err := subscriptions.LockCase(ctx, d, sub)
		if err != nil {
			return err
		}
		failures := c.Declines
		// A stale refusal is still forensic evidence, but cannot dunn a later
		// period or overwrite a recovery observed while this attempt ran.
		if (sub.Status == models.StatusPastDue || sub.Status == models.StatusAwaitingMethod) && sub.CurrentPeriodEndsAt != nil && sub.CurrentPeriodEndsAt.Equal(p.Renewal.PeriodStart) && failures == p.FailureCount {
			verdict := decline.ClassifyEvidence(answer)
			action := verdict.Action
			certainty := ""
			if action == decline.NonRecoverable {
				certainty = collection.CertaintyNonRetryableDecline
			}
			blocked := ""
			if gate := destructive.New(d).Check(ctx, in.MerchantID); !gate.Allowed {
				blocked = gate.Reason
			}
			reason := "rebill declined"
			err = h.lifecycle(d).FailMembership(ctx, &subscriptions.FailMembershipParams{Rail: models.Rail(p.Rail), SubscriptionID: &p.Renewal.SubscriptionID, FailureID: in.ID, FailureCode: &code, FailureReason: &reason, Classified: &verdict, Decline: action, AttemptRecorded: true, TerminalCertainty: certainty, TerminalBlocked: blocked, DeclinedAt: refusal.At})
			if err != nil {
				return err
			}
		}
		return intents.NewStore(d).CompleteManualRebill(ctx, in, outcome, h.now())
	})
	if err != nil {
		return intents.Ambiguous("rebill refused; local completion will resume: " + err.Error())
	}
	return outcome
}

func (h *ManualRebillHandler) finalizeNotExecuted(ctx context.Context, in gen.BillingAction, p subscriptions.ManualRebillPayload, reason string) intents.Outcome {
	ctx = intents.PinIntentAddress(ctx, in)
	outcome := intents.TerminalWithEvidence(reason, map[string]any{"declined": false, "not_executed": true})
	ctx, cancel := intents.LedgerWriteContext(ctx)
	defer cancel()
	err := h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := h.DB.NewWithPgxTx(tx)
		if _, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, p.Renewal.SubscriptionID); err != nil {
			return err
		}
		return intents.NewStore(d).CompleteManualRebill(ctx, in, outcome, h.now())
	})
	if err != nil {
		return intents.Ambiguous("cannot release accepted rebill: " + err.Error())
	}
	return outcome
}
