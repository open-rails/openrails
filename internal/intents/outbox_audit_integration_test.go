//go:build integration

package intents

import (
	"context"
	"encoding/json"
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
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/payments"
)

type outboxAuditPG struct {
	pool    *pgxpool.Pool
	db      *db.DB
	schema  string
	mid     uuid.UUID
	pspID   uuid.UUID
	vaultID uuid.UUID
	prodID  uuid.UUID
	priceID uuid.UUID
	custID  uuid.UUID
	pmID    uuid.UUID
	subID   uuid.UUID
	now     time.Time
}

func newOutboxAuditPG(t *testing.T) *outboxAuditPG {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "intents_audit_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: schema + "_river", Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema + "_river"}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	database.SetMerchantConfig(stubProximityMerchantConfig{})
	rc, err := river.NewClient(riverpgxv5.New(rawPool), &river.Config{Schema: schema + "_river"})
	require.NoError(t, err)
	database.SetRiverJobInserter(rc)

	now := time.Date(2026, time.December, 12, 12, 0, 0, 0, time.UTC)
	f := &outboxAuditPG{
		pool:    rawPool,
		db:      database,
		schema:  schema,
		mid:     uuid.New(),
		pspID:   uuid.New(),
		vaultID: uuid.New(),
		prodID:  uuid.New(),
		priceID: uuid.New(),
		custID:  uuid.New(),
		pmID:    uuid.New(),
		subID:   uuid.New(),
		now:     now,
	}

	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO `+schema+`.merchants (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'readonly', false)`,
		f.mid, "audit-"+f.mid.String()[:8])
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO `+schema+`.psps (id, merchant_id, key, rail, environment, account_id) VALUES ($1, $2, 'nmi-main', 'nmi', 'test', '579145')`,
		f.pspID, f.mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO `+schema+`.card_vaults (id, merchant_id, psp_id, kind) VALUES ($1, $2, $3, 'nmi')`,
		f.vaultID, f.mid, f.pspID)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO `+schema+`.products (id, merchant_id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 1, false)`,
		f.prodID, f.mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO `+schema+`.prices (
			id, merchant_id, product_id, key, public_id, kind, amount, currency,
			billing_interval_hours, access_duration_hours, archived, revision, edits
		) VALUES ($1, $2, $3, 'monthly', 'pro:monthly', 'fixed', 10000000, 'USD', 720, 720, false, 1, 0)
	`, f.priceID, f.mid, f.prodID)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `INSERT INTO `+schema+`.customers (id, merchant_id, key) VALUES ($1, $2, 'cust-1')`, f.custID, f.mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO `+schema+`.payment_methods (
			id, merchant_id, customer_id, rail, psp_id, custodian, card_vault_id,
			rail_customer_ref, rail_method_ref, card_brand, card_last4, card_exp_month, card_exp_year,
			charge_via, status
		) VALUES ($1, $2, $3, 'nmi', $4, 'nmi', $5, 'vault-audit-1', '1', 'visa', '4242', 12, 2030, 'pan_proxy', 'active')
	`, f.pmID, f.mid, f.custID, f.pspID, f.vaultID)
	require.NoError(t, err)
	periodStart := now.Add(-15 * 24 * time.Hour)
	periodEnd := now.Add(15 * 24 * time.Hour)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO `+schema+`.subscriptions (
			id, merchant_id, customer_id, product_id, price_id, psp_id, payment_method_id,
			rail, rail_subscription_id, collection_policy, card_subscription, status, dunning_state,
			started_at, current_period_starts_at, current_period_ends_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, 'nmi', 'nmi-sub-audit-1', 'nmi_schedule', true, 'past_due', 'retrying', $8, $8, $9)
	`, f.subID, f.mid, f.custID, f.prodID, f.priceID, f.pspID, f.pmID, periodStart, periodEnd)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO `+schema+`.mandates (
			id, merchant_id, customer_id, payment_method_id, subscription_id, psp_id,
			rail, kind, status, initial_transaction_id, accepted_at
		) VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'recurring', 'active', 'init-txn-audit-1', $7)
	`, uuid.New(), f.mid, f.custID, f.pmID, f.subID, f.pspID, periodStart)
	require.NoError(t, err)

	return f
}

func (f *outboxAuditPG) ctx(t *testing.T) context.Context {
	return merchant.WithID(t.Context(), billing.MerchantID(f.mid))
}

