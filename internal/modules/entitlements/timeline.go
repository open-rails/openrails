package entitlements

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"time"

	"github.com/ccoveille/go-safecast/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
)

// Timeline helpers: a customer's windows of one product form its timeline.
// All take an open transaction (gen.DBTX) so they run inside the caller's
// MerchantTx with the timeline lock held.

func accessTimelineLockKey(userID string, product uuid.UUID) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(userID))
	_, _ = h.Write([]byte{':'})
	_, _ = h.Write(product[:])
	key, _ := safecast.Convert[int64](h.Sum64() & math.MaxInt64)
	return key
}

// LockAccessTimeline serializes timeline writes per (customer, product),
// whatever their source. qx MUST be an open transaction: the advisory lock is
// transaction-scoped. The customer decision mutex is taken first.
func LockAccessTimeline(ctx context.Context, qx gen.DBTX, userID string, product uuid.UUID) error {
	if userID == "" || product == uuid.Nil {
		return fmt.Errorf("userID and product are required for an access timeline lock")
	}
	id, err := db.ResolveCustomerID(userID)
	if err != nil {
		return err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	q := gen.New(qx)
	if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: id}); err != nil {
		return err
	}
	return q.AcquireAccessTimelineLock(ctx, accessTimelineLockKey(userID, product))
}

// GetAccessTimelineTailEnd returns the latest finite end of the customer's
// live product windows, excluding free grants when paidOnly, or nil for none.
func GetAccessTimelineTailEnd(ctx context.Context, qx gen.DBTX, customer, product uuid.UUID, paidOnly bool) (*time.Time, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	end, err := gen.New(qx).GetAccessTimelineTailEnd(ctx, gen.GetAccessTimelineTailEndParams{MerchantID: mid.UUID(), CustomerID: customer, ProductID: product, PaidOnly: paidOnly})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return end, nil
}

// RollCompsPastPaidCoverage moves unused staff comp time behind paid coverage.
// The caller holds the customer row lock in tx.
func RollCompsPastPaidCoverage(ctx context.Context, tx pgx.Tx, customer, product uuid.UUID, now time.Time) error {
	if err := LockAccessTimeline(ctx, tx, customer.String(), product); err != nil {
		return err
	}
	tail, err := GetAccessTimelineTailEnd(ctx, tx, customer, product, true)
	if err != nil {
		return err
	}
	if tail == nil || !tail.After(now) {
		return nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	access := NewAccess(gen.New(tx), mid.UUID(), func() time.Time { return now })
	return access.MoveCompsAfter(ctx, customer, product, now, *tail)
}
