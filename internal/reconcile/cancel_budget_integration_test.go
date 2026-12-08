//go:build integration

package reconcile

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
)

func TestAdmitCancelsUsesMerchantCancelWindows(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		dsn = strings.TrimSpace(os.Getenv("OPENRAILS_E2E_DSN"))
	}
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN and OPENRAILS_E2E_DSN are not set")
	}

	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "cancel_win_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	tbl := func(name string) string {
		return pgx.Identifier{schema, name}.Sanitize()
	}

	mid := billing.MerchantID(uuid.New())
	custID := uuid.New()
	pspID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()

	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("merchants")+` (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'full', true)`,
		mid.UUID(), "cw-"+mid.UUID().String()[:8])
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("customers")+` (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("psps")+` (merchant_id, id, key, rail, environment, account_id) VALUES ($1, $2, 'stripe-1', 'stripe', 'test', 'acct_test')`,
		mid.UUID(), pspID)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("products")+` (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'p1', 'P1', 0, false)`,
		mid.UUID(), prodID)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("prices")+` (merchant_id, id, product_id, key, kind, currency, amount, billing_interval_hours, archived, revision, public_id, edits)
		VALUES ($1, $2, $3, 'pr1', 'fixed', 'USD', 1000000, 720, false, 1, 'prc_cw_1', 0)`,
		mid.UUID(), priceID, prodID)
	require.NoError(t, err)

	// Seed 10 live linked subscriptions -> CancelBudget.Limit(10) = 3 (MinAllowance).
	for i := range 10 {
		_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("subscriptions")+`
			(merchant_id, id, customer_id, product_id, price_id, psp_id, rail, rail_subscription_id, collection_policy, card_subscription, status, started_at, current_period_starts_at, current_period_ends_at)
			VALUES ($1, $2, $3, $4, $5, $6, 'stripe', $7, 'provider', false, 'active', now(), now(), now() + interval '30 days')`,
			mid.UUID(), uuid.New(), custID, prodID, priceID, pspID, fmt.Sprintf("sub_%d", i))
		require.NoError(t, err)
	}

	mctx := merchant.WithID(ctx, mid)

	// 1. Concurrent AdmitCancels when no merchant_cancel_windows row exists yet:
	//    both try to admit 3 against a 3-row cap; exactly one must succeed.
	var wg sync.WaitGroup
	results := make([]bool, 2)
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			admitted, _, callErr := AdmitCancels(mctx, database, mid.UUID(), 3)
			results[idx] = admitted
			errs[idx] = callErr
		}(i)
	}
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	require.NotEqual(t, results[0], results[1], "concurrent AdmitCancels must serialize on merchant_cancel_windows so exactly one batch of 3 is admitted")

	var cancelsInWindow int64
	require.NoError(t, rawPool.QueryRow(ctx,
		`SELECT cancels_in_window FROM `+tbl("merchant_cancel_windows")+` WHERE merchant_id = $1`,
		mid.UUID()).Scan(&cancelsInWindow))
	require.EqualValues(t, 3, cancelsInWindow)

	// 2. Lock decoupling: holding LockCancelWindow on billing.merchant_cancel_windows
	//    must NOT block an UPDATE on billing.merchants for the same merchant.
	lockTx, err := rawPool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = lockTx.Rollback(context.Background()) })

	admittedBefore, err := database.NewWithPgxTx(lockTx).Gen(mctx).LockCancelWindow(mctx, gen.LockCancelWindowParams{
		MerchantID:    mid.UUID(),
		WindowSeconds: CancelWindow.Seconds(),
	})
	require.NoError(t, err)
	require.EqualValues(t, 3, admittedBefore)

	updateCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, err = rawPool.Exec(updateCtx,
		`UPDATE `+tbl("merchants")+` SET writes = 'limited' WHERE id = $1`,
		mid.UUID())
	require.NoError(t, err, "updating billing.merchants must not block while merchant_cancel_windows is locked")
	require.NoError(t, lockTx.Rollback(ctx))

	// 3. Advancing cancel_window_started_at past the hour resets the window.
	_, err = rawPool.Exec(ctx,
		`UPDATE `+tbl("merchant_cancel_windows")+` SET cancel_window_started_at = now() - interval '61 minutes' WHERE merchant_id = $1`,
		mid.UUID())
	require.NoError(t, err)

	admitted, reason, err := AdmitCancels(mctx, database, mid.UUID(), 3)
	require.NoError(t, err)
	require.Empty(t, reason)
	require.True(t, admitted, "new hour must admit fresh cancellations")
}
