package subscriptionlog

import (
	"context"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
)

// LandImported bulk-inserts imported subscription rows from a merchant book.
func LandImported(ctx context.Context, q *gen.Queries, by Attribution, p gen.LandImportedSubscriptionsParams) ([]gen.BillingSubscription, error) {
	return writeLockedWithFacts(ctx, q, p.MerchantID, nil, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.LandImportedSubscriptions(ctx, p)
	}, emitImportDeclaredFact)
}

// FillImportedPrices backfills missing price_id values from an import book on
// the target subscriptions.
func FillImportedPrices(ctx context.Context, q *gen.Queries, targets []uuid.UUID, by Attribution, p gen.FillImportedPricesParams) ([]gen.BillingSubscription, error) {
	return writeLockedWithFacts(ctx, q, p.MerchantID, targets, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.FillImportedPrices(ctx, p)
	}, emitPriceBackfillFact)
}

// FillMissingImportedStarts backfills missing started_at values from an import
// book on the target subscriptions.
func FillMissingImportedStarts(ctx context.Context, q *gen.Queries, targets []uuid.UUID, by Attribution, p gen.FillMissingImportedStartsParams) ([]gen.BillingSubscription, error) {
	return writeLockedWithFacts(ctx, q, p.MerchantID, targets, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.FillMissingImportedStarts(ctx, p)
	}, emitStartedAtFact)
}

// ResolveImportedSchedule binds a charge-imported subscription to the provider
// schedule id discovered for it.
func ResolveImportedSchedule(ctx context.Context, q *gen.Queries, by Attribution, p gen.ResolveImportedScheduleParams) ([]gen.BillingSubscription, error) {
	return writeLockedWithFacts(ctx, q, p.MerchantID, []uuid.UUID{p.ID}, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.ResolveImportedSchedule(ctx, p)
	}, emitScheduleBoundFact)
}

// SoftDeleteBogusImported soft-deletes a provably bogus legacy-imported
// canceled NMI stub under lock.
func SoftDeleteBogusImported(ctx context.Context, q *gen.Queries, by Attribution, p gen.SoftDeleteBogusImportedSubscriptionParams) ([]gen.BillingSubscription, error) {
	return writeLockedWithFacts(ctx, q, p.MerchantID, []uuid.UUID{p.ID}, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.SoftDeleteBogusImportedSubscription(ctx, p)
	}, emitPrunedFact)
}
