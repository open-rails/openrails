package subscriptionlog

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
)

// Create inserts a new subscription row and records its creation through Changed.
func Create(ctx context.Context, q *gen.Queries, by Attribution, p gen.CreateSubscriptionParams) (gen.BillingSubscription, error) {
	rows, err := writeLocked(ctx, q, p.MerchantID, nil, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		row, err := q.CreateSubscription(ctx, p)
		if err != nil {
			return nil, err
		}
		return []gen.BillingSubscription{row}, nil
	})
	if err != nil || len(rows) == 0 {
		return gen.BillingSubscription{}, err
	}
	return rows[0], nil
}

// UpdateAt updates a subscription against its expected row_version and records
// all lifecycle, billing, MRR, host-event, and renewal side effects.
func UpdateAt(ctx context.Context, q *gen.Queries, by Attribution, p gen.UpdateSubscriptionAtParams) ([]gen.BillingSubscription, error) {
	return writeLocked(ctx, q, p.MerchantID, []uuid.UUID{p.ID}, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.UpdateSubscriptionAt(ctx, p)
	})
}

// SettleBookEnd shortens an ended or period-end-canceled subscription's access
// boundary to its provider-confirmed paid-through instant.
func SettleBookEnd(ctx context.Context, q *gen.Queries, by Attribution, p gen.SettleBookEndParams) ([]gen.BillingSubscription, error) {
	return writeLocked(ctx, q, p.MerchantID, []uuid.UUID{p.ID}, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.SettleBookEnd(ctx, p)
	})
}

// MarkProviderEnded transitions a period-end-canceled subscription to ended
// immediately before its provider deletes it.
func MarkProviderEnded(ctx context.Context, q *gen.Queries, by Attribution, p gen.MarkSubscriptionProviderEndedParams) ([]gen.BillingSubscription, error) {
	return writeLocked(ctx, q, p.MerchantID, []uuid.UUID{p.ID}, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.MarkSubscriptionProviderEnded(ctx, p)
	})
}

// EndCanceledAccess immediately ends an already-canceled subscription when
// staff revokes its remaining access window.
func EndCanceledAccess(ctx context.Context, q *gen.Queries, by Attribution, p gen.EndCanceledSubscriptionAccessParams) ([]gen.BillingSubscription, error) {
	by.factKind = "end_canceled_access"
	return writeLocked(ctx, q, p.MerchantID, []uuid.UUID{p.ID}, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.EndCanceledSubscriptionAccess(ctx, p)
	})
}

// SetPendingChange schedules or clears a subscription's pending plan/quantity
// change.
//
// Non-lifecycle metadata write: SetPendingChange updates pending_* columns and
// inserts its own subscription_changes ('pending_change') row in SQL. It
// intentionally bypasses writeLocked/Changed because no status, active price,
// MRR, host-event, or open-renewal state changes until the scheduled change
// takes effect.
func SetPendingChange(ctx context.Context, q *gen.Queries, p gen.SetPendingChangeParams) (uuid.UUID, error) {
	var changeID uuid.UUID
	err := db.Atomic(ctx, q, func(q *gen.Queries) error {
		id, err := q.SetPendingChange(ctx, p)
		if err != nil {
			return err
		}
		changeID = id
		if shouldSkipFactDualEmit(ctx) {
			return nil
		}
		factType := FactScheduledChangeCanceled
		dedupeKey := "pending_cancel:" + id.String()
		payload := map[string]any{
			"decision": p.Decision,
		}
		if p.PriceID != nil {
			factType = FactScheduledChangeSet
			dedupeKey = "pending_set:" + id.String()
			payload = map[string]any{
				"price_id":     p.PriceID,
				"quantity":     p.Quantity,
				"effective_at": utcPtr(p.EffectiveAt),
				"created_at":   p.Now.UTC(),
				"decision":     p.Decision,
			}
		}
		if err := AppendFact(ctx, q, FactParams{
			MerchantID:     p.MerchantID,
			SubscriptionID: p.SubscriptionID,
			FactType:       factType,
			EffectiveAt:    p.Now.UTC(),
			ObservedAt:     p.Now.UTC(),
			DedupeKey:      dedupeKey,
			Source:         NormalizeFactSource(derefStr(p.Origin), "api"),
			Actor:          derefStr(p.Actor),
			Executor:       derefStr(p.Executor),
			OperationID:    p.OperationID,
			Reason:         derefStr(p.Reason),
			PriceID:        p.PriceID,
			Payload:        payload,
		}); err != nil {
			return fmt.Errorf("append %s fact for %s: %w", factType, p.SubscriptionID, err)
		}
		return nil
	})
	return changeID, err
}

// SetTierChangeReceipt records a confirmed Solana plan-change receipt on the
// subscription it replaced.
func SetTierChangeReceipt(ctx context.Context, q *gen.Queries, by Attribution, p gen.SetSubscriptionTierChangeReceiptParams) ([]gen.BillingSubscription, error) {
	return writeLocked(ctx, q, p.MerchantID, []uuid.UUID{p.ID}, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.SetSubscriptionTierChangeReceipt(ctx, p)
	})
}

// SetCheckout links a subscription to the checkout session of its initial invoice.
func SetCheckout(ctx context.Context, q *gen.Queries, by Attribution, p gen.SetSubscriptionCheckoutParams) ([]gen.BillingSubscription, error) {
	return writeLocked(ctx, q, p.MerchantID, []uuid.UUID{p.ID}, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.SetSubscriptionCheckout(ctx, p)
	})
}

// InheritCheckout copies checkout_session_id from a predecessor subscription
// onto its successor.
func InheritCheckout(ctx context.Context, q *gen.Queries, by Attribution, p gen.InheritSubscriptionCheckoutParams) ([]gen.BillingSubscription, error) {
	return writeLocked(ctx, q, p.MerchantID, []uuid.UUID{p.ID}, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.InheritSubscriptionCheckout(ctx, p)
	})
}
