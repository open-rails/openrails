package subscriptionlog

import (
	"context"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
)

// LandImported bulk-inserts imported subscription rows from a merchant book.
func LandImported(ctx context.Context, q *gen.Queries, by Attribution, p gen.LandImportedSubscriptionsParams) ([]gen.BillingSubscription, error) {
	by.factKind = "import_landed"
	return writeLocked(ctx, q, p.MerchantID, nil, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.LandImportedSubscriptions(ctx, p)
	})
}

// EndUnread lands book-declared ends on target subscriptions that no provider
// read has settled.
func EndUnread(ctx context.Context, q *gen.Queries, targets []uuid.UUID, by Attribution, p gen.EndUnreadSubscriptionsParams) ([]gen.BillingSubscription, error) {
	by.factKind = "import_end_unread"
	return writeLocked(ctx, q, p.MerchantID, targets, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.EndUnreadSubscriptions(ctx, p)
	})
}

// ApplyPendingImportEnd applies a book's pending end metadata onto a
// subscription once its provider ends it.
func ApplyPendingImportEnd(ctx context.Context, q *gen.Queries, by Attribution, p gen.ApplyPendingImportEndParams) ([]gen.BillingSubscription, error) {
	return writeLocked(ctx, q, p.MerchantID, []uuid.UUID{p.ID}, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.ApplyPendingImportEnd(ctx, p)
	})
}

// FillImportedCancels backfills cancel reasons and unread ends from an import
// book on the target subscriptions.
func FillImportedCancels(ctx context.Context, q *gen.Queries, targets []uuid.UUID, by Attribution, p gen.FillImportedCancelsParams) ([]gen.BillingSubscription, error) {
	by.factKind = "import_fill_cancels"
	return writeIDsLocked(ctx, q, p.MerchantID, targets, by, func(q *gen.Queries) ([]uuid.UUID, error) {
		return q.FillImportedCancels(ctx, p)
	})
}

// FillImportedPrices backfills missing price_id values from an import book on
// the target subscriptions.
func FillImportedPrices(ctx context.Context, q *gen.Queries, targets []uuid.UUID, by Attribution, p gen.FillImportedPricesParams) ([]gen.BillingSubscription, error) {
	return writeLocked(ctx, q, p.MerchantID, targets, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.FillImportedPrices(ctx, p)
	})
}

// FillMissingImportedStarts backfills missing started_at values from an import
// book on the target subscriptions.
func FillMissingImportedStarts(ctx context.Context, q *gen.Queries, targets []uuid.UUID, by Attribution, p gen.FillMissingImportedStartsParams) ([]gen.BillingSubscription, error) {
	return writeLocked(ctx, q, p.MerchantID, targets, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.FillMissingImportedStarts(ctx, p)
	})
}

// ResolveImportedSchedule binds a charge-imported subscription to the provider
// schedule id discovered for it.
func ResolveImportedSchedule(ctx context.Context, q *gen.Queries, by Attribution, p gen.ResolveImportedScheduleParams) ([]gen.BillingSubscription, error) {
	by.factKind = "schedule_bound"
	return writeLocked(ctx, q, p.MerchantID, []uuid.UUID{p.ID}, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.ResolveImportedSchedule(ctx, p)
	})
}

// SoftDeleteBogusImported soft-deletes a provably bogus legacy-imported
// canceled NMI stub under lock.
func SoftDeleteBogusImported(ctx context.Context, q *gen.Queries, by Attribution, p gen.SoftDeleteBogusImportedSubscriptionParams) ([]gen.BillingSubscription, error) {
	return writeLocked(ctx, q, p.MerchantID, []uuid.UUID{p.ID}, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.SoftDeleteBogusImportedSubscription(ctx, p)
	})
}
