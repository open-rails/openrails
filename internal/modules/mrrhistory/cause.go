package mrrhistory

import (
	"context"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
)

// RecoverCause gives a subscription's MRR row, and the movements and lines
// its end wrote, the cause a later source recorded where theirs was unknown;
// nothing else of them changes.
func RecoverCause(ctx context.Context, q *gen.Queries, merchant, subscription uuid.UUID, cause string) error {
	return q.RecoverMRRCause(ctx, gen.RecoverMRRCauseParams{MerchantID: merchant, SubscriptionID: subscription, Cause: cause})
}
