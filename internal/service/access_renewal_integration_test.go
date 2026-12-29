//go:build integration

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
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
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/idempotency"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/notice"
	"github.com/open-rails/openrails/internal/notificationinbox"
	"github.com/open-rails/openrails/internal/reconcile/converge"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

func TestRequestAccessRenewalEndToEndPG(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "access_ren_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: schema + "_river", Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema + "_river"}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	database.SetMerchantConfig(stubDupResMerchantConfig{})
	rc, err := river.NewClient(riverpgxv5.New(rawPool), &river.Config{Schema: schema + "_river"})
	require.NoError(t, err)
	database.SetRiverJobInserter(rc)

	idemStore, err := idempotency.NewStore(logger, database, database, 24*time.Hour, 30*time.Second)
	require.NoError(t, err)

	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	graceDefault := now.Add(7 * 24 * time.Hour)
	gracePaidThrough := now.Add(25 * 24 * time.Hour)
	graceExtended := now.Add(40 * 24 * time.Hour)
	clk := clockwork.NewFakeClockAt(now)
	cfg := billing.DefaultConfig()

	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	prodID := uuid.New()
	tierSiblingProdID := uuid.New()
	priceID := uuid.New()
	siblingPriceID := uuid.New()
	discountID := uuid.New()

	_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.merchants (id, slug, environment, status, writes, destructive_armed) VALUES ($1, $2, 'test', 'active', 'full', true)`, mid.UUID(), "ren-"+mid.UUID().String()[:8])
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.psps (merchant_id, id, key, rail, environment, account_id) VALUES ($1, $2, 'nmi-1', 'nmi', 'test', 'gw-ren')`, mid.UUID(), pspID)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_group, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 'membership', 1, false)`, mid.UUID(), prodID)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_group, tier_rank, archived) VALUES ($1, $2, 'vip', 'VIP', 'membership', 2, false)`, mid.UUID(), tierSiblingProdID)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, amount, currency, billing_interval_months, provider_access_default, created_at, updated_at)
		VALUES ($1, $2, 'monthly', 1, 0, 'pro:monthly:v1', $3, 'fixed', false, false, 24950000, 'USD', 1, false, $4, $4)
	`, mid.UUID(), priceID, prodID, now)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, amount, currency, billing_interval_months, provider_access_default, created_at, updated_at)
		VALUES ($1, $2, 'monthly', 1, 0, 'vip:monthly:v1', $3, 'fixed', false, false, 39950000, 'USD', 1, false, $4, $4)
	`, mid.UUID(), siblingPriceID, tierSiblingProdID, now)
	require.NoError(t, err)

	// Fixed $10.00 forever discount -> $24.95 becomes $14.95 grandfathered rate.
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.discounts (merchant_id, id, name, kind, amount, currency, duration, applies_to_product_ids, first_time_only, status, created_at, updated_at)
		VALUES ($1, $2, 'Legacy 14.95', 'fixed', 10000000, 'USD', 'forever', ARRAY[$3::uuid], false, 'active', $4, $4)
	`, mid.UUID(), discountID, prodID, now)
	require.NoError(t, err)

	// First-time-only discount for testing mid-batch atomic rollback.
	firstTimeDiscountID := uuid.New()
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.discounts (merchant_id, id, name, kind, amount, currency, duration, applies_to_product_ids, first_time_only, status, created_at, updated_at)
		VALUES ($1, $2, 'First Time Only', 'fixed', 5000000, 'USD', 'once', ARRAY[$3::uuid], true, 'active', $4, $4)
	`, mid.UUID(), firstTimeDiscountID, prodID, now)
	require.NoError(t, err)

	// Customers:
	// 1. custPaidSub: active subscription on sibling product in same tier_group -> skipped_paid
	// 2. custPaidPurchase: live one-off purchase on prodID -> skipped_paid
	// 3. custStaffDirect: live staff grant on prodID -> skipped_staff
	// 4. custStaffSibling: live staff grant on tierSiblingProdID -> skipped_staff
	// 5. custCompGrant: indefinite free grant + future grant past graceDefault -> scheduled
	// 6. custSunset: ended legacy subscription + grandfathered discount + per-item GraceEndsAt -> scheduled
	// 7. custRollbackFresh & custRollbackPaidBefore: used to verify atomic mid-batch rollback
	custPaidSub := uuid.New()
	custPaidPurchase := uuid.New()
	custStaffDirect := uuid.New()
	custStaffSibling := uuid.New()
	custCompGrant := uuid.New()
	custSunset := uuid.New()
	custRollbackFresh := uuid.New()
	custRollbackPaidBefore := uuid.New()
	for _, cid := range []uuid.UUID{
		custPaidSub, custPaidPurchase, custStaffDirect, custStaffSibling,
		custCompGrant, custSunset, custRollbackFresh, custRollbackPaidBefore,
	} {
		_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), cid)
		require.NoError(t, err)
	}

	// Active subscription on sibling product in same tier_group.
	paidSubID := uuid.New()
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, status, tier_group, started_at, current_period_starts_at, current_period_ends_at, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'engine', true, 'active', 'membership', $7, $7, $8, $7, $7)
	`, mid.UUID(), paidSubID, custPaidSub, tierSiblingProdID, siblingPriceID, pspID, now.Add(-10*24*time.Hour), now.Add(20*24*time.Hour))
	require.NoError(t, err)

	// Live purchase on prodID.
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.product_access (merchant_id, id, customer_id, product_id, source_type, source_id, starts_at, ends_at, granted_ends_at)
		VALUES ($1, $2, $3, $4, 'purchase', 'purchase-1', $5, $6, $6)
	`, mid.UUID(), uuid.New(), custPaidPurchase, prodID, now.Add(-24*time.Hour), now.Add(30*24*time.Hour))
	require.NoError(t, err)

	// Live staff grants (direct product + sibling tier_group product).
	staffDirectGrantID := uuid.New()
	staffSiblingGrantID := uuid.New()
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.product_access (merchant_id, id, customer_id, product_id, source_type, source_id, starts_at, ends_at, actor, grant_reason)
		VALUES ($1, $2, $3, $4, 'grant', 'staff-direct', $5, NULL, 'op', 'staff'),
		       ($1, $6, $7, $8, 'grant', 'staff-sibling', $5, NULL, 'op', 'staff')
	`, mid.UUID(), staffDirectGrantID, custStaffDirect, prodID, now.Add(-30*24*time.Hour), staffSiblingGrantID, custStaffSibling, tierSiblingProdID)
	require.NoError(t, err)

	// Comp grant holder: indefinite grant + future grant starting after graceDefault.
	indefGrantID := uuid.New()
	futureGrantID := uuid.New()
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.product_access (merchant_id, id, customer_id, product_id, source_type, source_id, starts_at, ends_at, actor, grant_reason)
		VALUES ($1, $2, $3, $4, 'grant', 'legacy-indef', $5, NULL, 'op', 'comp'),
		       ($1, $6, $3, $4, 'grant', 'legacy-future', $7, $8, 'op', 'comp')
	`, mid.UUID(), indefGrantID, custCompGrant, prodID, now.Add(-90*24*time.Hour), futureGrantID, graceDefault.Add(24*time.Hour), graceDefault.Add(40*24*time.Hour))
	require.NoError(t, err)

	// Sunset member: ended subscription whose paid period already elapsed.
	endedSubID := uuid.New()
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, status, end_reason, tier_group, started_at, current_period_starts_at, current_period_ends_at, ended_at, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 'ended', 'provider_ended', 'membership', $7, $8, $9, $9, $7, $9)
	`, mid.UUID(), endedSubID, custSunset, prodID, priceID, pspID, now.Add(-60*24*time.Hour), now.Add(-35*24*time.Hour), now.Add(-5*24*time.Hour))
	require.NoError(t, err)

	// Prior paid invoice for custRollbackPaidBefore so first_time_only fails mid-batch.
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.invoices (merchant_id, id, number, customer_id, origin, status, currency, subtotal, total, payment_status, collection_method, finalized_at, completed_at, created_at, updated_at)
		VALUES ($1, $2, 1, $3, 'merchant', 'paid', 'USD', 0, 0, 'succeeded', 'send_invoice', $4, $4, $4, $4)
	`, mid.UUID(), uuid.New(), custRollbackPaidBefore, now.Add(-60*24*time.Hour))
	require.NoError(t, err)

	svc := &Service{
		rt: &app.Runtime{
			DB:                 database,
			Clock:              clk,
			Config:             &cfg,
			Log:                logger,
			Idempotency:        idemStore,
			EntitlementService: entitlements.NewEntitlementService(database, clk),
		},
		Log: logger,
	}

	staffCtx := merchant.WithID(ctx, mid)
	staffCtx = billingauth.BindStaff(staffCtx, billingauth.Staff{Identity: billingauth.Identity{Subject: "op-1"}, Merchant: mid})

	note := "provider_sunset"
	req := billing.RequestAccessRenewalParams{
		ProductID:   billing.ProductID(prodID),
		GraceEndsAt: graceDefault,
		Note:        &note,
		Items: []billing.RequestAccessRenewalItem{
			{CustomerID: billing.CustomerID(custPaidSub)},
			{CustomerID: billing.CustomerID(custPaidPurchase)},
			{CustomerID: billing.CustomerID(custStaffDirect)},
			{CustomerID: billing.CustomerID(custStaffSibling)},
			{CustomerID: billing.CustomerID(custCompGrant)},
			{CustomerID: billing.CustomerID(custSunset), GraceEndsAt: &gracePaidThrough, DiscountID: billing.DiscountID(discountID)},
		},
	}

	// 0. Atomic mid-batch failure rolls back earlier items cleanly (zero committed mutations or notices):
	//    item 0 succeeds inside the tx, then item 1 fails first_time_only (400 discount_not_applicable).
	_, err = svc.RequestAccessRenewal(staffCtx, "wave-rollback", billing.RequestAccessRenewalParams{
		ProductID:   billing.ProductID(prodID),
		GraceEndsAt: graceDefault,
		Items: []billing.RequestAccessRenewalItem{
			{CustomerID: billing.CustomerID(custRollbackFresh), DiscountID: billing.DiscountID(discountID)},
			{CustomerID: billing.CustomerID(custRollbackPaidBefore), DiscountID: billing.DiscountID(firstTimeDiscountID)},
		},
	})
	var ae *apperr.Error
	require.True(t, errors.As(err, &ae))
	require.Equal(t, http.StatusBadRequest, ae.Status)
	require.Equal(t, billing.CodeDiscountNotApplicable, ae.Code)
	require.Equal(t, "items[1].discount_id", ae.Param)

	var rollbackGrants, rollbackDiscounts, rollbackEvents int
	require.NoError(t, rawPool.QueryRow(ctx, `SELECT count(*) FROM `+schema+`.product_access WHERE merchant_id = $1 AND customer_id = $2`, mid.UUID(), custRollbackFresh).Scan(&rollbackGrants))
	require.NoError(t, rawPool.QueryRow(ctx, `SELECT count(*) FROM `+schema+`.customer_discounts WHERE merchant_id = $1 AND customer_id = $2`, mid.UUID(), custRollbackFresh).Scan(&rollbackDiscounts))
	require.NoError(t, rawPool.QueryRow(ctx, `SELECT count(*) FROM `+schema+`.eventlog_events WHERE merchant_id = $1 AND subject_id = $2`, mid.UUID(), custRollbackFresh.String()).Scan(&rollbackEvents))
	require.Equal(t, 0, rollbackGrants)
	require.Equal(t, 0, rollbackDiscounts)
	require.Equal(t, 0, rollbackEvents)

	// 1. Dry-run computes exact outcomes (including skipped_staff and per-item GraceEndsAt)
	//    without mutating DB or emitting notices.
	dryReq := req
	dryReq.DryRun = true
	dryRes, err := svc.RequestAccessRenewal(staffCtx, "", dryReq)
	require.NoError(t, err)
	require.True(t, dryRes.DryRun)
	require.Len(t, dryRes.Items, 6)
	require.Equal(t, billing.AccessRenewalOutcomeSkippedPaid, dryRes.Items[0].Outcome)
	require.Equal(t, billing.AccessRenewalOutcomeSkippedPaid, dryRes.Items[1].Outcome)
	require.Equal(t, billing.AccessRenewalOutcomeSkippedStaff, dryRes.Items[2].Outcome)
	require.Equal(t, billing.AccessRenewalOutcomeSkippedStaff, dryRes.Items[3].Outcome)
	require.Equal(t, billing.AccessRenewalOutcomeScheduled, dryRes.Items[4].Outcome)
	require.Equal(t, 2, dryRes.Items[4].ShortenedGrants)
	require.Equal(t, billing.AccessRenewalOutcomeScheduled, dryRes.Items[5].Outcome)
	require.True(t, dryRes.Items[5].GraceEndsAt.Equal(gracePaidThrough))

	// Confirm zero DB mutations after dry-run.
	var eventCount int
	require.NoError(t, rawPool.QueryRow(ctx, `SELECT count(*) FROM `+schema+`.eventlog_events`).Scan(&eventCount))
	require.Equal(t, 0, eventCount)

	// 2. Live Wave 1 applies atomically and leaves staff grants completely untouched.
	liveRes, err := svc.RequestAccessRenewal(staffCtx, "wave-1", req)
	require.NoError(t, err)
	require.False(t, liveRes.DryRun)
	require.Len(t, liveRes.Items, 6)
	require.Equal(t, billing.AccessRenewalOutcomeSkippedPaid, liveRes.Items[0].Outcome)
	require.Equal(t, billing.AccessRenewalOutcomeSkippedPaid, liveRes.Items[1].Outcome)
	require.Equal(t, billing.AccessRenewalOutcomeSkippedStaff, liveRes.Items[2].Outcome)
	require.Equal(t, billing.AccessRenewalOutcomeSkippedStaff, liveRes.Items[3].Outcome)
	require.Equal(t, billing.AccessRenewalOutcomeScheduled, liveRes.Items[4].Outcome)
	require.Equal(t, 2, liveRes.Items[4].ShortenedGrants)
	require.Equal(t, billing.AccessRenewalOutcomeScheduled, liveRes.Items[5].Outcome)
	require.NotNil(t, liveRes.Items[5].GrantID)
	require.NotNil(t, liveRes.Items[5].CustomerDiscountID)
	require.True(t, liveRes.Items[5].DiscountAttached)
	require.True(t, liveRes.Items[5].NoticeQueued)

	q := database.Gen(staffCtx)
	for _, staffGrantID := range []uuid.UUID{staffDirectGrantID, staffSiblingGrantID} {
		row, err := q.GetProductAccessRecord(staffCtx, gen.GetProductAccessRecordParams{MerchantID: mid.UUID(), ID: staffGrantID})
		require.NoError(t, err)
		require.Nil(t, row.EndsAt, "staff grant must stay indefinite")
		require.Nil(t, row.DeletedAt)
	}
	var skippedEvents int
	require.NoError(t, rawPool.QueryRow(ctx, `
		SELECT count(*) FROM `+schema+`.eventlog_events
		WHERE merchant_id = $1 AND subject_id IN ($2, $3, $4, $5)
	`, mid.UUID(), custPaidSub.String(), custPaidPurchase.String(), custStaffDirect.String(), custStaffSibling.String()).Scan(&skippedEvents))
	require.Equal(t, 0, skippedEvents)

	// Verify sunset member's notice carries discount_id, discount_duration = forever, and discount_expires_at.
	var sunsetNoticeRaw []byte
	require.NoError(t, rawPool.QueryRow(ctx, `
		SELECT data FROM `+schema+`.eventlog_events
		WHERE merchant_id = $1 AND subject_id = $2 AND event_type = 'access_renewal_required'
	`, mid.UUID(), custSunset.String()).Scan(&sunsetNoticeRaw))
	var sunsetNotice models.NotificationData
	require.NoError(t, json.Unmarshal(sunsetNoticeRaw, &sunsetNotice))
	require.Equal(t, billing.DiscountID(discountID), sunsetNotice.DiscountID)
	require.Equal(t, billing.DiscountDurationForever, sunsetNotice.DiscountDuration)
	require.NotNil(t, sunsetNotice.DiscountExpiresAt)
	require.True(t, sunsetNotice.DiscountExpiresAt.Equal(gracePaidThrough))

	// 3. Reusing "wave-1" key with ANY changed param (including bounded-grant-only
	//    customer or different note) returns 422 idempotency_key_reused with param Idempotency-Key.
	changedReq := req
	otherNote := "different_note"
	changedReq.Note = &otherNote
	_, err = svc.RequestAccessRenewal(staffCtx, "wave-1", changedReq)
	require.True(t, errors.As(err, &ae))
	require.Equal(t, http.StatusUnprocessableEntity, ae.Status)
	require.Equal(t, billing.CodeIdempotencyKeyReused, ae.Code)
	require.Equal(t, "Idempotency-Key", ae.Param)

	boundedOnlyChanged := billing.RequestAccessRenewalParams{
		ProductID:   billing.ProductID(prodID),
		GraceEndsAt: graceDefault.Add(24 * time.Hour),
		Items:       []billing.RequestAccessRenewalItem{{CustomerID: billing.CustomerID(custCompGrant)}},
	}
	_, err = svc.RequestAccessRenewal(staffCtx, "wave-1", boundedOnlyChanged)
	require.True(t, errors.As(err, &ae))
	require.Equal(t, http.StatusUnprocessableEntity, ae.Status)
	require.Equal(t, billing.CodeIdempotencyKeyReused, ae.Code)
	require.Equal(t, "Idempotency-Key", ae.Param)

	// 4. Wave 2 extends grace to graceExtended (40d), then replaying Wave 1 returns
	//    the cached Wave 1 result and NEVER truncates Wave 2's grant!
	extReq := billing.RequestAccessRenewalParams{
		ProductID:   billing.ProductID(prodID),
		GraceEndsAt: graceExtended,
		Note:        &note,
		Items: []billing.RequestAccessRenewalItem{
			{CustomerID: billing.CustomerID(custCompGrant)},
			{CustomerID: billing.CustomerID(custSunset), DiscountID: billing.DiscountID(discountID)},
		},
	}
	extRes, err := svc.RequestAccessRenewal(staffCtx, "wave-2", extReq)
	require.NoError(t, err)
	require.NotNil(t, extRes.Items[1].GrantID)
	require.True(t, extRes.Items[1].GraceEndsAt.Equal(graceExtended))
	wave2SunsetGrantID := extRes.Items[1].GrantID.UUID()

	replayWave1, err := svc.RequestAccessRenewal(staffCtx, "wave-1", req)
	require.NoError(t, err)
	require.Equal(t, *liveRes.Items[4].GrantID, *replayWave1.Items[4].GrantID)
	require.Equal(t, 2, replayWave1.Items[4].ShortenedGrants, "cached Wave 1 response is returned intact")
	require.Equal(t, *liveRes.Items[5].GrantID, *replayWave1.Items[5].GrantID)

	wave2GrantAfterReplay, err := q.GetProductAccessRecord(staffCtx, gen.GetProductAccessRecordParams{MerchantID: mid.UUID(), ID: wave2SunsetGrantID})
	require.NoError(t, err)
	require.NotNil(t, wave2GrantAfterReplay.EndsAt)
	require.True(t, wave2GrantAfterReplay.EndsAt.Equal(graceExtended), "Wave 1 replay must not truncate Wave 2's grant")

	// Defense-in-depth (BLOCKER #1): even if idempotency_keys expired and
	// ScheduleRenewalGraceTx is invoked directly with Wave 1's source_id, it
	// returns Wave 1's recorded grant without bounding Wave 2's newer grant!
	err = database.MerchantTx(staffCtx, func(ctx context.Context, tx pgx.Tx) error {
		txQ := database.NewWithPgxTx(tx).Gen(ctx)
		if err := entitlements.LockAccessTimeline(ctx, tx, custSunset.String(), prodID); err != nil {
			return err
		}
		res, err := entitlements.ScheduleRenewalGraceTx(ctx, txQ, mid.UUID(), custSunset, prodID, gracePaidThrough, renewalGrantSourceID("wave-1", custSunset), "op-1", &note, now)
		if err != nil {
			return err
		}
		require.NotNil(t, res.GrantID)
		require.Equal(t, liveRes.Items[5].GrantID.UUID(), *res.GrantID)
		require.Equal(t, 0, res.ShortenedGrants)
		return nil
	})
	require.NoError(t, err)

	wave2GrantAfterDirectReplay, err := q.GetProductAccessRecord(staffCtx, gen.GetProductAccessRecordParams{MerchantID: mid.UUID(), ID: wave2SunsetGrantID})
	require.NoError(t, err)
	require.NotNil(t, wave2GrantAfterDirectReplay.EndsAt)
	require.True(t, wave2GrantAfterDirectReplay.EndsAt.Equal(graceExtended), "direct ScheduleRenewalGraceTx replay must not shorten newer wave grant")
}

