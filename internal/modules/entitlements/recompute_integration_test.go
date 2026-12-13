//go:build integration

package entitlements

import (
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
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
)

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
			_, err := tx.Exec(ctx, `UPDATE billing.subscriptions SET status='ended', dunning_state=NULL, end_reason='user', canceled_at=$3, ended_at=$3 WHERE merchant_id=$1 AND id=$2`,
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
				status, end_reason, started_at, canceled_at, ended_at, provider_read_at
			) VALUES ($1, $2, $3, $4, $5, 'nmi', 'nmi_schedule', true, 'ended', 'user', $6, $7, $7, $8)`,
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

	t.Run("provider-discovered schedule derives deterministic start and paid backfill pulls sync-time starts_at back", func(t *testing.T) {
		syncDay := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
		startedAt := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
		periodEnd := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
		derivedStart := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)
		realPaidStart := time.Date(2026, 11, 28, 15, 0, 0, 0, time.UTC)

		// 1. Provider-discovered subscription (book_as_of IS NULL, current_period_starts_at IS NULL)
		// with known monthly price derives starts_at = periodEnd - 1 month instead of syncDay.
		custDisc, subDisc, priceMonthly := uuid.New(), uuid.New(), uuid.New()
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO billing.prices (
				merchant_id, id, product_id, key, public_id, kind, amount, currency, billing_interval_months, archived, revision, edits
			) VALUES ($1, $2, $3, 'pro-mo-disc', 'price_pro_mo_disc', 'fixed', 10000000, 'USD', 1, false, 1, 0)`,
				mid.UUID(), priceMonthly, prodID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custDisc); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
				merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription,
				status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at, provider_access_default_snapshot
			) VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 'active', $7, NULL, $8, $9, true)`,
				mid.UUID(), subDisc, custDisc, prodID, priceMonthly, pspNMI, startedAt, periodEnd, syncDay)
			return err
		}))
		require.NoError(t, svc.RecomputeCustomerAccessAt(mctx, custDisc, syncDay))

		var gotDiscStart time.Time
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT starts_at FROM billing.product_access WHERE merchant_id=$1 AND customer_id=$2 AND source_type='subscription' AND deleted_at IS NULL`,
				mid.UUID(), custDisc).Scan(&gotDiscStart)
		}))
		require.True(t, gotDiscStart.Equal(derivedStart), "provider-discovered schedule must derive %s, got %s", derivedStart, gotDiscStart)

		// 2. Existing stale unbacked sync-time row (payment_id IS NULL, starts_at = syncDay)
		// must have its starts_at pulled back to realPaidStart and payment_id attached when
		// payment backfill lands.
		custPull, subPull, staleRowID, payPull, invPull := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custPull); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
				merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription,
				status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at, provider_access_default_snapshot
			) VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 'active', $7, $8, $9, $10, true)`,
				mid.UUID(), subPull, custPull, prodID, priceMonthly, pspNMI, startedAt, realPaidStart, periodEnd, syncDay); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO billing.product_access (
				merchant_id, id, customer_id, product_id, source_type, source_id, payment_id, starts_at, ends_at, granted_ends_at
			) VALUES ($1, $2, $3, $4, 'subscription', $5, NULL, $6, $7, $7)`,
				mid.UUID(), staleRowID, custPull, prodID, subPull.String(), syncDay, periodEnd); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO billing.invoices (
				merchant_id, id, customer_id, origin, status, payment_status, currency,
				subtotal, total, number, finalized_at, completed_at, collection_method, collection_owner,
				subscription_id, period_starts_at, period_ends_at, due_at
			) VALUES ($1, $2, $3, 'subscription', 'paid', 'succeeded', 'USD', 10000000, 10000000, 13, $4, $4, 'charge_automatically', 'nmi_schedule', $5, $4, $6, $4)`,
				mid.UUID(), invPull, custPull, realPaidStart, subPull, periodEnd); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO billing.payments (
				merchant_id, id, customer_id, channel, rail, psp_id, subscription_id, invoice_id, amount, currency, occurred_at, transaction_id
			) VALUES ($1, $2, $3, 'rail', 'nmi', $4, $5, $6, 10000000, 'USD', $7, 'txn-pull-1')`,
				mid.UUID(), payPull, custPull, pspNMI, subPull, invPull, realPaidStart); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE billing.invoices SET payment_id = $3 WHERE merchant_id = $1 AND id = $2`,
				mid.UUID(), invPull, payPull); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO billing.invoice_lines (
				merchant_id, id, invoice_id, customer_id, "position", product_id, description,
				unit_amount, amount, ownership, billing_interval_months, subscription_id
			) VALUES ($1, $2, $3, $4, 0, $5, 'NMI Monthly', 10000000, 10000000, 'extend', 1, $6)`,
				mid.UUID(), uuid.New(), invPull, custPull, prodID, subPull)
			return err
		}))

		require.NoError(t, svc.RecomputeCustomerAccessAt(mctx, custPull, syncDay))

		var pulledID uuid.UUID
		var pulledPaymentID *uuid.UUID
		var pulledStart time.Time
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT id, payment_id, starts_at FROM billing.product_access WHERE merchant_id=$1 AND customer_id=$2 AND source_type='subscription' AND deleted_at IS NULL`,
				mid.UUID(), custPull).Scan(&pulledID, &pulledPaymentID, &pulledStart)
		}))
		require.Equal(t, staleRowID, pulledID, "in-place update must preserve row UUID")
		require.NotNil(t, pulledPaymentID)
		require.Equal(t, payPull, *pulledPaymentID)
		require.True(t, pulledStart.Equal(realPaidStart), "must pull starts_at back from syncDay to %s, got %s", realPaidStart, pulledStart)
	})
}
