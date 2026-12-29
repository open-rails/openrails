//go:build integration

package service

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
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/notice"
	"github.com/open-rails/openrails/internal/notificationinbox"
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

	// Customers:
	// 1. custPaidSub: holds active subscription on sibling product in same tier_group -> skipped_paid
	// 2. custPaidPurchase: holds live one-off purchase on prodID -> skipped_paid
	// 3. custFreeloader: holds indefinite free grant + future grant past grace1 -> scheduled, 2 grants bounded/soft-deleted, standard price notice
	// 4. custSunset: ended legacy subscription (expired) + grandfathered discount -> scheduled, new migration grant, discount attached, discounted notice
	custPaidSub := uuid.New()
	custPaidPurchase := uuid.New()
	custFreeloader := uuid.New()
	custSunset := uuid.New()
	for _, cid := range []uuid.UUID{custPaidSub, custPaidPurchase, custFreeloader, custSunset} {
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

	// Freeloader: indefinite grant + future grant starting after graceDefault.
	indefGrantID := uuid.New()
	futureGrantID := uuid.New()
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.product_access (merchant_id, id, customer_id, product_id, source_type, source_id, starts_at, ends_at, actor, grant_reason)
		VALUES ($1, $2, $3, $4, 'grant', 'legacy-indef', $5, NULL, 'op', 'comp'),
		       ($1, $6, $3, $4, 'grant', 'legacy-future', $7, $8, 'op', 'comp')
	`, mid.UUID(), indefGrantID, custFreeloader, prodID, now.Add(-90*24*time.Hour), futureGrantID, graceDefault.Add(24*time.Hour), graceDefault.Add(40*24*time.Hour))
	require.NoError(t, err)

	// Sunset member: ended subscription whose paid period already elapsed.
	endedSubID := uuid.New()
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, status, end_reason, tier_group, started_at, current_period_starts_at, current_period_ends_at, ended_at, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 'ended', 'provider_ended', 'membership', $7, $8, $9, $9, $7, $9)
	`, mid.UUID(), endedSubID, custSunset, prodID, priceID, pspID, now.Add(-60*24*time.Hour), now.Add(-35*24*time.Hour), now.Add(-5*24*time.Hour))
	require.NoError(t, err)

	svc := &Service{
		rt: &app.Runtime{
			DB:                 database,
			Clock:              clk,
			Config:             &cfg,
			Log:                logger,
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
			{CustomerID: billing.CustomerID(custFreeloader)},
			{CustomerID: billing.CustomerID(custSunset), GraceEndsAt: &gracePaidThrough, DiscountID: billing.DiscountID(discountID)},
		},
	}

	// 0. Per-item past GraceEndsAt is rejected before touching any customer.
	past := now.Add(-time.Hour)
	_, err = svc.RequestAccessRenewal(staffCtx, "bad-item-grace", billing.RequestAccessRenewalParams{
		ProductID:   billing.ProductID(prodID),
		GraceEndsAt: graceDefault,
		Items: []billing.RequestAccessRenewalItem{
			{CustomerID: billing.CustomerID(custSunset), GraceEndsAt: &past},
		},
	})
	require.Error(t, err)

	// 1. Dry-run computes exact outcomes (including per-item GraceEndsAt override)
	//    without mutating DB or emitting notices.
	dryReq := req
	dryReq.DryRun = true
	dryRes, err := svc.RequestAccessRenewal(staffCtx, "", dryReq)
	require.NoError(t, err)
	require.True(t, dryRes.DryRun)
	require.True(t, dryRes.GraceEndsAt.Equal(graceDefault))
	require.Len(t, dryRes.Items, 4)

	require.Equal(t, billing.AccessRenewalOutcomeSkippedPaid, dryRes.Items[0].Outcome)
	require.Nil(t, dryRes.Items[0].GraceEndsAt)
	require.False(t, dryRes.Items[0].NoticeQueued)

	require.Equal(t, billing.AccessRenewalOutcomeSkippedPaid, dryRes.Items[1].Outcome)
	require.Nil(t, dryRes.Items[1].GraceEndsAt)
	require.False(t, dryRes.Items[1].NoticeQueued)

	require.Equal(t, billing.AccessRenewalOutcomeScheduled, dryRes.Items[2].Outcome)
	require.NotNil(t, dryRes.Items[2].GraceEndsAt)
	require.True(t, dryRes.Items[2].GraceEndsAt.Equal(graceDefault))
	require.Equal(t, 2, dryRes.Items[2].ShortenedGrants)
	require.NotNil(t, dryRes.Items[2].GrantID)
	require.Equal(t, billing.EntitlementGrantID(indefGrantID), *dryRes.Items[2].GrantID)
	require.Nil(t, dryRes.Items[2].CustomerDiscountID)
	require.False(t, dryRes.Items[2].DiscountAttached)
	require.True(t, dryRes.Items[2].NoticeQueued)

	require.Equal(t, billing.AccessRenewalOutcomeScheduled, dryRes.Items[3].Outcome)
	require.NotNil(t, dryRes.Items[3].GraceEndsAt)
	require.True(t, dryRes.Items[3].GraceEndsAt.Equal(gracePaidThrough))
	require.Equal(t, 0, dryRes.Items[3].ShortenedGrants)
	require.Nil(t, dryRes.Items[3].GrantID)
	require.Nil(t, dryRes.Items[3].CustomerDiscountID)
	require.True(t, dryRes.Items[3].DiscountAttached)
	require.True(t, dryRes.Items[3].NoticeQueued)

	// Confirm zero DB mutations after dry-run.
	var eventCount int
	require.NoError(t, rawPool.QueryRow(ctx, `SELECT count(*) FROM `+schema+`.eventlog_events`).Scan(&eventCount))
	require.Equal(t, 0, eventCount)
	var cdCount int
	require.NoError(t, rawPool.QueryRow(ctx, `SELECT count(*) FROM `+schema+`.customer_discounts`).Scan(&cdCount))
	require.Equal(t, 0, cdCount)

	// 2. Live run transitions grants, attaches discount, and records notices with
	//    distinct batch-default (graceDefault) vs per-item override (gracePaidThrough).
	liveRes, err := svc.RequestAccessRenewal(staffCtx, "wave-1", req)
	require.NoError(t, err)
	require.False(t, liveRes.DryRun)
	require.Len(t, liveRes.Items, 4)

	require.Equal(t, billing.AccessRenewalOutcomeSkippedPaid, liveRes.Items[0].Outcome)
	require.Nil(t, liveRes.Items[0].GraceEndsAt)
	require.Equal(t, billing.AccessRenewalOutcomeSkippedPaid, liveRes.Items[1].Outcome)
	require.Nil(t, liveRes.Items[1].GraceEndsAt)

	require.Equal(t, billing.AccessRenewalOutcomeScheduled, liveRes.Items[2].Outcome)
	require.NotNil(t, liveRes.Items[2].GraceEndsAt)
	require.True(t, liveRes.Items[2].GraceEndsAt.Equal(graceDefault))
	require.Equal(t, 2, liveRes.Items[2].ShortenedGrants)
	require.NotNil(t, liveRes.Items[2].GrantID)
	require.Equal(t, billing.EntitlementGrantID(indefGrantID), *liveRes.Items[2].GrantID)
	require.True(t, liveRes.Items[2].NoticeQueued)

	require.Equal(t, billing.AccessRenewalOutcomeScheduled, liveRes.Items[3].Outcome)
	require.NotNil(t, liveRes.Items[3].GraceEndsAt)
	require.True(t, liveRes.Items[3].GraceEndsAt.Equal(gracePaidThrough))
	require.Equal(t, 0, liveRes.Items[3].ShortenedGrants)
	require.NotNil(t, liveRes.Items[3].GrantID)
	require.NotNil(t, liveRes.Items[3].CustomerDiscountID)
	require.True(t, liveRes.Items[3].DiscountAttached)
	require.True(t, liveRes.Items[3].NoticeQueued)

	// Verify freeloader's indefinite grant was bounded to batch default & future grant soft-deleted.
	q := database.Gen(staffCtx)
	boundedIndef, err := q.GetProductAccessRecord(staffCtx, gen.GetProductAccessRecordParams{MerchantID: mid.UUID(), ID: indefGrantID})
	require.NoError(t, err)
	require.NotNil(t, boundedIndef.EndsAt)
	require.True(t, boundedIndef.EndsAt.Equal(graceDefault))
	require.NotNil(t, boundedIndef.GrantedEndsAt)
	require.True(t, boundedIndef.GrantedEndsAt.Equal(graceDefault))
	require.NotNil(t, boundedIndef.RequestedEndsAt)
	require.True(t, boundedIndef.RequestedEndsAt.Equal(graceDefault))
	require.Nil(t, boundedIndef.DeletedAt)

	deletedFuture, err := q.GetProductAccessRecord(staffCtx, gen.GetProductAccessRecordParams{MerchantID: mid.UUID(), ID: futureGrantID})
	require.NoError(t, err)
	require.NotNil(t, deletedFuture.DeletedAt)

	// Verify freeloader's notice carries batch default graceDefault.
	var freeloaderNoticeRaw []byte
	require.NoError(t, rawPool.QueryRow(ctx, `
		SELECT data FROM `+schema+`.eventlog_events
		WHERE merchant_id = $1 AND subject_id = $2 AND event_type = 'access_renewal_required'
	`, mid.UUID(), custFreeloader.String()).Scan(&freeloaderNoticeRaw))
	var freeloaderNotice models.NotificationData
	require.NoError(t, json.Unmarshal(freeloaderNoticeRaw, &freeloaderNotice))
	require.NotNil(t, freeloaderNotice.EndedAt)
	require.True(t, freeloaderNotice.EndedAt.Equal(graceDefault))
	require.Nil(t, freeloaderNotice.OldAmount)

	// Verify sunset member's finite migration grant and attached customer discount use per-item gracePaidThrough.
	sunsetGrant, err := q.GetProductAccessRecord(staffCtx, gen.GetProductAccessRecordParams{MerchantID: mid.UUID(), ID: liveRes.Items[3].GrantID.UUID()})
	require.NoError(t, err)
	require.Equal(t, "grant", sunsetGrant.SourceType)
	require.NotNil(t, sunsetGrant.GrantReason)
	require.Equal(t, "migration", *sunsetGrant.GrantReason)
	require.NotNil(t, sunsetGrant.EndsAt)
	require.True(t, sunsetGrant.EndsAt.Equal(gracePaidThrough))
	require.NotNil(t, sunsetGrant.RequestedEndsAt)
	require.True(t, sunsetGrant.RequestedEndsAt.Equal(gracePaidThrough))

	cdRow, err := q.GetCustomerDiscount(staffCtx, gen.GetCustomerDiscountParams{
		MerchantID: mid.UUID(), CustomerID: custSunset, ID: liveRes.Items[3].CustomerDiscountID.UUID(),
	})
	require.NoError(t, err)
	require.Equal(t, "active", cdRow.Status)
	require.NotNil(t, cdRow.ExpiresAt)
	require.True(t, cdRow.ExpiresAt.Equal(gracePaidThrough))

	// Verify notice payload for sunset member carries discounted rate + regular price + per-item gracePaidThrough.
	var sunsetNoticeRaw []byte
	require.NoError(t, rawPool.QueryRow(ctx, `
		SELECT data FROM `+schema+`.eventlog_events
		WHERE merchant_id = $1 AND subject_id = $2 AND event_type = 'access_renewal_required'
	`, mid.UUID(), custSunset.String()).Scan(&sunsetNoticeRaw))
	var sunsetNotice models.NotificationData
	require.NoError(t, json.Unmarshal(sunsetNoticeRaw, &sunsetNotice))
	require.NotNil(t, sunsetNotice.Amount)
	require.Equal(t, int64(14_950_000), *sunsetNotice.Amount)
	require.NotNil(t, sunsetNotice.OldAmount)
	require.Equal(t, int64(24_950_000), *sunsetNotice.OldAmount)
	require.NotNil(t, sunsetNotice.EndedAt)
	require.True(t, sunsetNotice.EndedAt.Equal(gracePaidThrough))
	require.Equal(t, billing.NotificationRecoveryResubscribe, sunsetNotice.RecoveryAction)

	// Confirm paid customers received zero notices.
	var paidEvents int
	require.NoError(t, rawPool.QueryRow(ctx, `
		SELECT count(*) FROM `+schema+`.eventlog_events
		WHERE merchant_id = $1 AND subject_id IN ($2, $3)
	`, mid.UUID(), custPaidSub.String(), custPaidPurchase.String()).Scan(&paidEvents))
	require.Equal(t, 0, paidEvents)

	// 3. Exact replay with same Idempotency-Key is idempotent.
	replayRes, err := svc.RequestAccessRenewal(staffCtx, "wave-1", req)
	require.NoError(t, err)
	require.Equal(t, *liveRes.Items[2].GrantID, *replayRes.Items[2].GrantID)
	require.Equal(t, 0, replayRes.Items[2].ShortenedGrants)
	require.False(t, replayRes.Items[2].NoticeQueued)
	require.Equal(t, *liveRes.Items[3].GrantID, *replayRes.Items[3].GrantID)
	require.Equal(t, *liveRes.Items[3].CustomerDiscountID, *replayRes.Items[3].CustomerDiscountID)
	require.False(t, replayRes.Items[3].DiscountAttached)
	require.False(t, replayRes.Items[3].NoticeQueued)

	// 4. Re-running with a new key and SAME grace dates records no duplicate notice.
	repeatSame, err := svc.RequestAccessRenewal(staffCtx, "wave-1b", req)
	require.NoError(t, err)
	require.False(t, repeatSame.Items[2].NoticeQueued)
	require.False(t, repeatSame.Items[3].NoticeQueued)

	// 5. Re-running with a new key and EXTENDED grace date updates notice in place
	//    (notice_updated) and extends customer_discounts.expires_at cleanly.
	extReq := billing.RequestAccessRenewalParams{
		ProductID:   billing.ProductID(prodID),
		GraceEndsAt: graceExtended,
		Note:        &note,
		Items: []billing.RequestAccessRenewalItem{
			{CustomerID: billing.CustomerID(custPaidSub)},
			{CustomerID: billing.CustomerID(custPaidPurchase)},
			{CustomerID: billing.CustomerID(custFreeloader)},
			{CustomerID: billing.CustomerID(custSunset), DiscountID: billing.DiscountID(discountID)},
		},
	}
	extRes, err := svc.RequestAccessRenewal(staffCtx, "wave-2", extReq)
	require.NoError(t, err)
	require.True(t, extRes.Items[3].NoticeQueued)
	require.False(t, extRes.Items[3].DiscountAttached)
	require.Equal(t, *liveRes.Items[3].CustomerDiscountID, *extRes.Items[3].CustomerDiscountID)
	require.NotNil(t, extRes.Items[3].GraceEndsAt)
	require.True(t, extRes.Items[3].GraceEndsAt.Equal(graceExtended))

	cdRowAfter, err := q.GetCustomerDiscount(staffCtx, gen.GetCustomerDiscountParams{
		MerchantID: mid.UUID(), CustomerID: custSunset, ID: liveRes.Items[3].CustomerDiscountID.UUID(),
	})
	require.NoError(t, err)
	require.NotNil(t, cdRowAfter.ExpiresAt)
	require.True(t, cdRowAfter.ExpiresAt.Equal(graceExtended))

	var updatedNoticeCount int
	require.NoError(t, rawPool.QueryRow(ctx, `
		SELECT count(*) FROM `+schema+`.eventlog_events
		WHERE merchant_id = $1 AND subject_id = $2
		  AND event_type = 'notice_updated' AND data->>'notice_kind' = 'access_renewal_required'
	`, mid.UUID(), custSunset.String()).Scan(&updatedNoticeCount))
	require.Equal(t, 1, updatedNoticeCount)

	// 6. Auto-withdrawal: when custSunset starts an active subscription for prodID,
	//    access_renewal:<product_id> is automatically withdrawn via notice_resolved.
	openBefore, err := notificationinbox.Open(staffCtx, q, custSunset, notice.Product(prodID, notice.AccessRenewalRequired))
	require.NoError(t, err)
	require.True(t, openBefore)

	newSubID := uuid.New()
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, status, tier_group, started_at, current_period_starts_at, current_period_ends_at, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'engine', true, 'active', 'membership', $7, $7, $8, $7, $7)
	`, mid.UUID(), newSubID, custSunset, prodID, priceID, pspID, now.Add(time.Hour), now.Add(31*24*time.Hour))
	require.NoError(t, err)

	startAt := now.Add(time.Hour)
	endAt := now.Add(31 * 24 * time.Hour)
	require.NoError(t, subscriptions.CreateNotificationIfAbsent(staffCtx, database, &models.NotificationEvent{
		ID:         uuid.New(),
		CustomerID: custSunset,
		EventType:  models.NotificationSubscriptionStarted,
		CreatedAt:  startAt,
		Data: models.NotificationData{
			SubscriptionID: billing.SubscriptionID(newSubID),
			PeriodStartsAt: &startAt,
			PeriodEndsAt:   &endAt,
		},
	}))

	openAfter, err := notificationinbox.Open(staffCtx, q, custSunset, notice.Product(prodID, notice.AccessRenewalRequired))
	require.NoError(t, err)
	require.False(t, openAfter)
}
