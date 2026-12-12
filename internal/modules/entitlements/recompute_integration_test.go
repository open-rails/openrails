//go:build integration

package entitlements

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	postgresmigrations "github.com/open-rails/openrails/internal/migrate/postgres"
	"github.com/open-rails/openrails/internal/sqlschema"
)

func TestMigration0012_RepairsAndCheckConstraints(t *testing.T) {
	// Also verify schema relocation rewrites every billing.* reference in 0012.
	raw, err := fs.ReadFile(postgresmigrations.FS, "0012_enforce_access_and_ended_invariants.up.sql")
	require.NoError(t, err)
	relocated, err := sqlschema.Rewrite(string(raw), "tenant_billing")
	require.NoError(t, err)
	require.Contains(t, relocated, "UPDATE tenant_billing.subscriptions s")
	require.Contains(t, relocated, "UPDATE tenant_billing.product_access pa")
	require.Contains(t, relocated, "ALTER TABLE tenant_billing.product_access")
	// Strip line comments so only executable identifiers are checked.
	var uncommented strings.Builder
	for _, line := range strings.Split(relocated, "\n") {
		if idx := strings.Index(line, "--"); idx >= 0 {
			line = line[:idx]
		}
		uncommented.WriteString(line)
		uncommented.WriteByte('\n')
	}
	require.NotRegexp(t, regexp.MustCompile(`\bbilling\.`), uncommented.String())

	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}

	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "mig0012_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	// Build a chain containing 0001..0011 (everything before 0012).
	pre0012 := fstest.MapFS{}
	entries, err := fs.ReadDir(postgresmigrations.FS, ".")
	require.NoError(t, err)
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".up.sql") || strings.HasPrefix(ent.Name(), "0012_") {
			continue
		}
		body, rerr := fs.ReadFile(postgresmigrations.FS, ent.Name())
		require.NoError(t, rerr)
		pre0012[ent.Name()] = &fstest.MapFile{Data: body}
	}
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Chain: pre0012, Logger: logger}))

	tbl := func(name string) string {
		return pgx.Identifier{schema, name}.Sanitize()
	}

	mid := uuid.New()
	custID := uuid.New()
	prodID := uuid.New()
	pspNMI := uuid.New()
	pspCCBill := uuid.New()
	now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)

	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("merchants")+` (id, slug, status) VALUES ($1, $2, 'active')`, mid, "m12-"+mid.String()[:8])
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("customers")+` (merchant_id, id) VALUES ($1, $2)`, mid, custID)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("products")+` (merchant_id, id, key, display_name, tier_group, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 'core', 1, false)`, mid, prodID)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("psps")+` (merchant_id, id, key, rail, environment, account_id) VALUES ($1, $2, 'nmi-1', 'nmi', 'live', 'gw-1')`, mid, pspNMI)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("psps")+` (merchant_id, id, key, rail, environment, account_id) VALUES ($1, $2, 'ccbill-1', 'ccbill', 'live', '900000')`, mid, pspCCBill)
	require.NoError(t, err)

	// 1. Seed two ended CCBill subscriptions with ended_at IS NULL (provider_read_at IS NULL).
	subCCBillWithPeriod := uuid.New()
	subCCBillWithCanceledLater := uuid.New()
	ccPeriodEnd := now.Add(-10 * 24 * time.Hour)
	ccCanceledLater := now.Add(-5 * 24 * time.Hour)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("subscriptions")+` (
		merchant_id, id, customer_id, product_id, psp_id, rail, collection_policy, card_subscription,
		status, sub_status, cancel_type, current_period_ends_at, canceled_at, ended_at, provider_read_at
	) VALUES
		($1, $2, $3, $4, $5, 'ccbill', 'provider', false, 'ended', 'legacy_unknown', 'unknown', $6, NULL, NULL, NULL),
		($1, $7, $3, $4, $5, 'ccbill', 'provider', false, 'ended', 'user_cancel', 'user', $6, $8, NULL, NULL)`,
		mid, subCCBillWithPeriod, custID, prodID, pspCCBill, ccPeriodEnd, subCCBillWithCanceledLater, ccCanceledLater)
	require.NoError(t, err)

	// 2. Seed an ended NMI subscription and two bad perpetual (ends_at IS NULL) product_access rows:
	//    - one straddling ended_at (linked to an invoice with billing_interval_hours = 720) -> bounded to ended_at
	//    - one starting after ended_at (post-cancel perpetual) -> finite ends_at + soft-deleted
	subNMIEnded := uuid.New()
	nmiEndedAt := now.Add(-15 * 24 * time.Hour)
	straddleStart := now.Add(-30 * 24 * time.Hour)
	postCancelStart := now.Add(-10 * 24 * time.Hour)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("subscriptions")+` (
		merchant_id, id, customer_id, product_id, psp_id, rail, collection_policy, card_subscription,
		status, sub_status, cancel_type, started_at, ended_at, provider_read_at
	) VALUES ($1, $2, $3, $4, $5, 'nmi', 'nmi_schedule', true, 'ended', 'user_cancel', 'user', $6, $7, $8)`,
		mid, subNMIEnded, custID, prodID, pspNMI, straddleStart, nmiEndedAt, now)
	require.NoError(t, err)

	paStraddle := uuid.New()
	paPostCancel := uuid.New()
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("product_access")+` (
		id, merchant_id, customer_id, product_id, source_type, source_id, starts_at, ends_at
	) VALUES
		($1, $2, $3, $4, 'subscription', $5, $6, NULL),
		($7, $2, $3, $4, 'subscription', $5, $8, NULL)`,
		paStraddle, mid, custID, prodID, subNMIEnded.String(), straddleStart, paPostCancel, postCancelStart)
	require.NoError(t, err)

	invStraddle := uuid.New()
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("invoices")+` (
		merchant_id, id, customer_id, origin, status, payment_status, currency,
		subtotal, total, number, finalized_at, completed_at, collection_method, collection_owner,
		subscription_id, period_starts_at, period_ends_at, due_at
	) VALUES ($1, $2, $3, 'subscription', 'paid', 'succeeded', 'USD', 10000000, 10000000, 1, $5, $5, 'charge_automatically', 'nmi_schedule', $4, $5, $6, $5)`,
		mid, invStraddle, custID, subNMIEnded, straddleStart, straddleStart.Add(720*time.Hour))
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("invoice_lines")+` (
		merchant_id, id, invoice_id, customer_id, "position", product_id, description,
		unit_amount, amount, ownership, billing_interval_hours, subscription_id, product_access_id
	) VALUES ($1, $2, $3, $4, 0, $5, 'Monthly NMI', 10000000, 10000000, 'extend', 720, $6, $7)`,
		mid, uuid.New(), invStraddle, custID, prodID, subNMIEnded, paStraddle)
	require.NoError(t, err)

	// 3. Seed an active NMI subscription with a perpetual row linked to a checkout invoice line carrying service_ends_at (period_ends_at IS NULL).
	subNMIActive := uuid.New()
	activeStart := now.Add(-5 * 24 * time.Hour)
	activeServiceEnd := now.Add(25 * 24 * time.Hour)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("subscriptions")+` (
		merchant_id, id, customer_id, product_id, psp_id, rail, collection_policy, card_subscription,
		status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at
	) VALUES ($1, $2, $3, $4, $5, 'nmi', 'nmi_schedule', true, 'active', $6, $6, $7, $8)`,
		mid, subNMIActive, custID, prodID, pspNMI, activeStart, activeServiceEnd, now)
	require.NoError(t, err)

	paActive := uuid.New()
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("product_access")+` (
		id, merchant_id, customer_id, product_id, source_type, source_id, starts_at, ends_at
	) VALUES ($1, $2, $3, $4, 'subscription', $5, $6, NULL)`,
		paActive, mid, custID, prodID, subNMIActive.String(), activeStart)
	require.NoError(t, err)

	invActive := uuid.New()
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("invoices")+` (
		merchant_id, id, customer_id, origin, status, payment_status, currency,
		subtotal, total, number, finalized_at, completed_at, collection_method, collection_owner
	) VALUES ($1, $2, $3, 'checkout', 'paid', 'succeeded', 'USD', 10000000, 10000000, 2, $4, $4, 'charge_automatically', 'nmi_schedule')`,
		mid, invActive, custID, activeStart)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("invoice_lines")+` (
		merchant_id, id, invoice_id, customer_id, "position", product_id, description,
		unit_amount, amount, ownership, billing_interval_hours, subscription_id, service_starts_at, service_ends_at
	) VALUES ($1, $2, $3, $4, 0, $5, 'Active NMI', 10000000, 10000000, 'extend', 720, $6, $7, $8)`,
		mid, uuid.New(), invActive, custID, prodID, subNMIActive, activeStart, activeServiceEnd)
	require.NoError(t, err)

	// 4. Seed legitimate open-ended grant & grace rows to verify they remain open-ended.
	paGrant := uuid.New()
	paGrace := uuid.New()
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("product_access")+` (
		id, merchant_id, customer_id, product_id, source_type, source_id, starts_at, ends_at, actor, grant_reason
	) VALUES
		($1, $2, $3, $4, 'grant', 'comp-forever', $5, NULL, 'op', 'comp'),
		($6, $2, $3, $4, 'grace', $7, $5, NULL, NULL, NULL)`,
		paGrant, mid, custID, prodID, activeStart, paGrace, subNMIActive.String())
	require.NoError(t, err)

	// Apply migration 0012 via the full chain!
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))

	// Verify CCBill ended_at backfills.
	var gotCCEnd1, gotCCEnd2 *time.Time
	require.NoError(t, rawPool.QueryRow(ctx, `SELECT ended_at FROM `+tbl("subscriptions")+` WHERE merchant_id=$1 AND id=$2`, mid, subCCBillWithPeriod).Scan(&gotCCEnd1))
	require.NotNil(t, gotCCEnd1)
	require.True(t, gotCCEnd1.Equal(ccPeriodEnd))

	require.NoError(t, rawPool.QueryRow(ctx, `SELECT ended_at FROM `+tbl("subscriptions")+` WHERE merchant_id=$1 AND id=$2`, mid, subCCBillWithCanceledLater).Scan(&gotCCEnd2))
	require.NotNil(t, gotCCEnd2)
	require.True(t, gotCCEnd2.Equal(ccCanceledLater), "ended_at must stay >= canceled_at")

	// Verify straddling NMI ended subscription row was bounded to ended_at with granted_ends_at = starts_at + 720h.
	var gotStraddleEnd, gotStraddleGranted, gotStraddleDeleted *time.Time
	require.NoError(t, rawPool.QueryRow(ctx, `SELECT ends_at, granted_ends_at, deleted_at FROM `+tbl("product_access")+` WHERE merchant_id=$1 AND id=$2`, mid, paStraddle).Scan(&gotStraddleEnd, &gotStraddleGranted, &gotStraddleDeleted))
	require.NotNil(t, gotStraddleEnd)
	require.True(t, gotStraddleEnd.Equal(nmiEndedAt))
	require.NotNil(t, gotStraddleGranted)
	require.True(t, gotStraddleGranted.Equal(straddleStart.Add(720*time.Hour)))
	require.Nil(t, gotStraddleDeleted)

	// Verify post-cancel NMI perpetual row received a finite ends_at and was soft-deleted.
	var gotPostEnd, gotPostDeleted *time.Time
	require.NoError(t, rawPool.QueryRow(ctx, `SELECT ends_at, deleted_at FROM `+tbl("product_access")+` WHERE merchant_id=$1 AND id=$2`, mid, paPostCancel).Scan(&gotPostEnd, &gotPostDeleted))
	require.NotNil(t, gotPostEnd)
	require.True(t, gotPostEnd.After(postCancelStart))
	require.NotNil(t, gotPostDeleted)

	// Verify active NMI row was backfilled from invoice line service_ends_at.
	var gotActiveEnd, gotActiveDeleted *time.Time
	require.NoError(t, rawPool.QueryRow(ctx, `SELECT ends_at, deleted_at FROM `+tbl("product_access")+` WHERE merchant_id=$1 AND id=$2`, mid, paActive).Scan(&gotActiveEnd, &gotActiveDeleted))
	require.NotNil(t, gotActiveEnd)
	require.True(t, gotActiveEnd.Equal(activeServiceEnd))
	require.Nil(t, gotActiveDeleted)

	// Verify open-ended grant & grace rows are untouched.
	var grantEnd, graceEnd *time.Time
	require.NoError(t, rawPool.QueryRow(ctx, `SELECT ends_at FROM `+tbl("product_access")+` WHERE merchant_id=$1 AND id=$2`, mid, paGrant).Scan(&grantEnd))
	require.Nil(t, grantEnd)
	require.NoError(t, rawPool.QueryRow(ctx, `SELECT ends_at FROM `+tbl("product_access")+` WHERE merchant_id=$1 AND id=$2`, mid, paGrace).Scan(&graceEnd))
	require.Nil(t, graceEnd)

	// Verify CHECK constraint rejects any future perpetual subscription product_access insert.
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("product_access")+` (
		id, merchant_id, customer_id, product_id, source_type, source_id, starts_at, ends_at
	) VALUES ($1, $2, $3, $4, 'subscription', $5, $6, NULL)`,
		uuid.New(), mid, custID, prodID, subNMIActive.String(), now)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "23514", pgErr.Code)
	require.Equal(t, "product_access_subscription_finite_check", pgErr.ConstraintName)

	// Verify CHECK constraint rejects engine-owned ended subscription with NULL ended_at.
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("subscriptions")+` (
		merchant_id, id, customer_id, product_id, psp_id, rail, collection_policy, card_subscription,
		status, sub_status, cancel_type, ended_at, provider_read_at
	) VALUES ($1, $2, $3, $4, $5, 'nmi', 'engine', true, 'ended', 'user_cancel', 'user', NULL, NULL)`,
		mid, uuid.New(), custID, prodID, pspNMI)
	pgErr = nil
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "23514", pgErr.Code)
	require.Equal(t, "subscriptions_ended_requires_ended_at_check", pgErr.ConstraintName)

	// Verify unread imported provider subscription (DeclaredEnd{}) can still land undated until read.
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("subscriptions")+` (
		merchant_id, id, customer_id, product_id, psp_id, rail, collection_policy, card_subscription,
		status, sub_status, cancel_type, ended_at, provider_read_at
	) VALUES ($1, $2, $3, $4, $5, 'nmi', 'nmi_schedule', true, 'ended', 'legacy_unknown', 'unknown', NULL, NULL)`,
		mid, uuid.New(), custID, prodID, pspNMI)
	require.NoError(t, err)
}

