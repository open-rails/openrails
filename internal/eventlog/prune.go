package eventlog

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/ccoveille/go-safecast/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
)

// PruneMerchantTx removes a bounded prefix of expired facts for one merchant
// inside the caller's transaction. When no expired facts exist it returns
// without acquiring the merchant's event stream lock.
func PruneMerchantTx(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, now time.Time, limit int32) (int64, error) {
	if limit < 1 {
		return 0, fmt.Errorf("event log pruning needs a bounded positive limit")
	}
	cutoff := now.Add(-eventRetention)
	if _, err := q.GetExpiredEventLogBoundary(ctx, gen.GetExpiredEventLogBoundaryParams{
		MerchantID: merchantID,
		Cutoff:     cutoff,
	}); errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	} else if err != nil {
		return 0, err
	}
	if _, err := q.SetConfig(ctx, gen.SetConfigParams{Setting: "lock_timeout", Value: "2s", IsLocal: true}); err != nil {
		return 0, err
	}
	if err := q.LockEventLogStream(ctx, merchantID); err != nil {
		return 0, err
	}
	gone, err := q.PruneEventLog(ctx, gen.PruneEventLogParams{MerchantID: merchantID, Cutoff: cutoff, RowLimit: limit})
	if err != nil {
		return 0, err
	}
	if gone.Removed > 0 {
		if err := q.AdvanceEventLogFloor(ctx, gen.AdvanceEventLogFloorParams{MerchantID: merchantID, Position: gone.Position, ID: gone.ID}); err != nil {
			return 0, err
		}
	}
	return gone.Removed, nil
}

// Prune removes a bounded prefix of expired facts. It owns no reader state;
// the recorded floor lets readers distinguish expiry from an empty new page.
func Prune(ctx context.Context, database *db.DB, now time.Time, limit int) (int, error) {
	if limit < 1 || limit > math.MaxInt32 {
		return 0, fmt.Errorf("event log pruning needs a bounded positive limit")
	}
	cutoff := now.Add(-eventRetention)
	merchants, err := database.GenDirectory().ListExpiredEventLogMerchants(ctx, gen.ListExpiredEventLogMerchantsParams{Cutoff: cutoff, RowLimit: int32(limit)})
	if err != nil {
		return 0, err
	}
	removed := 0
	var pruneErr error
	for _, mid := range merchants {
		if removed >= limit {
			break
		}
		remaining, err := safecast.Convert[int32](limit - removed)
		if err != nil {
			return removed, errors.Join(pruneErr, err)
		}
		var count int64
		err = database.DataPool().MerchantTx(ctx, billing.MerchantID(mid), func(ctx context.Context, tx pgx.Tx) error {
			var err error
			count, err = PruneMerchantTx(ctx, gen.New(tx), mid, now, remaining)
			return err
		})
		if err != nil {
			pruneErr = errors.Join(pruneErr, fmt.Errorf("prune event log for merchant %s: %w", mid, err))
			continue
		}
		removed += int(count)
	}
	return removed, pruneErr
}
