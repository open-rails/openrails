//go:build integration

package discounts_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/discounts"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

func TestUncappedDiscountUsesShareLockAndCappedUsesUpdateLock(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "discount_locks_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	mid := billing.MerchantID(uuid.New())
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.merchants (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'full', true)`,
		mid.UUID(), "dlk-"+uuid.NewString()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, mid)
	svc := discounts.NewService(database, clockwork.NewFakeClockAt(now))

	c1 := billing.CustomerID(uuid.New())
	c2 := billing.CustomerID(uuid.New())
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if err := db.EnsureCustomerRowQ(ctx, q, mid.UUID(), c1.UUID()); err != nil {
			return err
		}
		return db.EnsureCustomerRowQ(ctx, q, mid.UUID(), c2.UUID())
	}))

	pct := 1000
	perCust := 1
	uncapped, err := svc.CreateDiscount(mctx, billing.CreateDiscountParams{
		Name:                      "Uncapped 10%",
		Kind:                      billing.DiscountKindPercent,
		PercentBps:                &pct,
		Duration:                  billing.DiscountDurationOnce,
		MaxRedemptionsPerCustomer: &perCust,
	})
	require.NoError(t, err)
	_, err = svc.CreateDiscountCode(mctx, billing.CreateDiscountCodeParams{
		DiscountID: uncapped.ID,
		Code:       "UNCAPPED10",
	})
	require.NoError(t, err)

	globalCap := 1
	capped, err := svc.CreateDiscount(mctx, billing.CreateDiscountParams{
		Name:           "Capped 10%",
		Kind:           billing.DiscountKindPercent,
		PercentBps:     &pct,
		Duration:       billing.DiscountDurationOnce,
		MaxRedemptions: &globalCap,
	})
	require.NoError(t, err)
	_, err = svc.CreateDiscountCode(mctx, billing.CreateDiscountCodeParams{
		DiscountID: capped.ID,
		Code:       "CAPPED1",
	})
	require.NoError(t, err)

	lines := []discounts.PriceCandidate{{
		ProductID: uuid.New(),
		PriceID:   uuid.New(),
		Amount:    10_000_000,
	}}

	beginTx := func(t *testing.T) (pgx.Tx, *gen.Queries) {
		t.Helper()
		tx, err := database.DataPool().Begin(ctx)
		require.NoError(t, err)
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		return tx, gen.New(tx)
	}

	waitForBlockedLock := func(t *testing.T, holderPID int32) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			var waiting int
			err := rawPool.QueryRow(ctx, `
				SELECT count(*)
				FROM pg_stat_activity
				WHERE pid <> $1
				  AND wait_event_type = 'Lock'
				  AND $1 = ANY(pg_blocking_pids(pid))
			`, holderPID).Scan(&waiting)
			require.NoError(t, err)
			if waiting > 0 {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for a transaction to block on pid %d", holderPID)
	}

	t.Run("uncapped-discount-concurrent-checkouts-do-not-block", func(t *testing.T) {
		tx1, q1 := beginTx(t)
		_, err := q1.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: c1.UUID()})
		require.NoError(t, err)
		ap1, err := discounts.ValidateAndPrice(ctx, q1, mid.UUID(), c1.UUID(), "UNCAPPED10", "USD", lines, now, true)
		require.NoError(t, err)
		require.Equal(t, uncapped.ID.UUID(), ap1.Discount.ID)

		tx2, q2 := beginTx(t)
		_, err = q2.SetConfig(ctx, gen.SetConfigParams{Setting: "lock_timeout", Value: "250ms", IsLocal: true})
		require.NoError(t, err)
		_, err = q2.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: c2.UUID()})
		require.NoError(t, err)
		ap2, err := discounts.ValidateAndPrice(ctx, q2, mid.UUID(), c2.UUID(), "UNCAPPED10", "USD", lines, now, true)
		require.NoError(t, err, "concurrent checkout on uncapped discount must not block on FOR SHARE")
		require.Equal(t, uncapped.ID.UUID(), ap2.Discount.ID)

		require.NoError(t, tx1.Rollback(ctx))
		require.NoError(t, tx2.Rollback(ctx))
	})

	t.Run("uncapped-discount-still-serializes-with-admin-update", func(t *testing.T) {
		tx1, q1 := beginTx(t)
		_, err := q1.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: c1.UUID()})
		require.NoError(t, err)
		_, err = discounts.ValidateAndPrice(ctx, q1, mid.UUID(), c1.UUID(), "UNCAPPED10", "USD", lines, now, true)
		require.NoError(t, err)

		tx2, q2 := beginTx(t)
		_, err = q2.SetConfig(ctx, gen.SetConfigParams{Setting: "lock_timeout", Value: "100ms", IsLocal: true})
		require.NoError(t, err)
		_, err = q2.LockDiscount(ctx, gen.LockDiscountParams{MerchantID: mid.UUID(), ID: uncapped.ID.UUID()})
		require.Error(t, err)
		require.ErrorContains(t, err, "lock timeout")

		require.NoError(t, tx1.Rollback(ctx))
		require.NoError(t, tx2.Rollback(ctx))
	})

	t.Run("capped-discount-blocks-concurrent-checkout", func(t *testing.T) {
		tx1, q1 := beginTx(t)
		_, err := q1.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: c1.UUID()})
		require.NoError(t, err)
		_, err = discounts.ValidateAndPrice(ctx, q1, mid.UUID(), c1.UUID(), "CAPPED1", "USD", lines, now, true)
		require.NoError(t, err)

		tx2, q2 := beginTx(t)
		_, err = q2.SetConfig(ctx, gen.SetConfigParams{Setting: "lock_timeout", Value: "100ms", IsLocal: true})
		require.NoError(t, err)
		_, err = q2.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: c2.UUID()})
		require.NoError(t, err)
		_, err = discounts.ValidateAndPrice(ctx, q2, mid.UUID(), c2.UUID(), "CAPPED1", "USD", lines, now, true)
		require.Error(t, err)
		require.ErrorContains(t, err, "lock timeout")

		require.NoError(t, tx1.Rollback(ctx))
		require.NoError(t, tx2.Rollback(ctx))
	})

	t.Run("reverse-epq-race-admin-adds-cap-while-checkout-waits", func(t *testing.T) {
		epqDiscount, err := svc.CreateDiscount(mctx, billing.CreateDiscountParams{
			Name:       "EPQ Race 10%",
			Kind:       billing.DiscountKindPercent,
			PercentBps: &pct,
			Duration:   billing.DiscountDurationOnce,
		})
		require.NoError(t, err)
		_, err = svc.CreateDiscountCode(mctx, billing.CreateDiscountCodeParams{
			DiscountID: epqDiscount.ID,
			Code:       "EPQCAP1",
		})
		require.NoError(t, err)

		// Admin transaction locks the uncapped discount FOR UPDATE and sets max_redemptions = 1.
		adminTx, adminQ := beginTx(t)
		var adminPID int32
		require.NoError(t, adminTx.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&adminPID))
		cur, err := adminQ.LockDiscount(ctx, gen.LockDiscountParams{MerchantID: mid.UUID(), ID: epqDiscount.ID.UUID()})
		require.NoError(t, err)
		capOne := int32(1)
		_, err = adminQ.UpdateDiscount(ctx, gen.UpdateDiscountParams{
			MerchantID:                mid.UUID(),
			ID:                        cur.ID,
			Name:                      cur.Name,
			MaxRedemptions:            &capOne,
			MaxRedemptionsPerCustomer: cur.MaxRedemptionsPerCustomer,
			RedeemBy:                  cur.RedeemBy,
			Status:                    cur.Status,
			ArchivedAt:                cur.ArchivedAt,
			Now:                       now,
		})
		require.NoError(t, err)

		// Checkout starts while admin holds FOR UPDATE; ShareLockUncappedDiscount
		// waits for admin commit, then EPQ discards the now-capped row and
		// lockDiscountForRead falls back to LockDiscount (FOR UPDATE).
		type checkoutRes struct {
			tx      pgx.Tx
			q       *gen.Queries
			applied *discounts.Applied
			err     error
		}
		resCh := make(chan checkoutRes, 1)
		go func() {
			tx, err := database.DataPool().Begin(ctx)
			if err != nil {
				resCh <- checkoutRes{err: err}
				return
			}
			q := gen.New(tx)
			if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: c1.UUID()}); err != nil {
				_ = tx.Rollback(context.Background())
				resCh <- checkoutRes{err: err}
				return
			}
			ap, err := discounts.ValidateAndPrice(ctx, q, mid.UUID(), c1.UUID(), "EPQCAP1", "USD", lines, now, true)
			resCh <- checkoutRes{tx: tx, q: q, applied: ap, err: err}
		}()

		waitForBlockedLock(t, adminPID)
		require.NoError(t, adminTx.Commit(ctx))

		res := <-resCh
		if res.tx != nil {
			t.Cleanup(func() { _ = res.tx.Rollback(context.Background()) })
		}
		require.NoError(t, res.err)
		require.NotNil(t, res.applied)
		require.NotNil(t, res.applied.Discount.MaxRedemptions)
		require.Equal(t, int32(1), *res.applied.Discount.MaxRedemptions)

		// While checkout 1 still holds its fallback FOR UPDATE lock, checkout 2 must block.
		tx2, q2 := beginTx(t)
		_, err = q2.SetConfig(ctx, gen.SetConfigParams{Setting: "lock_timeout", Value: "100ms", IsLocal: true})
		require.NoError(t, err)
		_, err = q2.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: c2.UUID()})
		require.NoError(t, err)
		_, err = discounts.ValidateAndPrice(ctx, q2, mid.UUID(), c2.UUID(), "EPQCAP1", "USD", lines, now, true)
		require.Error(t, err)
		require.ErrorContains(t, err, "lock timeout")
		require.NoError(t, tx2.Rollback(ctx))

		// Record checkout 1's reserved redemption and commit; checkout 2 must now see exhaustion.
		c1ID := c1.UUID()
		epqDiscountID := epqDiscount.ID.UUID()
		epqCodeID := res.applied.Code.ID
		cs, err := res.q.CreateCheckoutSession(ctx, gen.CreateCheckoutSessionParams{
			MerchantID:       mid.UUID(),
			CustomerID:       &c1ID,
			Origin:           string(billing.CheckoutSessionOriginMerchant),
			Currency:         "USD",
			Subtotal:         10_000_000,
			DiscountAmount:   1_000_000,
			ShippingProvider: string(billing.ShippingProviderNone),
			TaxProvider:      string(billing.TaxProviderNone),
			TaxExempt:        string(billing.TaxExemptNone),
			Total:            9_000_000,
			DiscountID:       &epqDiscountID,
			DiscountCodeID:   &epqCodeID,
			LinesDigest:      make([]byte, 32),
			ExpiresAt:        now.Add(time.Hour),
			Now:              now,
		})
		require.NoError(t, err)
		require.NoError(t, discounts.Reserve(ctx, res.q, mid.UUID(), cs.ID, c1.UUID(), "USD", res.applied, now))
		require.NoError(t, res.tx.Commit(ctx))

		tx3, q3 := beginTx(t)
		_, err = q3.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: c2.UUID()})
		require.NoError(t, err)
		_, err = discounts.ValidateAndPrice(ctx, q3, mid.UUID(), c2.UUID(), "EPQCAP1", "USD", lines, now, true)
		var appErr *apperr.Error
		require.True(t, errors.As(err, &appErr), "expected apperr.Error, got %v", err)
		require.Equal(t, billing.CodeDiscountExhausted, appErr.Code)
		require.NoError(t, tx3.Rollback(ctx))
	})

	t.Run("select-customer-discount-uncapped-does-not-block", func(t *testing.T) {
		_, created, err := svc.AttachCustomerDiscount(mctx, c1, billing.CreateCustomerDiscountParams{DiscountID: uncapped.ID})
		require.NoError(t, err)
		require.True(t, created)
		_, created, err = svc.AttachCustomerDiscount(mctx, c2, billing.CreateCustomerDiscountParams{DiscountID: uncapped.ID})
		require.NoError(t, err)
		require.True(t, created)

		tx1, q1 := beginTx(t)
		_, err = q1.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: c1.UUID()})
		require.NoError(t, err)
		ap1, err := discounts.SelectCustomerDiscount(ctx, q1, mid.UUID(), c1.UUID(), "USD", lines, now, true)
		require.NoError(t, err)
		require.NotNil(t, ap1)
		require.Equal(t, uncapped.ID.UUID(), ap1.Discount.ID)

		tx2, q2 := beginTx(t)
		_, err = q2.SetConfig(ctx, gen.SetConfigParams{Setting: "lock_timeout", Value: "250ms", IsLocal: true})
		require.NoError(t, err)
		_, err = q2.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: c2.UUID()})
		require.NoError(t, err)
		ap2, err := discounts.SelectCustomerDiscount(ctx, q2, mid.UUID(), c2.UUID(), "USD", lines, now, true)
		require.NoError(t, err, "concurrent SelectCustomerDiscount on uncapped discount must not block on FOR SHARE")
		require.NotNil(t, ap2)
		require.Equal(t, uncapped.ID.UUID(), ap2.Discount.ID)

		require.NoError(t, tx1.Rollback(ctx))
		require.NoError(t, tx2.Rollback(ctx))
	})

	t.Run("select-customer-discount-mixed-capped-and-uncapped-preserves-id-order", func(t *testing.T) {
		c3 := billing.CustomerID(uuid.New())
		c4 := billing.CustomerID(uuid.New())
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			q := gen.New(tx)
			if err := db.EnsureCustomerRowQ(ctx, q, mid.UUID(), c3.UUID()); err != nil {
				return err
			}
			return db.EnsureCustomerRowQ(ctx, q, mid.UUID(), c4.UUID())
		}))

		// Create D1 (capped) then D2 (uncapped); uuidv7 guarantees D1 < D2.
		capFive := 5
		pct15 := 1500
		pct20 := 2000
		d1, err := svc.CreateDiscount(mctx, billing.CreateDiscountParams{
			Name:           "Mixed Capped D1",
			Kind:           billing.DiscountKindPercent,
			PercentBps:     &pct15,
			Duration:       billing.DiscountDurationOnce,
			MaxRedemptions: &capFive,
		})
		require.NoError(t, err)
		time.Sleep(2 * time.Millisecond)
		d2, err := svc.CreateDiscount(mctx, billing.CreateDiscountParams{
			Name:       "Mixed Uncapped D2",
			Kind:       billing.DiscountKindPercent,
			PercentBps: &pct20,
			Duration:   billing.DiscountDurationOnce,
		})
		require.NoError(t, err)
		d1ID, d2ID := d1.ID.UUID(), d2.ID.UUID()
		require.Less(t, bytes.Compare(d1ID[:], d2ID[:]), 0, "expected D1 < D2 in UUID byte order")

		for _, cust := range []billing.CustomerID{c3, c4} {
			// Attach D2 first, then D1, to verify locking order depends on UUID, not creation order.
			_, _, err = svc.AttachCustomerDiscount(mctx, cust, billing.CreateCustomerDiscountParams{DiscountID: d2.ID})
			require.NoError(t, err)
			_, _, err = svc.AttachCustomerDiscount(mctx, cust, billing.CreateCustomerDiscountParams{DiscountID: d1.ID})
			require.NoError(t, err)
		}

		// Hold D1 FOR UPDATE. SelectCustomerDiscount(c3) must wait on D1 BEFORE touching D2,
		// so another transaction can lock D2 FOR UPDATE immediately while c3 is waiting on D1.
		holderTx, holderQ := beginTx(t)
		var holderPID int32
		require.NoError(t, holderTx.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&holderPID))
		_, err = holderQ.LockDiscount(ctx, gen.LockDiscountParams{MerchantID: mid.UUID(), ID: d1ID})
		require.NoError(t, err)

		type selectRes struct {
			tx      pgx.Tx
			applied *discounts.Applied
			err     error
		}
		selectCh := make(chan selectRes, 1)
		go func() {
			tx, err := database.DataPool().Begin(ctx)
			if err != nil {
				selectCh <- selectRes{err: err}
				return
			}
			q := gen.New(tx)
			if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: c3.UUID()}); err != nil {
				_ = tx.Rollback(context.Background())
				selectCh <- selectRes{err: err}
				return
			}
			ap, err := discounts.SelectCustomerDiscount(ctx, q, mid.UUID(), c3.UUID(), "USD", lines, now, true)
			selectCh <- selectRes{tx: tx, applied: ap, err: err}
		}()

		waitForBlockedLock(t, holderPID)

		// D2 must still be unlocked because SelectCustomerDiscount locks strictly in id ASC order (D1 before D2).
		probeTx, probeQ := beginTx(t)
		_, err = probeQ.SetConfig(ctx, gen.SetConfigParams{Setting: "lock_timeout", Value: "150ms", IsLocal: true})
		require.NoError(t, err)
		_, err = probeQ.LockDiscount(ctx, gen.LockDiscountParams{MerchantID: mid.UUID(), ID: d2ID})
		require.NoError(t, err, "D2 must not be locked before D1 in SelectCustomerDiscount")
		require.NoError(t, probeTx.Rollback(ctx))

		require.NoError(t, holderTx.Rollback(ctx))

		sel := <-selectCh
		if sel.tx != nil {
			t.Cleanup(func() { _ = sel.tx.Rollback(context.Background()) })
		}
		require.NoError(t, sel.err)
		require.NotNil(t, sel.applied)
		require.Equal(t, d2ID, sel.applied.Discount.ID)

		// While sel.tx holds FOR UPDATE on capped D1, SelectCustomerDiscount(c4) must block on D1.
		c4Tx, c4Q := beginTx(t)
		_, err = c4Q.SetConfig(ctx, gen.SetConfigParams{Setting: "lock_timeout", Value: "100ms", IsLocal: true})
		require.NoError(t, err)
		_, err = c4Q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: c4.UUID()})
		require.NoError(t, err)
		_, err = discounts.SelectCustomerDiscount(ctx, c4Q, mid.UUID(), c4.UUID(), "USD", lines, now, true)
		require.Error(t, err)
		require.ErrorContains(t, err, "lock timeout")

		require.NoError(t, c4Tx.Rollback(ctx))
		require.NoError(t, sel.tx.Rollback(ctx))
	})
}
