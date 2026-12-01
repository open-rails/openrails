// Package accesslog writes what a write of access windows changed, in its
// transaction: their revenue schedules follow their ends (books), and a window
// revoked or deleted releases the ownership claims it held. Every writer of
// billing.product_access calls Changed with the windows it wrote; a merchant
// archive restore writes rows as archived and calls none of it.
package accesslog

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/money/books"
)

// Changed records what a write of the access windows changed.
func Changed(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, access []uuid.UUID) error {
	if len(access) == 0 {
		return nil
	}
	if err := books.SyncAccessEnds(ctx, q, merchantID, access); err != nil {
		return err
	}
	if err := q.ReleaseEndedAccessClaims(ctx, gen.ReleaseEndedAccessClaimsParams{MerchantID: merchantID, Ids: access}); err != nil {
		return fmt.Errorf("release ended access claims: %w", err)
	}
	return nil
}
