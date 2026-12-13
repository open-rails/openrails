//go:build integration

package entitlements

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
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

type accessRowSnapshot struct {
	ProductID     uuid.UUID
	SourceType    string
	HasPaymentID  bool
	StartsAt      time.Time
	EndsAt        *time.Time
	GrantedEndsAt *time.Time
	RevokedAt     *time.Time
	RevokeReason  *string
	Quantity      *int32
}

func snapshotCustomerAccess(t *testing.T, ctx context.Context, database *db.DB, mid, custID uuid.UUID) []accessRowSnapshot {
	t.Helper()
	var rows []accessRowSnapshot
	err := database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		qrows, err := tx.Query(ctx, `
			SELECT product_id, source_type, payment_id IS NOT NULL, starts_at, ends_at, granted_ends_at, revoked_at, revoke_reason, quantity
			FROM billing.product_access
			WHERE merchant_id = $1 AND customer_id = $2 AND deleted_at IS NULL
			ORDER BY source_type, product_id, starts_at, ends_at NULLS LAST, revoked_at NULLS LAST`, mid, custID)
		if err != nil {
			return err
		}
		defer qrows.Close()
		for qrows.Next() {
			var r accessRowSnapshot
			if err := qrows.Scan(&r.ProductID, &r.SourceType, &r.HasPaymentID, &r.StartsAt, &r.EndsAt, &r.GrantedEndsAt, &r.RevokedAt, &r.RevokeReason, &r.Quantity); err != nil {
				return err
			}
			r.StartsAt = r.StartsAt.UTC()
			r.EndsAt = utcTimePtr(r.EndsAt)
			r.GrantedEndsAt = utcTimePtr(r.GrantedEndsAt)
			r.RevokedAt = utcTimePtr(r.RevokedAt)
			rows = append(rows, r)
		}
		return qrows.Err()
	})
	require.NoError(t, err)
	return rows
}

func requireSameAccessSnapshots(t *testing.T, a, b []accessRowSnapshot, msgAndArgs ...any) {
	t.Helper()
	require.Len(t, a, len(b), msgAndArgs...)
	for i := range a {
		require.Equal(t, a[i].ProductID, b[i].ProductID, "row %d product_id", i)
		require.Equal(t, a[i].SourceType, b[i].SourceType, "row %d source_type", i)
		require.Equal(t, a[i].HasPaymentID, b[i].HasPaymentID, "row %d has_payment_id", i)
		require.True(t, a[i].StartsAt.Equal(b[i].StartsAt), "row %d starts_at: %s vs %s", i, a[i].StartsAt, b[i].StartsAt)
		require.True(t, sameTimePtr(a[i].EndsAt, b[i].EndsAt), "row %d ends_at: %v vs %v", i, a[i].EndsAt, b[i].EndsAt)
		require.True(t, sameTimePtr(a[i].GrantedEndsAt, b[i].GrantedEndsAt), "row %d granted_ends_at: %v vs %v", i, a[i].GrantedEndsAt, b[i].GrantedEndsAt)
		require.True(t, sameTimePtr(a[i].RevokedAt, b[i].RevokedAt), "row %d revoked_at: %v vs %v", i, a[i].RevokedAt, b[i].RevokedAt)
		require.Equal(t, a[i].RevokeReason, b[i].RevokeReason, "row %d revoke_reason", i)
		require.Equal(t, a[i].Quantity, b[i].Quantity, "row %d quantity", i)
	}
}