func TestAccessRenewalReminderAndWithdrawalsPG(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "access_rem_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: schema + "_river", Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema + "_river"}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	database.SetMerchantConfig(stubDupResMerchantConfig{})
	rc, err := river.NewClient(riverpgxv5.New(rawPool), &river.Config{Schema: schema + "_river"})
	require.NoError(t, err)
	database.SetRiverJobInserter(rc)

	idemStore, err := idempotency.NewStore(logger, database, database, 24*time.Hour, 30*time.Second)
	require.NoError(t, err)

	t0 := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	clk := clockwork.NewFakeClockAt(t0)
	cfg := billing.DefaultConfig()

	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	prodID := uuid.New()
	siblingProdID := uuid.New()
	addonBaseProdID := uuid.New()
	priceID := uuid.New()
	siblingPriceID := uuid.New()
	addonBasePriceID := uuid.New()
	discountID := uuid.New()

	_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.merchants (id, slug, environment, status, writes, destructive_armed) VALUES ($1, $2, 'test', 'active', 'full', true)`, mid.UUID(), "rem-"+mid.UUID().String()[:8])
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.psps (merchant_id, id, key, rail, environment, account_id) VALUES ($1, $2, 'nmi-1', 'nmi', 'test', 'gw-rem')`, mid.UUID(), pspID)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_group, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 'membership', 1, false)`, mid.UUID(), prodID)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_group, tier_rank, archived) VALUES ($1, $2, 'vip', 'VIP', 'membership', 2, false)`, mid.UUID(), siblingProdID)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_group, tier_rank, archived) VALUES ($1, $2, 'base', 'Base', NULL, 0, false)`, mid.UUID(), addonBaseProdID)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, amount, currency, billing_interval_months, provider_access_default, created_at, updated_at)
		VALUES ($1, $2, 'monthly', 1, 0, 'pro:monthly:v1', $3, 'fixed', false, false, 24950000, 'USD', 1, false, $4, $4),
		       ($1, $5, 'monthly', 1, 0, 'vip:monthly:v1', $6, 'fixed', false, false, 39950000, 'USD', 1, false, $4, $4),
		       ($1, $7, 'monthly', 1, 0, 'base:monthly:v1', $8, 'fixed', false, false, 9950000, 'USD', 1, false, $4, $4)
	`, mid.UUID(), priceID, prodID, t0, siblingPriceID, siblingProdID, addonBasePriceID, addonBaseProdID)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.discounts (merchant_id, id, name, kind, amount, currency, duration, applies_to_product_ids, first_time_only, status, created_at, updated_at)
		VALUES ($1, $2, 'Legacy 14.95', 'fixed', 10000000, 'USD', 'forever', ARRAY[$3::uuid], false, 'active', $4, $4)
	`, mid.UUID(), discountID, prodID, t0)
	require.NoError(t, err)

	svc := &Service{
		rt: &app.Runtime{
			DB:                 database,
			Clock:              clk,
			Config:             &cfg,
			Log:                logger,
			Idempotency:        idemStore,
			EntitlementService: entitlements.NewEntitlementService(database, clk),
		},
		Log: logger,
	}

	staffCtx := merchant.WithID(ctx, mid)
	staffCtx = billingauth.BindStaff(staffCtx, billingauth.Staff{Identity: billingauth.Identity{Subject: "op-1"}, Merchant: mid})

	custEligible := uuid.New()
	custExpiredOffer := uuid.New()
	custTooFar := uuid.New()
	custTooYoung := uuid.New()
	custStaffLater := uuid.New()
	custLapse := uuid.New()
	custAddon := uuid.New()
	custExtendAfterRem := uuid.New()

	// Wave A at t0:
	// - custEligible: grace ends at t0 + 66h, discount valid until t0 + 66h
	// - custExpiredOffer: grace ends at t0 + 66h, discount expires early at t0 + 20h (before reminder at t0 + 30h!)
	// - custTooFar: grace ends at t0 + 120h (still 90h away at t0 + 30h -> >48h)
	// - custStaffLater: grace ends at t0 + 66h (receives a live staff grant before t0 + 30h)
	// - custLapse: grace ends at t0 + 66h (tested for RecordAccessEnded withdrawal)
	// - custAddon: grace ends at t0 + 66h (tested for live non-primary subscription_items withdrawal)
	// - custExtendAfterRem: grace ends at t0 + 66h (extended after 48h reminder fires -> stale reminder withdrawn)
	grace66h := t0.Add(66 * time.Hour)
	grace120h := t0.Add(120 * time.Hour)
	earlyDiscountExp := t0.Add(20 * time.Hour)
	_, err = svc.RequestAccessRenewal(staffCtx, "rem-wave-a", billing.RequestAccessRenewalParams{
		ProductID:   billing.ProductID(prodID),
		GraceEndsAt: grace66h,
		Items: []billing.RequestAccessRenewalItem{
			{CustomerID: billing.CustomerID(custEligible), DiscountID: billing.DiscountID(discountID)},
			{CustomerID: billing.CustomerID(custExpiredOffer), DiscountID: billing.DiscountID(discountID), DiscountExpiresAt: &earlyDiscountExp},
			{CustomerID: billing.CustomerID(custTooFar), GraceEndsAt: &grace120h},
			{CustomerID: billing.CustomerID(custStaffLater)},
			{CustomerID: billing.CustomerID(custLapse)},
			{CustomerID: billing.CustomerID(custAddon)},
			{CustomerID: billing.CustomerID(custExtendAfterRem)},
		},
	})
	require.NoError(t, err)

	// Give custStaffLater a live staff grant before reminder time.
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.product_access (merchant_id, id, customer_id, product_id, source_type, source_id, starts_at, ends_at, actor, grant_reason)
		VALUES ($1, $2, $3, $4, 'grant', 'staff-later', $5, NULL, 'op', 'staff')
	`, mid.UUID(), uuid.New(), custStaffLater, prodID, t0.Add(time.Hour))
	require.NoError(t, err)

	// Wave B at t0 + 18h: short 48h grace ending at t0 + 66h -> at t0 + 30h the
	// initial notice is only 12h old (<24h), so reminder MUST NOT fire yet!
	clk.Advance(18 * time.Hour)
	_, err = svc.RequestAccessRenewal(staffCtx, "rem-wave-b", billing.RequestAccessRenewalParams{
		ProductID:   billing.ProductID(prodID),
		GraceEndsAt: grace66h,
		Items:       []billing.RequestAccessRenewalItem{{CustomerID: billing.CustomerID(custTooYoung)}},
	})
	require.NoError(t, err)

	// Advance clock to t0 + 30h (36h before grace66h deadline):
	// - Wave A notices are 30h old (>=24h), within 48h of grace66h.
	// - Wave B notice is 12h old (<24h).
	clk.Advance(12 * time.Hour)
	now30 := clk.Now()

	// Verify ListHealthMerchants picks up the merchant for upcoming 48h reminders.
	merchants, err := database.GenDirectory().ListHealthMerchants(ctx, gen.ListHealthMerchantsParams{
		AfterMerchantID:       uuid.Nil,
		ActiveSince:           now30.Add(-25 * time.Hour),
		Types:                 converge.HealthTypes(),
		HeldBefore:            now30.Add(-2 * time.Hour),
		StuckBefore:           now30.Add(-2 * time.Hour),
		LapsedSince:           now30.Add(-25 * time.Hour),
		RenewalReminderBefore: now30.Add(subscriptions.AccessRenewalReminderLead),
		Now:                   now30,
		MerchantLimit:         100,
	})
	require.NoError(t, err)
	require.Contains(t, merchants, mid.UUID())

	// Run Health (notifyPass) twice; reminder must fire ONCE for eligible customers only,
	// and ListUpcomingAccessRenewalReminders must return 0 candidates on the second tick
	// (preventing convergeScanCap starvation and redundant hourly locks).
	eng := converge.NewConvergeEngine(database, clk)
	_, err = eng.Health(staffCtx, mid)
	require.NoError(t, err)

	remainingAfterFirstPass, err := database.Gen(staffCtx).ListUpcomingAccessRenewalReminders(staffCtx, gen.ListUpcomingAccessRenewalRemindersParams{
		MerchantID:     mid.UUID(),
		Now:            now30,
		ReminderBefore: now30.Add(subscriptions.AccessRenewalReminderLead),
		CreatedBefore:  now30.Add(-subscriptions.AccessRenewalReminderMinAge),
		RowLimit:       100,
	})
	require.NoError(t, err)
	require.Empty(t, remainingAfterFirstPass, "already-reminded customers must be excluded by SQL candidate scan on subsequent ticks")

	_, err = eng.Health(staffCtx, mid)
	require.NoError(t, err)

	countReminders := func(cid uuid.UUID) int {
		var n int
		require.NoError(t, rawPool.QueryRow(ctx, `
			SELECT count(*) FROM `+schema+`.eventlog_events
			WHERE merchant_id = $1 AND subject_id = $2 AND event_type = 'access_renewal_reminder'
		`, mid.UUID(), cid.String()).Scan(&n))
		return n
	}
	require.Equal(t, 1, countReminders(custEligible), "eligible customer receives exactly one 48h reminder")
	require.Equal(t, 1, countReminders(custExpiredOffer), "customer with expired offer receives reminder at standard price")
	require.Equal(t, 1, countReminders(custLapse))
	require.Equal(t, 1, countReminders(custExtendAfterRem))
	require.Equal(t, 0, countReminders(custTooFar), ">48h out must not fire")
	require.Equal(t, 0, countReminders(custTooYoung), "<24h after initial notice must not fire")
	require.Equal(t, 0, countReminders(custStaffLater), "live staff grant must not fire")

	// Verify custEligible's reminder kept the active grandfathered discount.
	var eligibleRemRaw []byte
	require.NoError(t, rawPool.QueryRow(ctx, `
		SELECT data FROM `+schema+`.eventlog_events
		WHERE merchant_id = $1 AND subject_id = $2 AND event_type = 'access_renewal_reminder'
	`, mid.UUID(), custEligible.String()).Scan(&eligibleRemRaw))
	var eligibleRem models.NotificationData
	require.NoError(t, json.Unmarshal(eligibleRemRaw, &eligibleRem))
	require.NotNil(t, eligibleRem.Amount)
	require.Equal(t, int64(14_950_000), *eligibleRem.Amount)
	require.NotNil(t, eligibleRem.OldAmount)
	require.Equal(t, int64(24_950_000), *eligibleRem.OldAmount)
	require.Equal(t, billing.DiscountDurationForever, eligibleRem.DiscountDuration)

	// Verify custExpiredOffer's reminder stripped the expired discount and quoted regular price!
	var expiredRemRaw []byte
	require.NoError(t, rawPool.QueryRow(ctx, `
		SELECT data FROM `+schema+`.eventlog_events
		WHERE merchant_id = $1 AND subject_id = $2 AND event_type = 'access_renewal_reminder'
	`, mid.UUID(), custExpiredOffer.String()).Scan(&expiredRemRaw))
	var expiredRem models.NotificationData
	require.NoError(t, json.Unmarshal(expiredRemRaw, &expiredRem))
	require.NotNil(t, expiredRem.Amount)
	require.Equal(t, int64(24_950_000), *expiredRem.Amount)
	require.Nil(t, expiredRem.OldAmount, "expired discount must not be quoted in 48h reminder")
	require.True(t, expiredRem.DiscountID.IsZero())

	q := database.Gen(staffCtx)
	assertBothNoticesOpen := func(cid uuid.UUID, want bool) {
		t.Helper()
		openReq, err := notificationinbox.Open(staffCtx, q, cid, notice.Product(prodID, notice.AccessRenewalRequired))
		require.NoError(t, err)
		openRem, err := notificationinbox.Open(staffCtx, q, cid, notice.Product(prodID, notice.AccessRenewalReminder))
		require.NoError(t, err)
		require.Equal(t, want, openReq, "access_renewal_required open state")
		require.Equal(t, want, openRem, "access_renewal_reminder open state")
	}

	// Withdrawal 1: tier-group sibling subscription withdraws BOTH notices on prodID.
	assertBothNoticesOpen(custEligible, true)
	siblingSubID := uuid.New()
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, status, tier_group, started_at, current_period_starts_at, current_period_ends_at, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'engine', true, 'active', 'membership', $7, $7, $8, $7, $7)
	`, mid.UUID(), siblingSubID, custEligible, siblingProdID, siblingPriceID, pspID, now30, now30.Add(30*24*time.Hour))
	require.NoError(t, err)
	endAt := now30.Add(30 * 24 * time.Hour)
	require.NoError(t, subscriptions.CreateNotificationIfAbsent(staffCtx, database, &models.NotificationEvent{
		ID:         uuid.New(),
		CustomerID: custEligible,
		EventType:  models.NotificationSubscriptionStarted,
		CreatedAt:  now30.Add(time.Minute),
		Data: models.NotificationData{
			SubscriptionID: billing.SubscriptionID(siblingSubID),
			PeriodStartsAt: &now30,
			PeriodEndsAt:   &endAt,
		},
	}))
	assertBothNoticesOpen(custEligible, false)

	// Withdrawal 2: one-off purchase on sibling tier_group product withdraws BOTH notices on prodID.
	assertBothNoticesOpen(custExpiredOffer, true)
	payID := uuid.New()
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.product_access (merchant_id, id, customer_id, product_id, source_type, source_id, starts_at, ends_at, granted_ends_at)
		VALUES ($1, $2, $3, $4, 'purchase', $5, $6, NULL, NULL)
	`, mid.UUID(), uuid.New(), custExpiredOffer, siblingProdID, payID.String(), now30)
	require.NoError(t, err)
	require.NoError(t, subscriptions.QueuePurchaseReceipt(staffCtx, database, subscriptions.PurchaseReceipt{
		PaymentID:  payID,
		CustomerID: custExpiredOffer,
		Items:      "VIP Lifetime",
		Amount:     99_950_000,
		Currency:   "USD",
		Rail:       "nmi",
		PaidAt:     now30.Add(time.Minute),
	}))
	assertBothNoticesOpen(custExpiredOffer, false)

	// Withdrawal 3: RecordAccessEnded on lapse withdraws BOTH notices on prodID.
	assertBothNoticesOpen(custLapse, true)
	require.NoError(t, subscriptions.RecordAccessEnded(staffCtx, database, custLapse, billing.ProductID(prodID), billing.SubscriptionID{}, grace66h, grace66h.Add(time.Minute), "converge_notify", subscriptions.SubscriptionEndReasonAccessEnded))
	assertBothNoticesOpen(custLapse, false)

	// Withdrawal 4: live non-primary subscription_items add-on withdraws BOTH notices on prodID.
	assertBothNoticesOpen(custAddon, true)
	addonSubID := uuid.New()
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, status, started_at, current_period_starts_at, current_period_ends_at, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'engine', true, 'active', $7, $7, $8, $7, $7)
	`, mid.UUID(), addonSubID, custAddon, addonBaseProdID, addonBasePriceID, pspID, now30, endAt)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.subscription_items (merchant_id, id, subscription_id, customer_id, position, is_primary, product_id, price_id, quantity, created_at, updated_at)
		VALUES ($1, $2, $3, $4, 1, false, $5, $6, 1, $7, $7)
	`, mid.UUID(), uuid.New(), addonSubID, custAddon, prodID, priceID, now30)
	require.NoError(t, err)
	require.NoError(t, subscriptions.CreateNotificationIfAbsent(staffCtx, database, &models.NotificationEvent{
		ID:         uuid.New(),
		CustomerID: custAddon,
		EventType:  models.NotificationSubscriptionStarted,
		CreatedAt:  now30.Add(time.Minute),
		Data: models.NotificationData{
			SubscriptionID: billing.SubscriptionID(addonSubID),
			PeriodStartsAt: &now30,
			PeriodEndsAt:   &endAt,
		},
	}))
	assertBothNoticesOpen(custAddon, false)

	// Withdrawal 5 (NIT #1): extending a customer's grace deadline in a later wave
	// updates access_renewal_required in place and withdraws the stale
	// access_renewal_reminder from the earlier deadline so banners never contradict.
	assertBothNoticesOpen(custExtendAfterRem, true)
	extendedDeadline := now30.Add(7 * 24 * time.Hour)
	extRes, err := svc.RequestAccessRenewal(staffCtx, "rem-wave-extend", billing.RequestAccessRenewalParams{
		ProductID:   billing.ProductID(prodID),
		GraceEndsAt: extendedDeadline,
		Items:       []billing.RequestAccessRenewalItem{{CustomerID: billing.CustomerID(custExtendAfterRem)}},
	})
	require.NoError(t, err)
	require.True(t, extRes.Items[0].NoticeQueued)

	openReqAfterExt, err := notificationinbox.Open(staffCtx, q, custExtendAfterRem, notice.Product(prodID, notice.AccessRenewalRequired))
	require.NoError(t, err)
	openRemAfterExt, err := notificationinbox.Open(staffCtx, q, custExtendAfterRem, notice.Product(prodID, notice.AccessRenewalReminder))
	require.NoError(t, err)
	require.True(t, openReqAfterExt, "access_renewal_required remains open with the extended deadline")
	require.False(t, openRemAfterExt, "stale access_renewal_reminder must be withdrawn when deadline updates")

	// Also verify resolved access_renewal_required notices are excluded directly by SQL scan.
	custResolvedOnly := uuid.New()
	_, err = svc.RequestAccessRenewal(staffCtx, "rem-wave-resolved-only", billing.RequestAccessRenewalParams{
		ProductID:   billing.ProductID(prodID),
		GraceEndsAt: now30.Add(36 * time.Hour),
		Items:       []billing.RequestAccessRenewalItem{{CustomerID: billing.CustomerID(custResolvedOnly)}},
	})
	require.NoError(t, err)
	require.NoError(t, database.MerchantTx(staffCtx, func(ctx context.Context, tx pgx.Tx) error {
		return notificationinbox.Resolve(ctx, database.NewWithPgxTx(tx).Gen(ctx), custResolvedOnly, now30.Add(time.Minute), notice.Product(prodID, notice.AccessRenewalRequired))
	}))
	candidatesForResolved, err := q.ListUpcomingAccessRenewalReminders(staffCtx, gen.ListUpcomingAccessRenewalRemindersParams{
		MerchantID:     mid.UUID(),
		CustomerID:     &custResolvedOnly,
		Now:            now30.Add(25 * time.Hour),
		ReminderBefore: now30.Add(25*time.Hour + subscriptions.AccessRenewalReminderLead),
		CreatedBefore:  now30.Add(time.Hour),
		RowLimit:       10,
	})
	require.NoError(t, err)
	require.Empty(t, candidatesForResolved, "resolved access_renewal_required notice must be excluded by SQL scan")
}
