package subscriptionlog

import (
	"context"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
)

// PruneSoftDelete soft-deletes an excess or wrong-account subscription row and
// records the deletion through Changed.
func PruneSoftDelete(ctx context.Context, q *gen.Queries, by Attribution, p gen.PruneSoftDeleteSubscriptionByIDParams) ([]gen.BillingSubscription, error) {
	return writeLockedWithFacts(ctx, q, p.MerchantID, []uuid.UUID{p.ID}, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.PruneSoftDeleteSubscriptionByID(ctx, p)
	}, emitPrunedFact)
}

// PurgeMerchant hard-deletes all billing.subscriptions rows belonging to a
// merchant being permanently purged.
//
// Non-lifecycle hard-purge write: called only during permanent merchant
// deletion after dependent tables are purged. It intentionally bypasses
// writeLocked/Changed because no change log, MRR, host-event, or renewal
// records should be emitted for a deleted merchant.
func PurgeMerchant(ctx context.Context, q *gen.Queries, merchantID uuid.UUID) error {
	return q.PurgeMerchantRowsSubscriptions(ctx, merchantID)
}