func TestEntitlementsProjection_OrderIndependencePG18(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}

	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "ent_ord_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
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

	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "oi-"+mid.UUID().String()[:8])
	require.NoError(t, err)
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO billing.products (merchant_id, id, key, display_name, tier_group, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 'core', 1, false)`, mid.UUID(), prodID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO billing.psps (merchant_id, id, key, rail, environment, account_id) VALUES ($1, $2, 'nmi-1', 'nmi', 'live', 'gw-1')`, mid.UUID(), pspNMI)
		return err
	}))

	svc := NewEntitlementService(database, clockwork.NewFakeClockAt(now))

	var invSeq int64 = 100
	nextInvNum := func() int64 {
		invSeq++
		return invSeq
	}

	insertPaidSubInvoice := func(tx pgx.Tx, custID, subID, payID, invID uuid.UUID, pStart, pEnd time.Time, txnID string) error {
		if _, err := tx.Exec(ctx, `INSERT INTO billing.invoices (
			merchant_id, id, customer_id, origin, status, payment_status, currency,
			subtotal, total, number, finalized_at, completed_at, collection_method, collection_owner,
			subscription_id, period_starts_at, period_ends_at, due_at
		) VALUES ($1, $2, $3, 'subscription', 'paid', 'succeeded', 'USD', 10000000, 10000000, $4, $6, $6, 'charge_automatically', 'nmi_schedule', $5, $6, $7, $6)`,
			mid.UUID(), invID, custID, nextInvNum(), subID, pStart, pEnd); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO billing.payments (
			merchant_id, id, customer_id, channel, rail, psp_id, subscription_id, invoice_id, amount, currency, occurred_at, transaction_id
		) VALUES ($1, $2, $3, 'rail', 'nmi', $4, $5, $6, 10000000, 'USD', $7, $8)`,
			mid.UUID(), payID, custID, pspNMI, subID, invID, pStart, txnID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE billing.invoices SET payment_id = $3 WHERE merchant_id = $1 AND id = $2`,
			mid.UUID(), invID, payID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO billing.invoice_lines (
			merchant_id, id, invoice_id, customer_id, "position", product_id, description,
			unit_amount, amount, ownership, billing_interval_hours, provider_access_default, subscription_id
		) VALUES ($1, $2, $3, $4, 0, $5, 'Monthly', 10000000, 10000000, 'extend', 720, true, $6)`,
			mid.UUID(), uuid.New(), invID, custID, prodID, subID)
		return err
	}

	t.Run("stale intermediate read then corrected read leaves no leaked subscription window", func(t *testing.T) {
		staleStart := time.Date(2026, 2, 20, 0, 0, 0, 0, time.UTC)
		staleEnd := time.Date(2026, 4, 15, 0, 0, 0, 0, time.UTC)
		realStart := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
		realEnd := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)

		// Customer A: stale intermediate read (different start & end) -> recompute -> corrected read -> recompute.
		custA, subA := uuid.New(), uuid.New()
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custA); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
				merchant_id, id, customer_id, product_id, psp_id, rail, collection_policy, card_subscription,
				status, started_at, current_period_starts_at, current_period_ends_at, provider_access_default_snapshot, provider_read_at
			) VALUES ($1, $2, $3, $4, $5, 'nmi', 'nmi_schedule', true, 'active', $6, $6, $7, true, $8)`,
				mid.UUID(), subA, custA, prodID, pspNMI, staleStart, staleEnd, now)
			return err
		}))
		require.NoError(t, svc.RecomputeCustomerAccessAt(mctx, custA, now))

		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE billing.subscriptions
				SET started_at = $3, current_period_starts_at = $3, current_period_ends_at = $4
				WHERE merchant_id = $1 AND id = $2`, mid.UUID(), subA, realStart, realEnd)
			return err
		}))
		require.NoError(t, svc.RecomputeCustomerAccessAt(mctx, custA, now))

		// Customer B: stale intermediate read (same start, wrong end) -> recompute -> corrected read -> recompute.
		custB, subB := uuid.New(), uuid.New()
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custB); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
				merchant_id, id, customer_id, product_id, psp_id, rail, collection_policy, card_subscription,
				status, started_at, current_period_starts_at, current_period_ends_at, provider_access_default_snapshot, provider_read_at
			) VALUES ($1, $2, $3, $4, $5, 'nmi', 'nmi_schedule', true, 'active', $6, $6, $7, true, $8)`,
				mid.UUID(), subB, custB, prodID, pspNMI, realStart, staleEnd, now)
			return err
		}))
		require.NoError(t, svc.RecomputeCustomerAccessAt(mctx, custB, now))

		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE billing.subscriptions SET current_period_ends_at = $3 WHERE merchant_id = $1 AND id = $2`,
				mid.UUID(), subB, realEnd)
			return err
		}))
		require.NoError(t, svc.RecomputeCustomerAccessAt(mctx, custB, now))

		// Customer C: only the corrected read ever landed.
		custC, subC := uuid.New(), uuid.New()
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custC); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
				merchant_id, id, customer_id, product_id, psp_id, rail, collection_policy, card_subscription,
				status, started_at, current_period_starts_at, current_period_ends_at, provider_access_default_snapshot, provider_read_at
			) VALUES ($1, $2, $3, $4, $5, 'nmi', 'nmi_schedule', true, 'active', $6, $6, $7, true, $8)`,
				mid.UUID(), subC, custC, prodID, pspNMI, realStart, realEnd, now)
			return err
		}))
		require.NoError(t, svc.RecomputeCustomerAccessAt(mctx, custC, now))

		snapA := snapshotCustomerAccess(t, mctx, database, mid.UUID(), custA)
		snapB := snapshotCustomerAccess(t, mctx, database, mid.UUID(), custB)
		snapC := snapshotCustomerAccess(t, mctx, database, mid.UUID(), custC)
		requireSameAccessSnapshots(t, snapA, snapC, "different-start stale read must converge to corrected read")
		requireSameAccessSnapshots(t, snapB, snapC, "same-start wrong-end stale read must converge to corrected read")
	})

	t.Run("book_history survives transient overlapping subscription window and restores on retraction", func(t *testing.T) {
		bhStart := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		bhEnd := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
		earlierSubStart := time.Date(2025, 12, 15, 0, 0, 0, 0, time.UTC)
		partialSubStart := time.Date(2026, 2, 15, 0, 0, 0, 0, time.UTC)
		subEnd := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)

		// Customer A: full overlap transient subscription window -> retraction.
		// Customer B: partial overlap transient subscription window -> retraction.
		// Customer C: book_history only (never saw transient window).
		custA, subA := uuid.New(), uuid.New()
		custB, subB := uuid.New(), uuid.New()
		custC, subC := uuid.New(), uuid.New()

		seedBookSub := func(custID, subID uuid.UUID) {
			require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
					merchant_id, id, customer_id, product_id, psp_id, rail, collection_policy, card_subscription,
					status, provider_access_default_snapshot
				) VALUES ($1, $2, $3, $4, $5, 'nmi', 'nmi_schedule', true, 'active', true)`,
					mid.UUID(), subID, custID, prodID, pspNMI); err != nil {
					return err
				}
				_, err := tx.Exec(ctx, `INSERT INTO billing.product_access (
					merchant_id, customer_id, product_id, source_type, source_id, starts_at, ends_at, granted_ends_at
				) VALUES ($1, $2, $3, 'book_history', $4, $5, $6, $6)`,
					mid.UUID(), custID, prodID, subID.String(), bhStart, bhEnd)
				return err
			}))
		}
		seedBookSub(custA, subA)
		seedBookSub(custB, subB)
		seedBookSub(custC, subC)

		// Step 1: Apply transient subscription windows on A (full overlap) and B (partial overlap).
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `UPDATE billing.subscriptions SET started_at=$3, current_period_starts_at=$3, current_period_ends_at=$4, provider_read_at=$5 WHERE merchant_id=$1 AND id=$2`,
				mid.UUID(), subA, earlierSubStart, subEnd, now); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE billing.subscriptions SET started_at=$3, current_period_starts_at=$3, current_period_ends_at=$4, provider_read_at=$5 WHERE merchant_id=$1 AND id=$2`,
				mid.UUID(), subB, partialSubStart, subEnd, now)
			return err
		}))
		require.NoError(t, svc.RecomputeCustomerAccessAt(mctx, custA, now))
		require.NoError(t, svc.RecomputeCustomerAccessAt(mctx, custB, now))
		require.NoError(t, svc.RecomputeCustomerAccessAt(mctx, custC, now))

		// While A's book_history is subsumed, verify members-style effective span query sees ZERO span for book_history.
		var effectiveBH int
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `
				SELECT count(*) FROM billing.product_access
				WHERE merchant_id = $1 AND customer_id = $2 AND source_type = 'book_history' AND deleted_at IS NULL
				  AND starts_at < least(COALESCE(ends_at, 'infinity'), COALESCE(revoked_at, 'infinity'))`, mid.UUID(), custA).Scan(&effectiveBH)
		}))
		require.Zero(t, effectiveBH, "superseded book_history must contribute zero span to members while subsumed")

		// Step 2: Retract the transient subscription windows on A and B.
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `UPDATE billing.subscriptions SET current_period_starts_at=NULL, current_period_ends_at=NULL WHERE merchant_id=$1 AND id=$2`, mid.UUID(), subA); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE billing.subscriptions SET current_period_starts_at=NULL, current_period_ends_at=NULL WHERE merchant_id=$1 AND id=$2`, mid.UUID(), subB)
			return err
		}))
		require.NoError(t, svc.RecomputeCustomerAccessAt(mctx, custA, now))
		require.NoError(t, svc.RecomputeCustomerAccessAt(mctx, custB, now))

		snapA := snapshotCustomerAccess(t, mctx, database, mid.UUID(), custA)
		snapB := snapshotCustomerAccess(t, mctx, database, mid.UUID(), custB)
		snapC := snapshotCustomerAccess(t, mctx, database, mid.UUID(), custC)
		requireSameAccessSnapshots(t, snapA, snapC, "full-overlap book_history must restore identically after transient sub retracts")
		requireSameAccessSnapshots(t, snapB, snapC, "partial-overlap book_history must restore identically after transient sub retracts")
	})

	t.Run("decline then delayed renewal then next cycle decline matches renewal then next cycle decline", func(t *testing.T) {
		c1Start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		c1End := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
		c2End := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
		tDecline1 := time.Date(2026, 2, 3, 12, 0, 0, 0, time.UTC)
		tRecovery := time.Date(2026, 2, 5, 12, 0, 0, 0, time.UTC)
		tDecline2 := time.Date(2026, 3, 3, 12, 0, 0, 0, time.UTC)

		suspendPol := DunningAccessPolicy{SuspendDuringDunning: true}
		recomputeWithPol := func(custID uuid.UUID, pol DunningAccessPolicy, at time.Time) {
			require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
				return RecomputeCustomerAccessWithPolicy(ctx, tx, mid.UUID(), custID, pol, at)
			}))
		}

		// Customer A: Cycle 1 -> Feb 3 decline (opens & revokes grace) -> Feb 5 renewal payment -> Mar 3 next cycle decline.
		custA, subA := uuid.New(), uuid.New()
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custA); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
				merchant_id, id, customer_id, product_id, psp_id, rail, collection_policy, card_subscription,
				status, started_at, current_period_starts_at, current_period_ends_at, provider_access_default_snapshot, provider_read_at
			) VALUES ($1, $2, $3, $4, $5, 'nmi', 'nmi_schedule', true, 'active', $6, $6, $7, true, $6)`,
				mid.UUID(), subA, custA, prodID, pspNMI, c1Start, c1End); err != nil {
				return err
			}
			return insertPaidSubInvoice(tx, custA, subA, uuid.New(), uuid.New(), c1Start, c1End, "d-a-1")
		}))
		recomputeWithPol(custA, suspendPol, c1Start.Add(time.Hour))

		// Feb 3 decline -> status past_due -> revokes live grace [Feb 1, nil) at Feb 3.
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE billing.subscriptions SET status = 'past_due' WHERE merchant_id = $1 AND id = $2`, mid.UUID(), subA)
			return err
		}))
		recomputeWithPol(custA, suspendPol, tDecline1)

		// Feb 5 delayed renewal succeeds -> Cycle 2 paid [Feb 1, Mar 1), active.
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `UPDATE billing.subscriptions SET status = 'active', current_period_starts_at = $3, current_period_ends_at = $4 WHERE merchant_id = $1 AND id = $2`,
				mid.UUID(), subA, c1End, c2End); err != nil {
				return err
			}
			return insertPaidSubInvoice(tx, custA, subA, uuid.New(), uuid.New(), c1End, c2End, "d-a-2")
		}))
		recomputeWithPol(custA, suspendPol, tRecovery)

		// Mar 3 next cycle decline -> past_due.
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE billing.subscriptions SET status = 'past_due' WHERE merchant_id = $1 AND id = $2`, mid.UUID(), subA)
			return err
		}))
		recomputeWithPol(custA, suspendPol, tDecline2)

		// Customer B: Cycle 1 -> timely Cycle 2 renewal (no Feb 3 decline) -> Mar 3 next cycle decline.
		custB, subB := uuid.New(), uuid.New()
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custB); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
				merchant_id, id, customer_id, product_id, psp_id, rail, collection_policy, card_subscription,
				status, started_at, current_period_starts_at, current_period_ends_at, provider_access_default_snapshot, provider_read_at
			) VALUES ($1, $2, $3, $4, $5, 'nmi', 'nmi_schedule', true, 'active', $6, $7, $8, true, $7)`,
				mid.UUID(), subB, custB, prodID, pspNMI, c1Start, c1End, c2End); err != nil {
				return err
			}
			if err := insertPaidSubInvoice(tx, custB, subB, uuid.New(), uuid.New(), c1Start, c1End, "d-b-1"); err != nil {
				return err
			}
			return insertPaidSubInvoice(tx, custB, subB, uuid.New(), uuid.New(), c1End, c2End, "d-b-2")
		}))
		recomputeWithPol(custB, suspendPol, tRecovery)

		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE billing.subscriptions SET status = 'past_due' WHERE merchant_id = $1 AND id = $2`, mid.UUID(), subB)
			return err
		}))
		recomputeWithPol(custB, suspendPol, tDecline2)

		snapA := snapshotCustomerAccess(t, mctx, database, mid.UUID(), custA)
		snapB := snapshotCustomerAccess(t, mctx, database, mid.UUID(), custB)
		requireSameAccessSnapshots(t, snapA, snapB, "decline -> renewal -> next decline must converge identically to renewal -> next decline")
	})

	t.Run("schedule read then paid invoice converges identically to paid invoice then schedule read", func(t *testing.T) {
		pStart := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
		pEnd := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)

		// Customer A: schedule read -> recompute -> paid invoice -> recompute.
		custA, subA, payA := uuid.New(), uuid.New(), uuid.New()
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custA); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
				merchant_id, id, customer_id, product_id, psp_id, rail, collection_policy, card_subscription,
				status, started_at, current_period_starts_at, current_period_ends_at, provider_access_default_snapshot, provider_read_at
			) VALUES ($1, $2, $3, $4, $5, 'nmi', 'nmi_schedule', true, 'active', $6, $6, $7, true, $8)`,
				mid.UUID(), subA, custA, prodID, pspNMI, pStart, pEnd, now)
			return err
		}))
		require.NoError(t, svc.RecomputeCustomerAccessAt(mctx, custA, now))

		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			return insertPaidSubInvoice(tx, custA, subA, payA, uuid.New(), pStart, pEnd, "sp-a")
		}))
		require.NoError(t, svc.RecomputeCustomerAccessAt(mctx, custA, now))

		// Customer B: paid invoice -> recompute -> schedule read -> recompute.
		custB, subB, payB := uuid.New(), uuid.New(), uuid.New()
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custB); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
				merchant_id, id, customer_id, product_id, psp_id, rail, collection_policy, card_subscription,
				status, started_at, provider_access_default_snapshot
			) VALUES ($1, $2, $3, $4, $5, 'nmi', 'nmi_schedule', true, 'active', $6, true)`,
				mid.UUID(), subB, custB, prodID, pspNMI, pStart); err != nil {
				return err
			}
			return insertPaidSubInvoice(tx, custB, subB, payB, uuid.New(), pStart, pEnd, "sp-b")
		}))
		require.NoError(t, svc.RecomputeCustomerAccessAt(mctx, custB, now))

		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE billing.subscriptions
				SET current_period_starts_at = $3, current_period_ends_at = $4, provider_read_at = $5
				WHERE merchant_id = $1 AND id = $2`, mid.UUID(), subB, pStart, pEnd, now)
			return err
		}))
		require.NoError(t, svc.RecomputeCustomerAccessAt(mctx, custB, now))

		snapA := snapshotCustomerAccess(t, mctx, database, mid.UUID(), custA)
		snapB := snapshotCustomerAccess(t, mctx, database, mid.UUID(), custB)
		requireSameAccessSnapshots(t, snapA, snapB, "schedule -> invoice and invoice -> schedule must converge identically")

		var gotPayA, gotPayB *uuid.UUID
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `SELECT payment_id FROM billing.product_access WHERE merchant_id=$1 AND customer_id=$2 AND source_type='subscription' AND deleted_at IS NULL`, mid.UUID(), custA).Scan(&gotPayA); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `SELECT payment_id FROM billing.product_access WHERE merchant_id=$1 AND customer_id=$2 AND source_type='subscription' AND deleted_at IS NULL`, mid.UUID(), custB).Scan(&gotPayB)
		}))
		require.NotNil(t, gotPayA)
		require.NotNil(t, gotPayB)
		require.Equal(t, payA, *gotPayA)
		require.Equal(t, payB, *gotPayB)
	})

	t.Run("out-of-order late-discovered duration purchases stack deterministically by payment occurred_at", func(t *testing.T) {
		t1 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
		t2 := time.Date(2026, 3, 10, 10, 0, 0, 0, time.UTC)
		dur1 := 30 * 24 * time.Hour // 30d
		dur2 := 10 * 24 * time.Hour // 10d

		seedPayment := func(tx pgx.Tx, custID, payID uuid.UUID, occurredAt time.Time, durHours int, txnID string) error {
			invID := uuid.New()
			if _, err := tx.Exec(ctx, `INSERT INTO billing.invoices (
				merchant_id, id, customer_id, origin, status, payment_status, currency,
				subtotal, total, number, finalized_at, completed_at, collection_method, collection_owner
			) VALUES ($1, $2, $3, 'checkout', 'paid', 'succeeded', 'USD', 10000000, 10000000, $4, $5, $5, 'charge_automatically', 'nmi_schedule')`,
				mid.UUID(), invID, custID, nextInvNum(), occurredAt); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO billing.payments (
				merchant_id, id, customer_id, channel, rail, psp_id, invoice_id, amount, currency, occurred_at, transaction_id
			) VALUES ($1, $2, $3, 'rail', 'nmi', $4, $5, 10000000, 'USD', $6, $7)`,
				mid.UUID(), payID, custID, pspNMI, invID, occurredAt, txnID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE billing.invoices SET payment_id = $3 WHERE merchant_id = $1 AND id = $2`,
				mid.UUID(), invID, payID); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO billing.invoice_lines (
				merchant_id, id, invoice_id, customer_id, "position", product_id, description,
				quantity, unit_amount, amount, ownership, access_duration_hours
			) VALUES ($1, $2, $3, $4, 0, $5, 'Pass', 1, 10000000, 10000000, 'extend', $6)`,
				mid.UUID(), uuid.New(), invID, custID, prodID, durHours)
			return err
		}

		// Customer A: P1 (occurred Mar 1, 30d) discovered first, P2 (occurred Mar 10, 10d) discovered second.
		custA, payA1, payA2 := uuid.New(), uuid.New(), uuid.New()
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custA); err != nil {
				return err
			}
			if err := seedPayment(tx, custA, payA1, t1, 720, "p-a-1"); err != nil {
				return err
			}
			return seedPayment(tx, custA, payA2, t2, 240, "p-a-2")
		}))
		_, err := svc.PushAccess(mctx, PushAccessParams{
			UserID: custA.String(), CustomerID: custA, ProductID: prodID,
			SourceType: models.AccessSourcePurchase, SourceID: "pass-1", PaymentID: &payA1, Duration: &dur1,
		})
		require.NoError(t, err)
		_, err = svc.PushAccess(mctx, PushAccessParams{
			UserID: custA.String(), CustomerID: custA, ProductID: prodID,
			SourceType: models.AccessSourcePurchase, SourceID: "pass-2", PaymentID: &payA2, Duration: &dur2,
		})
		require.NoError(t, err)

		// Customer B: P2 (occurred Mar 10, 10d) discovered FIRST, P1 (occurred Mar 1, 30d) discovered SECOND.
		custB, payB1, payB2 := uuid.New(), uuid.New(), uuid.New()
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custB); err != nil {
				return err
			}
			if err := seedPayment(tx, custB, payB1, t1, 720, "p-b-1"); err != nil {
				return err
			}
			return seedPayment(tx, custB, payB2, t2, 240, "p-b-2")
		}))
		_, err = svc.PushAccess(mctx, PushAccessParams{
			UserID: custB.String(), CustomerID: custB, ProductID: prodID,
			SourceType: models.AccessSourcePurchase, SourceID: "pass-2", PaymentID: &payB2, Duration: &dur2,
		})
		require.NoError(t, err)
		_, err = svc.PushAccess(mctx, PushAccessParams{
			UserID: custB.String(), CustomerID: custB, ProductID: prodID,
			SourceType: models.AccessSourcePurchase, SourceID: "pass-1", PaymentID: &payB1, Duration: &dur1,
		})
		require.NoError(t, err)

		// Verify identical right after PushAccess AND after RecomputeCustomerAccessAt.
		snapAPush := snapshotCustomerAccess(t, mctx, database, mid.UUID(), custA)
		snapBPush := snapshotCustomerAccess(t, mctx, database, mid.UUID(), custB)
		requireSameAccessSnapshots(t, snapAPush, snapBPush, "PushAccess must stack duration purchases deterministically")

		require.NoError(t, svc.RecomputeCustomerAccessAt(mctx, custA, now))
		require.NoError(t, svc.RecomputeCustomerAccessAt(mctx, custB, now))
		snapARecomp := snapshotCustomerAccess(t, mctx, database, mid.UUID(), custA)
		snapBRecomp := snapshotCustomerAccess(t, mctx, database, mid.UUID(), custB)
		requireSameAccessSnapshots(t, snapARecomp, snapBRecomp, "RecomputeCustomerAccessAt must preserve deterministic duration-purchase stacking")
		requireSameAccessSnapshots(t, snapAPush, snapARecomp, "RecomputeCustomerAccessAt must be a no-op on already-stacked purchases")

		// Verify exact expected windows: pass-1 = [t1, t1+30d), pass-2 = [t1+30d, t1+40d).
		type srcWin struct {
			src   string
			start time.Time
			end   time.Time
		}
		readWins := func(custID uuid.UUID) []srcWin {
			var out []srcWin
			require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
				qrows, err := tx.Query(ctx, `SELECT source_id, starts_at, ends_at FROM billing.product_access WHERE merchant_id=$1 AND customer_id=$2 AND source_type='purchase' AND deleted_at IS NULL`, mid.UUID(), custID)
				if err != nil {
					return err
				}
				defer qrows.Close()
				for qrows.Next() {
					var w srcWin
					if err := qrows.Scan(&w.src, &w.start, &w.end); err != nil {
						return err
					}
					out = append(out, w)
				}
				return qrows.Err()
			}))
			slices.SortFunc(out, func(a, b srcWin) int { return strings.Compare(a.src, b.src) })
			return out
		}
		for _, wins := range [][]srcWin{readWins(custA), readWins(custB)} {
			require.Len(t, wins, 2)
			require.Equal(t, "pass-1", wins[0].src)
			require.True(t, wins[0].start.Equal(t1))
			require.True(t, wins[0].end.Equal(t1.Add(dur1)))
			require.Equal(t, "pass-2", wins[1].src)
			require.True(t, wins[1].start.Equal(t1.Add(dur1)))
			require.True(t, wins[1].end.Equal(t1.Add(dur1+dur2)))
		}
	})
}