func TestOutboxAuditHoldNMIScheduleCustomerReasonAndDedup(t *testing.T) {
	f := newOutboxAuditPG(t)
	ctx := f.ctx(t)
	sub := &models.Subscription{
		ID:                 f.subID,
		MerchantID:         f.mid,
		CustomerID:         f.custID,
		PspID:              f.pspID,
		PaymentMethodID:    &f.pmID,
		Rail:               models.RailNMI,
		CollectionPolicy:   models.CollectionPolicyNMISchedule,
		RailSubscriptionID: "nmi-sub-audit-1",
	}

	// Scheduler initialized with provider_cancel reason must NOT leak that copy
	// onto nmi_schedule_pause rows, and must stamp CustomerID.
	sched := NewProviderCancelScheduler(f.db, OriginSystem, "terminal lifecycle outcome; the provider schedule must stop billing")
	require.NoError(t, sched.HoldNMISchedule(ctx, sub, true, "fail-1", f.now))

	row, err := NewStore(f.db).GetByIdempotencyKey(ctx, NMISchedulePauseIdempotencyKey(f.subID, true, "fail-1"))
	require.NoError(t, err)
	require.NotNil(t, row.CustomerID)
	require.Equal(t, f.custID, *row.CustomerID)
	require.NotNil(t, row.OriginReason)
	require.Equal(t, NMISchedulePauseReason(true), *row.OriginReason)

	// Mirror provider_schedules as already paused: a new pause must NOT stage a duplicate.
	_, err = f.db.DataPool().Exec(ctx, `
		INSERT INTO `+f.schema+`.provider_schedules (
			merchant_id, psp_id, rail, rail_subscription_id, status, observed_at, observation_source
		) VALUES ($1, $2, 'nmi', 'nmi-sub-audit-1', 'paused', $3, 'probe')
	`, f.mid, f.pspID, f.now)
	require.NoError(t, err)

	require.NoError(t, sched.HoldNMISchedule(ctx, sub, true, "fail-2", f.now.Add(time.Minute)))
	_, err = NewStore(f.db).GetByIdempotencyKey(ctx, NMISchedulePauseIdempotencyKey(f.subID, true, "fail-2"))
	require.ErrorIs(t, err, pgx.ErrNoRows, "already-paused schedule must not stage redundant paused=true action")

	// With provider_schedules = paused, resume (paused=false) MUST stage with resume copy and CustomerID.
	require.NoError(t, sched.HoldNMISchedule(ctx, sub, false, "card-1", f.now.Add(2*time.Minute)))
	resumeRow, err := NewStore(f.db).GetByIdempotencyKey(ctx, NMISchedulePauseIdempotencyKey(f.subID, false, "card-1"))
	require.NoError(t, err)
	require.NotNil(t, resumeRow.CustomerID)
	require.Equal(t, f.custID, *resumeRow.CustomerID)
	require.NotNil(t, resumeRow.OriginReason)
	require.Equal(t, NMISchedulePauseReason(false), *resumeRow.OriginReason)

	// Mirror provider_schedules as active: resume (paused=false) MUST STILL stage
	// because NMI Account Updater can pause schedules out-of-band without our
	// cached provider_schedules row reflecting it yet.
	_, err = f.db.DataPool().Exec(ctx, `
		UPDATE `+f.schema+`.provider_schedules SET status = 'active' WHERE merchant_id = $1 AND rail_subscription_id = 'nmi-sub-audit-1'
	`, f.mid)
	require.NoError(t, err)
	require.NoError(t, sched.HoldNMISchedule(ctx, sub, false, "card-2", f.now.Add(3*time.Minute)))
	resumeActiveRow, err := NewStore(f.db).GetByIdempotencyKey(ctx, NMISchedulePauseIdempotencyKey(f.subID, false, "card-2"))
	require.NoError(t, err)
	require.Equal(t, NMISchedulePauseReason(false), *resumeActiveRow.OriginReason)

	// Mirror provider_schedules as canceled: resume must skip staging.
	_, err = f.db.DataPool().Exec(ctx, `
		UPDATE `+f.schema+`.provider_schedules SET status = 'canceled' WHERE merchant_id = $1 AND rail_subscription_id = 'nmi-sub-audit-1'
	`, f.mid)
	require.NoError(t, err)
	require.NoError(t, sched.HoldNMISchedule(ctx, sub, false, "card-3", f.now.Add(4*time.Minute)))
	_, err = NewStore(f.db).GetByIdempotencyKey(ctx, NMISchedulePauseIdempotencyKey(f.subID, false, "card-3"))
	require.ErrorIs(t, err, pgx.ErrNoRows, "canceled schedule must not stage paused=false action")
}

