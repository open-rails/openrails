// Package accesslog writes what a write of access windows changed, in its
// transaction: their revenue schedules follow their ends (books). Every writer
// of billing.product_access calls Changed with the windows it wrote; a
// merchant archive restore writes rows as archived and calls none of it.
package accesslog

import (
	"context"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/servicelog"
)

// Changed records what a write of the access windows changed.
func Changed(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, access []uuid.UUID) error {
	if len(access) == 0 {
		return nil
	}
	return servicelog.EndAccess(ctx, q, merchantID, access)
}