func TestEntitlementsRecomputeRevivesSoftDeletedOnceKeyCollisionPG18(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}

	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "ent_revive_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	now := time.Date(2026, time.December, 12, 12, 0, 0, 0, time.UTC)
	periodStart := now.Add(-5 * 24 * time.Hour)
	periodEnd := periodStart.Add(30 * 24 * time.Hour)
	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()
	custID := uuid.New()
	subID := uuid.New()
	invID := uuid.New()
	payID := uuid.New()
	softDeletedAccessID := uuid.New()

	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`,
		mid.UUID(), "ent-revive-"+mid.UUID().String()[:8])
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.psps (id, merchant_id, key, rail, environment, account_id) VALUES ($1, $2, 'nmi-1', 'nmi', 'test', '579145')`,
		pspID, mid.UUID())
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.products (id, merchant_id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 1, false)`,
		prodID, mid.UUID())
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.prices (
			id, merchant_id, product_id, key, public_id, kind, amount, currency,
			billing_interval_hours, access_duration_hours, archived, revision, edits
		) VALUES ($1, $2, $3, 'monthly', 'pro:monthly', 'fixed', 23000000, 'USD', 720, 720, false, 1, 0)
	`, priceID, mid.UUID(), prodID)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.customers (id, merchant_id, key) VALUES ($1, $2, 'cus-revive')`,
		custID, mid.UUID())
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.subscriptions (
			id, merchant_id, customer_id, product_id, price_id, psp_id,
			status, rail, collection_policy, card_subscription, rail_subscription_id,
			access_duration_hours_snapshot, started_at, current_period_starts_at, current_period_ends_at, provider_read_at
		) VALUES ($1, $2, $3, $4, $5, $6, 'active', 'nmi', 'nmi_schedule', true, 'nmi-revive', 720, $7, $7, $8, $9)
	`, subID, mid.UUID(), custID, prodID, priceID, pspID, periodStart, periodEnd, now)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.invoices (
			id, merchant_id, customer_id, subscription_id, psp_id, origin, subscription_bill_kind,
			collection_owner, status, payment_status, currency, subtotal, discount_amount,
			shipping_amount, shipping_provider, tax_amount, tax_inclusive_amount, tax_provider,
			tax_exempt, total, number, finalized_at, completed_at, collection_method,
			period_starts_at, period_ends_at, due_at, dunning_declines, dunning_transient_declines
		) VALUES ($1, $2, $3, $4, $5, 'subscription', 'renewal', 'nmi_schedule', 'paid', 'succeeded', 'USD', 23000000, 0, 0, 'none', 0, 0, 'none', 'none', 23000000, 1, $6, $6, 'charge_automatically', $6, $7, $6, 0, 0)
	`, invID, mid.UUID(), custID, subID, pspID, periodStart, periodEnd)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.payments (
			id, merchant_id, customer_id, subscription_id, invoice_id, psp_id,
			channel, rail, transaction_id, amount, currency, occurred_at, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, 'rail', 'nmi', 'tx-revive-1', 23000000, 'USD', $7, $7)
	`, payID, mid.UUID(), custID, subID, invID, pspID, periodStart)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		UPDATE billing.invoices SET payment_id = $3 WHERE merchant_id = $1 AND id = $2
	`, mid.UUID(), invID, payID)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.invoice_lines (
			id, merchant_id, invoice_id, customer_id, position, price_id, product_id, ownership, claim_key, description,
			unit_amount, amount, discount_amount, tax_amount, tax_inclusive_amount,
			billing_interval_hours, access_duration_hours, service_starts_at, service_ends_at
		) VALUES ($1, $2, $3, $4, 0, $5, $6, 'unique', 'pro', 'Pro', 23000000, 23000000, 0, 0, 0, 720, 720, $7, $8)
	`, uuid.New(), mid.UUID(), invID, custID, priceID, prodID, periodStart, periodEnd)
	require.NoError(t, err)
	// Seed a previously soft-deleted product_access row at the exact product_access_once_key natural key.
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.product_access (
			id, merchant_id, customer_id, product_id, source_type, source_id,
			starts_at, ends_at, granted_ends_at, deleted_at
		) VALUES ($1, $2, $3, $4, 'subscription', $5, $6, $7, $7, $8)
	`, softDeletedAccessID, mid.UUID(), custID, prodID, subID.String(), periodStart, periodStart.Add(24*time.Hour), now.Add(-time.Hour))
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, mid)
	svc := NewEntitlementService(database, clockwork.NewFakeClockAt(now))
	require.NoError(t, svc.RecomputeCustomerAccessAt(mctx, custID, now))

	var deletedAt *time.Time
	var endsAt *time.Time
	var gotPayID *uuid.UUID
	require.NoError(t, database.DataPool().QueryRow(ctx, `
		SELECT deleted_at, ends_at, payment_id
		FROM billing.product_access
		WHERE merchant_id = $1 AND id = $2
	`, mid.UUID(), softDeletedAccessID).Scan(&deletedAt, &endsAt, &gotPayID))
	require.Nil(t, deletedAt, "recompute must revive soft-deleted row on product_access_once_key collision")
	require.NotNil(t, endsAt)
	require.True(t, endsAt.Equal(periodEnd), "revived row must carry current paid period end, got %v want %v", endsAt, periodEnd)
	require.NotNil(t, gotPayID)
	require.Equal(t, payID, *gotPayID)
}