func TestOutboxAuditProviderCancelDedup(t *testing.T) {
	f := newOutboxAuditPG(t)
	ctx := f.ctx(t)
	sched := NewProviderCancelScheduler(f.db, OriginSystem, "system stop")

	// Stage unlinked cancel first.
	id1, err := sched.ScheduleUnlinkedProviderCancel(ctx, f.pspID, models.RailNMI, "nmi-sub-audit-1", f.now)
	require.NoError(t, err)
	require.NotEqual(t, uuid.Nil, id1)

	// Re-enqueue via linked NMI delete with stronger authority (OriginUser):
	// replaces unsubmitted unlinked system row rather than stacking two live rows.
	userSched := NewProviderCancelScheduler(f.db, OriginUser, "customer cancel")
	require.NoError(t, userSched.ScheduleNMIDelete(ctx, f.custID.String(), f.subID, f.now))

	var liveCount int
	require.NoError(t, f.db.DataPool().QueryRow(ctx, `
		SELECT count(*) FROM `+f.schema+`.actions
		WHERE merchant_id = $1 AND intent_type = 'provider_cancel'
		  AND status IN ('pending', 'in_flight', 'failed_retryable', 'unknown_needs_verify')
	`, f.mid).Scan(&liveCount))
	require.Equal(t, 1, liveCount, "must have at most one concurrent live provider_cancel for the same schedule")

	// Second call from system scheduler must reuse the existing live row, not stack a second.
	id2, err := sched.ScheduleUnlinkedProviderCancel(ctx, f.pspID, models.RailNMI, "nmi-sub-audit-1", f.now)
	require.NoError(t, err)
	require.NotEqual(t, uuid.Nil, id2)
	require.NoError(t, f.db.DataPool().QueryRow(ctx, `
		SELECT count(*) FROM `+f.schema+`.actions
		WHERE merchant_id = $1 AND intent_type = 'provider_cancel'
		  AND status IN ('pending', 'in_flight', 'failed_retryable', 'unknown_needs_verify')
	`, f.mid).Scan(&liveCount))
	require.Equal(t, 1, liveCount)
}

func TestOutboxAuditManualRebillStagingGuards(t *testing.T) {
	f := newOutboxAuditPG(t)
	ctx := f.ctx(t)
	clk := clockwork.NewFakeClockAt(f.now)

	// 1. CancelAtPeriodEnd = true must refuse staging.
	_, err := f.db.DataPool().Exec(ctx,
		`UPDATE `+f.schema+`.subscriptions SET status = 'active', dunning_state = NULL, cancel_at_period_end = true, canceled_at = $3, end_reason = 'user' WHERE merchant_id = $1 AND id = $2`,
		f.mid, f.subID, f.now)
	require.NoError(t, err)
	_, err = EnqueueScheduledManualRebill(ctx, f.db, clk, f.subID)
	require.ErrorIs(t, err, ErrRebillNotRetryable)

	// Reset back to past_due retrying.
	_, err = f.db.DataPool().Exec(ctx,
		`UPDATE `+f.schema+`.subscriptions SET status = 'past_due', dunning_state = 'retrying', cancel_at_period_end = false, canceled_at = NULL, end_reason = NULL WHERE merchant_id = $1 AND id = $2`,
		f.mid, f.subID)
	require.NoError(t, err)

	// 2. provider_schedules in absent/canceled must refuse scheduled staging
	// (paused remains rebillable so dunning/ACU recovery can collect while resume runs).
	for _, st := range []string{"absent", "canceled"} {
		_, err = f.db.DataPool().Exec(ctx, `
			INSERT INTO `+f.schema+`.provider_schedules (
				merchant_id, psp_id, rail, rail_subscription_id, status, observed_at, observation_source
			) VALUES ($1, $2, 'nmi', 'nmi-sub-audit-1', $3, $4, 'probe')
			ON CONFLICT (merchant_id, psp_id, rail_subscription_key) DO UPDATE SET status = EXCLUDED.status, observed_at = EXCLUDED.observed_at
		`, f.mid, f.pspID, st, f.now)
		require.NoError(t, err)
		_, err = EnqueueScheduledManualRebill(ctx, f.db, clk, f.subID)
		require.ErrorIs(t, err, ErrRebillNotRetryable, "provider_schedules status=%s must block manual_rebill staging", st)
	}
}