func TestRecomputeCustomerAccess_DBInvariantsAndOrderIndependence(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}

	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "recomp_inv_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	mid := billing.MerchantID(uuid.New())
	mctx := merchant.WithID(ctx, mid)
	prodID := uuid.New()
	pspNMI := uuid.New()
	now := time.Date(2026, 3, 20, 12, 0, 0, 0, time.UTC)

	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "ri-"+mid.UUID().String()[:8])
	require.NoError(t, err)
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO billing.products (merchant_id, id, key, display_name, tier_group, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 'core', 1, false)`, mid.UUID(), prodID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO billing.psps (merchant_id, id, key, rail, environment, account_id) VALUES ($1, $2, 'nmi-1', 'nmi', 'live', 'gw-1')`, mid.UUID(), pspNMI)
		return err
	}))

	svc := NewEntitlementService(database, clockwork.NewFakeClockAt(now))

	t.Run("PushAccess rejects indefinite subscription grant", func(t *testing.T) {
		custID := uuid.New()
		_, err := svc.PushAccess(mctx, PushAccessParams{
			UserID:     custID.String(),
			CustomerID: custID,
			ProductID:  prodID,
			SourceType: models.AccessSourceSubscription,
			SourceID:   uuid.NewString(),
			Indefinite: true,
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "indefinite")
	})

	t.Run("schedule read then paid invoice backfills payment_id and enables EndActiveByPayment", func(t *testing.T) {
		custID := uuid.New()
		subID := uuid.New()
		payID := uuid.New()
		invID := uuid.New()
		pStart := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
		pEnd := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)

		// Step 1: Schedule read lands first (no paid invoice yet).
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
				merchant_id, id, customer_id, product_id, psp_id, rail, collection_policy, card_subscription,
				status, started_at, current_period_starts_at, current_period_ends_at, provider_access_default_snapshot, provider_read_at
			) VALUES ($1, $2, $3, $4, $5, 'nmi', 'nmi_schedule', true, 'active', $6, $6, $7, true, $8)`,
				mid.UUID(), subID, custID, prodID, pspNMI, pStart, pEnd, now)
			return err
		}))
		require.NoError(t, svc.RecomputeCustomerAccessAt(mctx, custID, now))

		var paID uuid.UUID
		var paPaymentID *uuid.UUID
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT id, payment_id FROM billing.product_access WHERE merchant_id=$1 AND customer_id=$2 AND source_type='subscription' AND deleted_at IS NULL`, mid.UUID(), custID).Scan(&paID, &paPaymentID)
		}))
		require.Nil(t, paPaymentID)

		// Step 2: Paid invoice + payment arrive later.
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO billing.invoices (
				merchant_id, id, customer_id, origin, status, payment_status, currency,
				subtotal, total, number, finalized_at, completed_at, collection_method, collection_owner,
				subscription_id, period_starts_at, period_ends_at, due_at
			) VALUES ($1, $2, $3, 'subscription', 'paid', 'succeeded', 'USD', 10000000, 10000000, 10, $5, $5, 'charge_automatically', 'nmi_schedule', $4, $5, $6, $5)`,
				mid.UUID(), invID, custID, subID, pStart, pEnd); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO billing.payments (
				merchant_id, id, customer_id, channel, rail, psp_id, subscription_id, invoice_id, amount, currency, occurred_at, transaction_id
			) VALUES ($1, $2, $3, 'rail', 'nmi', $4, $5, $6, 10000000, 'USD', $7, 'txn-1')`,
				mid.UUID(), payID, custID, pspNMI, subID, invID, pStart); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE billing.invoices SET payment_id = $3 WHERE merchant_id = $1 AND id = $2`,
				mid.UUID(), invID, payID); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO billing.invoice_lines (
				merchant_id, id, invoice_id, customer_id, "position", product_id, description,
				unit_amount, amount, ownership, billing_interval_hours, subscription_id
			) VALUES ($1, $2, $3, $4, 0, $5, 'Monthly', 10000000, 10000000, 'extend', 720, $6)`,
				mid.UUID(), uuid.New(), invID, custID, prodID, subID)
			return err
		}))
		require.NoError(t, svc.RecomputeCustomerAccessAt(mctx, custID, now))

		// Verify payment_id was backfilled in place (same row UUID).
		var paIDAfter uuid.UUID
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT id, payment_id FROM billing.product_access WHERE merchant_id=$1 AND customer_id=$2 AND source_type='subscription' AND deleted_at IS NULL`, mid.UUID(), custID).Scan(&paIDAfter, &paPaymentID)
		}))
		require.Equal(t, paID, paIDAfter)
		require.NotNil(t, paPaymentID)
		require.Equal(t, payID, *paPaymentID)

		// Verify EndActiveByPayment now revokes the window cleanly.
		require.NoError(t, svc.EndActiveByPayment(mctx, payID, models.AccessRevokeRefund))
		var revokedAt *time.Time
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT revoked_at FROM billing.product_access WHERE merchant_id=$1 AND id=$2`, mid.UUID(), paID).Scan(&revokedAt)
		}))
		require.NotNil(t, revokedAt)
	})

	t.Run("NMI 720h billing_interval_hours paid invoice materializes finite ends_at and converges across arrival orders", func(t *testing.T) {
		pStart := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
		endedAt := time.Date(2026, 3, 15, 0, 0, 0, 0, time.UTC)

		// Customer A: payment (checkout invoice with billing_interval_hours = 720, no period_ends_at) -> recompute -> terminal cancel -> recompute.
		custA, subA, payA, invA := uuid.New(), uuid.New(), uuid.New(), uuid.New()
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custA); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
				merchant_id, id, customer_id, product_id, psp_id, rail, collection_policy, card_subscription,
				status, started_at, provider_read_at
			) VALUES ($1, $2, $3, $4, $5, 'nmi', 'nmi_schedule', true, 'active', $6, $7)`,
				mid.UUID(), subA, custA, prodID, pspNMI, pStart, now); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO billing.invoices (
				merchant_id, id, customer_id, origin, status, payment_status, currency,
				subtotal, total, number, finalized_at, completed_at, collection_method, collection_owner
			) VALUES ($1, $2, $3, 'checkout', 'paid', 'succeeded', 'USD', 10000000, 10000000, 11, $4, $4, 'charge_automatically', 'nmi_schedule')`,
				mid.UUID(), invA, custA, pStart); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO billing.payments (
				merchant_id, id, customer_id, channel, rail, psp_id, subscription_id, invoice_id, amount, currency, occurred_at, transaction_id
			) VALUES ($1, $2, $3, 'rail', 'nmi', $4, $5, $6, 10000000, 'USD', $7, 'txn-a')`,
				mid.UUID(), payA, custA, pspNMI, subA, invA, pStart); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE billing.invoices SET payment_id = $3 WHERE merchant_id = $1 AND id = $2`,
				mid.UUID(), invA, payA); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO billing.invoice_lines (
				merchant_id, id, invoice_id, customer_id, "position", product_id, description,
				unit_amount, amount, ownership, billing_interval_hours, subscription_id
			) VALUES ($1, $2, $3, $4, 0, $5, 'NMI 30d', 10000000, 10000000, 'extend', 720, $6)`,
				mid.UUID(), uuid.New(), invA, custA, prodID, subA)
			return err
		}))
		require.NoError(t, svc.RecomputeCustomerAccessAt(mctx, custA, now))

		// First recompute must produce finite starts_at + 720h (never NULL).
		var endA1 *time.Time
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT ends_at FROM billing.product_access WHERE merchant_id=$1 AND customer_id=$2 AND source_type='subscription' AND deleted_at IS NULL`, mid.UUID(), custA).Scan(&endA1)
		}))
		require.NotNil(t, endA1)
		require.True(t, endA1.Equal(pStart.Add(720*time.Hour)))

		// Now terminal cancel lands after payment.
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE billing.subscriptions SET status='ended', sub_status='user_cancel', cancel_type='user', canceled_at=$3, ended_at=$3 WHERE merchant_id=$1 AND id=$2`,
				mid.UUID(), subA, endedAt)
			return err
		}))
		require.NoError(t, svc.RecomputeCustomerAccessAt(mctx, custA, now))

		// Customer B: terminal cancel already landed before payment -> recompute.
		custB, subB, payB, invB := uuid.New(), uuid.New(), uuid.New(), uuid.New()
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custB); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
				merchant_id, id, customer_id, product_id, psp_id, rail, collection_policy, card_subscription,
				status, sub_status, cancel_type, started_at, canceled_at, ended_at, provider_read_at
			) VALUES ($1, $2, $3, $4, $5, 'nmi', 'nmi_schedule', true, 'ended', 'user_cancel', 'user', $6, $7, $7, $8)`,
				mid.UUID(), subB, custB, prodID, pspNMI, pStart, endedAt, now); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO billing.invoices (
				merchant_id, id, customer_id, origin, status, payment_status, currency,
				subtotal, total, number, finalized_at, completed_at, collection_method, collection_owner
			) VALUES ($1, $2, $3, 'checkout', 'paid', 'succeeded', 'USD', 10000000, 10000000, 12, $4, $4, 'charge_automatically', 'nmi_schedule')`,
				mid.UUID(), invB, custB, pStart); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO billing.payments (
				merchant_id, id, customer_id, channel, rail, psp_id, subscription_id, invoice_id, amount, currency, occurred_at, transaction_id
			) VALUES ($1, $2, $3, 'rail', 'nmi', $4, $5, $6, 10000000, 'USD', $7, 'txn-b')`,
				mid.UUID(), payB, custB, pspNMI, subB, invB, pStart); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE billing.invoices SET payment_id = $3 WHERE merchant_id = $1 AND id = $2`,
				mid.UUID(), invB, payB); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO billing.invoice_lines (
				merchant_id, id, invoice_id, customer_id, "position", product_id, description,
				unit_amount, amount, ownership, billing_interval_hours, subscription_id
			) VALUES ($1, $2, $3, $4, 0, $5, 'NMI 30d', 10000000, 10000000, 'extend', 720, $6)`,
				mid.UUID(), uuid.New(), invB, custB, prodID, subB)
			return err
		}))
		require.NoError(t, svc.RecomputeCustomerAccessAt(mctx, custB, now))

		// Both customers must converge to identical [pStart, endedAt) access.
		var startA, startB time.Time
		var endA, endB *time.Time
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `SELECT starts_at, ends_at FROM billing.product_access WHERE merchant_id=$1 AND customer_id=$2 AND source_type='subscription' AND deleted_at IS NULL`, mid.UUID(), custA).Scan(&startA, &endA); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `SELECT starts_at, ends_at FROM billing.product_access WHERE merchant_id=$1 AND customer_id=$2 AND source_type='subscription' AND deleted_at IS NULL`, mid.UUID(), custB).Scan(&startB, &endB)
		}))
		require.True(t, startA.Equal(startB))
		require.NotNil(t, endA)
		require.NotNil(t, endB)
		require.True(t, endA.Equal(endedAt))
		require.True(t, endB.Equal(endedAt))

		// Verify Access.Grant rejects indefinite subscription grant directly.
		err := database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			_, _, err := NewAccess(database.NewWithPgxTx(tx).Gen(ctx), mid.UUID(), func() time.Time { return now }).Grant(ctx, GrantInput{
				Customer: custA,
				Product:  prodID,
				Source:   models.AccessSourceSubscription,
				SourceID: subA.String(),
				StartsAt: now,
				EndsAt:   nil,
			})
			return err
		})
		require.Error(t, err)
		require.False(t, errors.Is(err, pgx.ErrNoRows))
		require.Contains(t, err.Error(), "finite end")
	})
}
