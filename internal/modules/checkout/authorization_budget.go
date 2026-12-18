package checkout

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/invoices/usage"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

type authorizationBudgetSpent struct{ until time.Time }

func (e *authorizationBudgetSpent) Error() string { return "card authorization retry budget spent" }

func authorizationRetryAt(ctx context.Context, q *gen.Queries, merchant, invoice, method, exclude uuid.UUID, now time.Time) (time.Time, error) {
	if invoice == uuid.Nil {
		return time.Time{}, nil
	}
	sends, err := q.ListInvoiceAuthorizations(ctx, gen.ListInvoiceAuthorizationsParams{
		MerchantID: merchant, InvoiceID: invoice, PaymentMethodID: method, ExcludeActionID: exclude,
	})
	if err != nil {
		return time.Time{}, err
	}
	return collection.AuthorizationRetryAt(sends, now), nil
}

// Check this under the payable lock in the transaction writing the first
// submission marker. A spent budget rolls the marker back, and a replay uses
// the existing authorization identity.
func checkAuthorizationBudget(ctx context.Context, q *gen.Queries, action gen.BillingAction, invoice, method uuid.UUID, now time.Time) error {
	until, err := authorizationRetryAt(ctx, q, action.MerchantID, invoice, method, action.ID, now)
	if err != nil {
		return err
	}
	if !until.IsZero() {
		return &authorizationBudgetSpent{until: until}
	}
	return nil
}

func (h *InvoiceCollectionHandler) budgetDeferred(ctx context.Context, in gen.BillingAction, p intents.InvoiceCollectionPayload, spent *authorizationBudgetSpent) intents.Outcome {
	if p.Initiator == charge.InitiatorCustomer {
		return h.finalizeNotExecuted(ctx, in, p, "not_executed", spent.Error())
	}
	now := h.now()
	outcome := intents.TerminalWithEvidence(spent.Error(), map[string]any{"not_executed": true, "not_executed_code": "not_executed"})
	err := h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := h.DB.NewWithPgxTx(tx)
		q := d.Gen(ctx)
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: in.MerchantID, ID: p.CustomerID}); err != nil {
			return err
		}
		row, err := q.LockInvoice(ctx, gen.LockInvoiceParams{MerchantID: in.MerchantID, ID: p.InvoiceID})
		if err != nil {
			return err
		}
		complete := func() error { return intents.NewStore(d).CompleteInvoiceCollection(ctx, in, outcome, now) }
		owned := collectionLive(row, in.ID)
		if row.Status != string(billing.InvoiceOpen) || collectible(row) != p.Amount ||
			(!owned && (row.PaymentStatus == string(billing.PaymentIntentProcessing) || row.PaymentStatus == string(billing.PaymentIntentRequiresAction))) {
			return complete()
		}
		// Bind even if no send was made so the next scheduled collection
		// gets the next ordinal and an independent provider identity.
		if !owned {
			if err := usage.StartCollection(ctx, d, row, in.ID, p.Instrument.PSPID, p.PaymentMethodID, p.Amount, now); err != nil {
				return err
			}
		}
		if err := deferInvoiceAuthorizationRetry(ctx, d, row, in.ID, spent.until, now); err != nil {
			return err
		}
		if err := ledger.ResolveWonReopened(ctx, d, in.MerchantID, p.InvoiceID, h.Clock); err != nil {
			return err
		}
		return complete()
	})
	if err != nil {
		return intents.Parked("schedule the invoice after its authorization limit: " + err.Error())
	}
	return outcome
}

func deferInvoiceAuthorizationRetry(ctx context.Context, d *db.DB, row gen.BillingInvoice, action uuid.UUID, retryAt, now time.Time) error {
	c, scheduled := collection.CaseOf(row)
	if !scheduled || c.Wait == collection.WaitPaymentMethod {
		return usage.EndCollection(ctx, d, row.MerchantID, row.ID, action, nil, now)
	}
	policy, _, err := subscriptions.DunningPolicyAndTimezone(ctx, d)
	if err != nil {
		return err
	}
	exhausted, err := c.LimitAuthorizationRetry(policy, retryAt)
	if err != nil {
		return err
	}
	if err := usage.EndCollection(ctx, d, row.MerchantID, row.ID, action, c.NextAttemptAt, now); err != nil {
		return err
	}
	if err := subscriptions.SaveCase(ctx, d, row.MerchantID, c, now); err != nil || !exhausted {
		return err
	}
	current, err := d.Gen(ctx).GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: row.MerchantID, ID: row.ID})
	if err != nil {
		return err
	}
	_, err = usage.MarkUncollectible(ctx, d, current, now)
	return err
}

func (h *SubscriptionCollectionHandler) budgetDeferred(ctx context.Context, in gen.BillingAction, p subscriptions.SubscriptionCollectionPayload, spent *authorizationBudgetSpent) intents.Outcome {
	if p.Initiator == charge.InitiatorCustomer {
		return h.completeNotExecuted(ctx, in, p, "not_executed", spent.Error())
	}
	outcome := intents.TerminalWithEvidence(spent.Error(), map[string]any{"not_executed": true, "not_executed_code": "not_executed"})
	var exhausted bool
	return h.completionWithFollowUp(ctx, in, p, outcome, func(ctx context.Context, d *db.DB, sub *models.Subscription, current gen.BillingAction) error {
		if sub.CancelAtPeriodEnd || sub.CurrentPeriodEndsAt == nil || !sub.CurrentPeriodEndsAt.Equal(p.PreviousPeriodEnd) {
			return nil
		}
		c, ok, err := subscriptions.LockCase(ctx, d, sub)
		if err != nil || !ok {
			return err
		}
		if c.Wait == collection.WaitPaymentMethod {
			return h.renewalInvoiceUnpaid(ctx, d, current, p, billing.DeclineReason("try_again_later").Failure())
		}
		policy, _, err := subscriptions.DunningPolicyAndTimezone(ctx, d)
		if err != nil {
			return err
		}
		exhausted, err = c.LimitAuthorizationRetry(policy, spent.until)
		if err != nil {
			return err
		}
		if err := h.renewalInvoiceUnpaid(ctx, d, current, p, billing.DeclineReason("try_again_later").Failure()); err != nil {
			return err
		}
		now := h.now()
		outcome.Evidence["authorization_retry_at"] = spent.until.UTC().Format(time.RFC3339Nano)
		outcome.Evidence["authorization_deferred_at"] = now.UTC().Format(time.RFC3339Nano)
		if exhausted {
			c.Wait, c.EndsAt = collection.WaitHeld, &now
		}
		return subscriptions.SaveCase(ctx, d, in.MerchantID, c, now)
	}, func(ctx context.Context, d *db.DB, sub *models.Subscription, _ gen.BillingAction) error {
		if !exhausted {
			return nil
		}
		_, err := h.lifecycle(d).ApplyDueEnd(ctx, d, sub.ID, subscriptions.EndAuthorizationBudget)
		return err
	})
}
