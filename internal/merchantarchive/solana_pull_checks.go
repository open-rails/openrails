package merchantarchive

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/solana/pull"
)

// validateSolanaPulls holds each Solana pull to what its cranker retains: its
// key names its episode, its frozen agreement owns that episode, and a settled
// pull holds the chain receipt of the signature its fence recorded.
func validateSolanaPulls(ctx context.Context, tx pgx.Tx, mid billing.MerchantID) error {
	q := gen.New(tx)
	var after *uuid.UUID
	for {
		rows, err := q.ListRetainedSolanaPullsForArchive(ctx, gen.ListRetainedSolanaPullsForArchiveParams{MerchantID: mid.UUID(), AfterID: after, PageSize: 256})
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		for _, op := range rows {
			if err := pull.ValidateRetained(op); err != nil {
				return &Error{Code: "unsupported_state", Table: "provider_intents", Count: 1, Err: err}
			}
		}
		next := rows[len(rows)-1].ID
		after = &next
	}
}