func TestOutboxAuditRetiredCredentialDeleteStagingAndCompletion(t *testing.T) {
	f := newOutboxAuditPG(t)
	ctx := f.ctx(t)

	rcID := uuid.New()
	_, err := f.db.DataPool().Exec(ctx, `
		INSERT INTO `+f.schema+`.retired_credentials (
			id, merchant_id, custodian, card_vault_id, psp_id, payment_method_id,
			rail_customer_ref, rail_method_ref, vault_environment, reason, retired_at, retention_due_at
		) VALUES ($1, $2, 'nmi', $3, $4, $5, 'vault-old-99', 'bill-99', 'test', 'rotation', $6, $6)
	`, rcID, f.mid, f.vaultID, f.pspID, f.pmID, f.now)
	require.NoError(t, err)

	rows, err := f.db.Gen(ctx).ListRetiredCredentialsByIDs(ctx, gen.ListRetiredCredentialsByIDsParams{MerchantID: f.mid, Ids: []uuid.UUID{rcID}})
	require.NoError(t, err)
	require.Len(t, rows, 1)

	row, staged, err := StageRetiredCredentialDelete(ctx, f.db, rows[0], true, payments.ErasureByRetention, f.now)
	require.NoError(t, err)
	require.True(t, staged)
	require.Equal(t, TypeMethodDelete, row.IntentType)
	require.Equal(t, RetiredCredentialDeleteKey(rcID), row.IdempotencyKey)

	// Re-staging while pending is idempotent and does not duplicate.
	row2, staged2, err := StageRetiredCredentialDelete(ctx, f.db, rows[0], true, payments.ErasureByRetention, f.now)
	require.NoError(t, err)
	require.False(t, staged2)
	require.Equal(t, row.ID, row2.ID)

	// Claim and complete atomically: marks both billing.actions and billing.retired_credentials.
	claimed, ok, err := NewStore(f.db).ClaimNowByID(ctx, row.ID, f.now, DefaultLease)
	require.NoError(t, err)
	require.True(t, ok)
	p, err := DecodeRetiredCredentialDelete(claimed)
	require.NoError(t, err)

	claimCtx, _ := withClaim(ctx, claimed)
	out := CompleteRetiredCredentialDelete(claimCtx, f.db, claimed, p, f.now, map[string]any{"vault_id": "vault-old-99"})
	require.Equal(t, OutcomeSucceeded, out.Class, "reason=%s", out.Reason)

	gotAction, err := NewStore(f.db).Get(ctx, row.ID)
	require.NoError(t, err)
	require.Equal(t, StatusSucceeded, gotAction.Status)
	require.NoError(t, ValidateArchivedRetiredCredentialDelete(gotAction))

	var erasedAt *time.Time
	var erasedBy *string
	require.NoError(t, f.db.DataPool().QueryRow(ctx,
		`SELECT erased_at, erased_by FROM `+f.schema+`.retired_credentials WHERE merchant_id = $1 AND id = $2`,
		f.mid, rcID).Scan(&erasedAt, &erasedBy))
	require.NotNil(t, erasedAt)
	require.NotNil(t, erasedBy)
	require.Equal(t, "retention", *erasedBy)
}

func TestOutboxAuditFraudWarningRefundIdempotentStaging(t *testing.T) {
	f := newOutboxAuditPG(t)
	ctx := f.ctx(t)
	clk := clockwork.NewFakeClockAt(f.now)

	invID := uuid.New()
	_, err := f.db.DataPool().Exec(ctx, `
		INSERT INTO `+f.schema+`.invoices (
			id, merchant_id, customer_id, subscription_id, psp_id, origin, collection_owner, collection_method,
			status, payment_status, number, currency, subtotal, total,
			period_starts_at, period_ends_at, due_at, finalized_at, completed_at
		) VALUES ($1, $2, $3, $4, $5, 'subscription', 'nmi_schedule', 'charge_automatically', 'paid', 'succeeded', 1, 'USD', 10000000, 10000000, $6, $7, $6, $6, $6)
	`, invID, f.mid, f.custID, f.subID, f.pspID, f.now, f.now.Add(30*24*time.Hour))
	require.NoError(t, err)

	payID := uuid.New()
	_, err = f.db.DataPool().Exec(ctx, `
		INSERT INTO `+f.schema+`.payments (
			id, merchant_id, customer_id, subscription_id, invoice_id, payment_method_id, psp_id,
			channel, rail, transaction_id, amount, currency, occurred_at, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, 'rail', 'nmi', 'txn-fw-1', 10000000, 'USD', $8, $8)
	`, payID, f.mid, f.custID, f.subID, invID, f.pmID, f.pspID, f.now)
	require.NoError(t, err)
	pay, err := f.db.Gen(ctx).GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: f.mid, ID: payID})
	require.NoError(t, err)

	var res1, res2 *uuid.UUID
	require.NoError(t, f.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		res1, err = QueueFraudWarningRefund(ctx, f.db.NewWithPgxTx(tx), &pay, clk)
		return err
	}))
	require.NotNil(t, res1, "readonly staging must reserve and queue the fraud-warning refund")

	// Second call (when applyFraudWarningPolicy runs after writes=full) must
	// return the same ReservationID instead of returning nil (NothingToRefund).
	require.NoError(t, f.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		res2, err = QueueFraudWarningRefund(ctx, f.db.NewWithPgxTx(tx), &pay, clk)
		return err
	}))
	require.NotNil(t, res2)
	require.Equal(t, *res1, *res2)

	// Confirm the refund payload decodes cleanly.
	act, err := NewStore(f.db).GetByIdempotencyKey(ctx, RefundIdempotencyKey(payID, fraudWarningRefundKey))
	require.NoError(t, err)
	var rp RefundPayload
	require.NoError(t, json.Unmarshal(act.Payload, &rp))
	require.Equal(t, *res1, rp.ReservationID)
}
