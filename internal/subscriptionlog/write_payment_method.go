package subscriptionlog

import (
	"context"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
)

// LinkImportedPaymentMethod binds a discovered card to an imported subscription
// that lacked a payment_method_id.
func LinkImportedPaymentMethod(ctx context.Context, q *gen.Queries, by Attribution, p gen.LinkImportedSubscriptionPaymentMethodParams) ([]gen.BillingSubscription, error) {
	return writeLockedWithFacts(ctx, q, p.MerchantID, []uuid.UUID{p.ID}, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.LinkImportedSubscriptionPaymentMethod(ctx, p)
	}, emitPaymentMethodUpdatedFact)
}

// LinkHydratedPaymentMethod binds a vault-hydrated card to a subscription on
// the same merchant, PSP, and customer.
func LinkHydratedPaymentMethod(ctx context.Context, q *gen.Queries, by Attribution, p gen.LinkHydratedSubscriptionPaymentMethodParams) ([]gen.BillingSubscription, error) {
	return writeLockedWithFacts(ctx, q, p.MerchantID, []uuid.UUID{p.ID}, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.LinkHydratedSubscriptionPaymentMethod(ctx, p)
	}, emitPaymentMethodUpdatedFact)
}

// SetStripePaymentMethod updates payment_method_id on the targeted Stripe
// subscriptions to match the card observed on Stripe.
func SetStripePaymentMethod(ctx context.Context, q *gen.Queries, by Attribution, p gen.SetStripeSubscriptionPaymentMethodParams) ([]gen.BillingSubscription, error) {
	return writeLockedWithFacts(ctx, q, p.MerchantID, p.Ids, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.SetStripeSubscriptionPaymentMethod(ctx, p)
	}, emitPaymentMethodUpdatedFact)
}

// ClearStripePaymentMethod detaches a removed Stripe payment method from the
// targeted subscriptions on that PSP.
func ClearStripePaymentMethod(ctx context.Context, q *gen.Queries, by Attribution, p gen.ClearStripePaymentMethodSubscriptionsParams) ([]gen.BillingSubscription, error) {
	return writeLockedWithFacts(ctx, q, p.MerchantID, p.Ids, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.ClearStripePaymentMethodSubscriptions(ctx, p)
	}, emitPaymentMethodUpdatedFact)
}
