package subscriptionlog

import (
	"context"

	"github.com/open-rails/openrails/internal/db/gen"
)

// SetTierGroup updates tier_group on the targeted subscriptions of a product
// when the product moves to another tier group.
func SetTierGroup(ctx context.Context, q *gen.Queries, by Attribution, p gen.SetSubscriptionsTierGroupParams) ([]gen.BillingSubscription, error) {
	return writeLocked(ctx, q, p.MerchantID, p.Ids, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.SetSubscriptionsTierGroup(ctx, p)
	})
}
