package subscriptionlog

import (
	"context"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
)

// WithSkipFactDualEmit marks ctx so subscriptionlog.Create skips dual-emitting
// an opening_agreement fact when the caller appends explicit opening facts
// before reprojecting.
func WithSkipFactDualEmit(ctx context.Context) context.Context {
	return withSkipFactDualEmit(ctx)
}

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

// SetConsolidateWithUsage toggles consolidate_with_usage on an engine-owned
// subscription.
func SetConsolidateWithUsage(ctx context.Context, q *gen.Queries, by Attribution, p gen.UpdateSubscriptionConsolidateWithUsageParams) ([]gen.BillingSubscription, error) {
	return writeLocked(ctx, q, p.MerchantID, []uuid.UUID{p.ID}, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.UpdateSubscriptionConsolidateWithUsage(ctx, p)
	})
}
