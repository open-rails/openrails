//go:build integration

package ccbill

import (
	"context"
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
	"github.com/open-rails/openrails/internal/abusestate"
	"github.com/open-rails/openrails/internal/ccbillmock"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	ccbillint "github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/entitlements"
)

func TestStepHistoryActiveMembersFirstCatchUp(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "ccbill_am_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:18]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	mid := billing.MerchantID(uuid.New())

	fs := merchantdocs.NewFileSource()
	fs.Put(mid, merchantdocs.Set{
		HasMerchant: true,
		Merchant:    merchantdocs.Doc[merchantdocs.Merchant]{Value: merchantdocs.Merchant{DisplayName: "CCBill ActiveMembers"}},
	})
	cache := merchantdocs.NewCache(logger, fs)
	t.Cleanup(cache.Close)
	merchSvc, err := merchants.NewService(logger, database.DataPool(), cache, &billing.Config{})
	require.NoError(t, err)
	database.SetMerchantConfig(merchSvc)

	pspID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()
	impID := uuid.New()

	custPriced := uuid.New()
	custUnpriced := uuid.New()
	custExpiryOnly := uuid.New()
	custRenewed := uuid.New()
	custAbsent := uuid.New()

	subPriced := uuid.New()
	subUnpriced := uuid.New()
	subExpiryOnly := uuid.New()
	subRenewed := uuid.New()
	subAbsent := uuid.New()

	// Order-independence: subRenewed already received a fresher paid renewal ending Jan 25
	// and an earlier known started_at; ACTIVEMEMBERS reports a shorter Jan 10 rebill date
	// and a later started_at and must NEVER clobber either.
	fresherStart := time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC)
	fresherEnd := time.Date(2027, 1, 25, 23, 59, 59, 0, time.UTC)
	earlierKnownStart := now.Add(-120 * 24 * time.Hour)

	mctx := merchant.WithID(ctx, mid)
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		pool := database.DataPool()
		if _, err := pool.Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "ccbill-am-"+uuid.NewString()[:8]); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO billing.psps (merchant_id, id, key, rail, environment, account_id) VALUES ($1, $2, 'ccbill-main', 'ccbill', 'live', '945280')`, mid.UUID(), pspID); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO billing.products (merchant_id, id, key, display_name, tier_rank, archived, entitlements) VALUES ($1, $2, 'pro-usd', 'Pro USD', 1, false, ARRAY['pro:usd'])`, mid.UUID(), prodID); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO billing.prices (merchant_id, id, product_id, key, public_id, kind, provider_owned, provider_psp_id, provider_snapshot, archived, revision, edits, amount, currency, billing_interval_hours, provider_access_default)
			VALUES ($1, $2, $3, 'usd-30d', 'price_am_usd30', 'fixed', true, $4::uuid, jsonb_build_object('psp_id', $4::uuid::text), false, 1, 0, 23000000, 'USD', 720, true)`,
			mid.UUID(), priceID, prodID, pspID); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO billing.price_psp_bindings (merchant_id, price_id, psp_id, rail, configuration, flex_id, recurring_billing_option_id)
			VALUES ($1, $2, $3, 'ccbill', '{}'::jsonb, 'flex_usd', 'opt_usd')`,
			mid.UUID(), priceID, pspID); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO billing.imports (id, merchant_id, kind, status, as_of, imported, updated, skipped, blocked)
			VALUES ($1, $2, 'book', 'landed', $3, 5, 0, 0, 0)`,
			impID, mid.UUID(), now.Add(-time.Hour)); err != nil {
			return err
		}
		for _, cid := range []uuid.UUID{custPriced, custUnpriced, custExpiryOnly, custRenewed, custAbsent} {
			if _, err := pool.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), cid); err != nil {
				return err
			}
		}

		// 1. Priced active sub, unread, unbounded, missing started_at, with queued psp_reads + awaiting_read import_record.
		// Stored without leading zero ("550001") while CCBill returns "0550001" to prove rail_subscription_key matching.
		if _, err := pool.Exec(ctx, `INSERT INTO billing.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, provider_read_at, provider_access_default_snapshot)
			VALUES ($1, $2, $3, $4, $5, $6, 'ccbill', 'provider', false, '550001', 'active', NULL, NULL, true)`,
			mid.UUID(), subPriced, custPriced, prodID, priceID, pspID); err != nil {
			return err
		}
		// 2. Unpriced active sub, unread, unbounded, missing started_at — Slot #1 bounds period & start, Slot #2+ prices it via REBILL!
		if _, err := pool.Exec(ctx, `INSERT INTO billing.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, provider_read_at, provider_access_default_snapshot)
			VALUES ($1, $2, $3, $4, NULL, $5, 'ccbill', 'provider', false, '0550002', 'active', NULL, NULL, true)`,
			mid.UUID(), subUnpriced, custUnpriced, prodID, pspID); err != nil {
			return err
		}
		// 3. Active sub whose ACTIVEMEMBERS row carries only expiry_date (no next_billing_date).
		if _, err := pool.Exec(ctx, `INSERT INTO billing.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, provider_read_at, provider_access_default_snapshot)
			VALUES ($1, $2, $3, $4, $5, $6, 'ccbill', 'provider', false, '0550003', 'active', NULL, NULL, true)`,
			mid.UUID(), subExpiryOnly, custExpiryOnly, prodID, priceID, pspID); err != nil {
			return err
		}
		// 4. Order-independent sub: already has fresher paid renewal period ending Jan 25 and earlier started_at.
		if _, err := pool.Exec(ctx, `INSERT INTO billing.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at, provider_access_default_snapshot)
			VALUES ($1, $2, $3, $4, $5, $6, 'ccbill', 'provider', false, '0550004', 'active', $7, $8, $9, NULL, true)`,
			mid.UUID(), subRenewed, custRenewed, prodID, priceID, pspID, earlierKnownStart, fresherStart, fresherEnd); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO billing.invoices (id, merchant_id, customer_id, subscription_id, psp_id, origin, subscription_bill_kind, status, currency, subtotal, total, number, payment_status, collection_method, collection_owner, period_starts_at, period_ends_at, due_at, completed_at, finalized_at)
			VALUES ($1, $2, $3, $4, $5, 'subscription', 'renewal', 'paid', 'USD', 23000000, 23000000, 104, 'succeeded', 'charge_automatically', 'provider', $6, $7, $6, $8, $8)`,
			uuid.New(), mid.UUID(), custRenewed, subRenewed, pspID, fresherStart, fresherEnd, now.Add(-time.Hour)); err != nil {
			return err
		}
		// 5. Active sub ABSENT from ACTIVEMEMBERS: must NOT be ended/revoked and keeps its psp_reads row for normal probing.
		if _, err := pool.Exec(ctx, `INSERT INTO billing.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, provider_read_at, provider_access_default_snapshot)
			VALUES ($1, $2, $3, $4, $5, $6, 'ccbill', 'provider', false, '0550099', 'active', NULL, NULL, true)`,
			mid.UUID(), subAbsent, custAbsent, prodID, priceID, pspID); err != nil {
			return err
		}

		// Queue psp_reads, primary subscription_items, and awaiting_read import_records for every subscription.
		type seedRow struct {
			subID, custID uuid.UUID
			ref           string
			priceID       *uuid.UUID
		}
		for _, r := range []seedRow{
			{subPriced, custPriced, "550001", &priceID},
			{subUnpriced, custUnpriced, "0550002", nil},
			{subExpiryOnly, custExpiryOnly, "0550003", &priceID},
			{subRenewed, custRenewed, "0550004", &priceID},
			{subAbsent, custAbsent, "0550099", &priceID},
		} {
			if _, err := pool.Exec(ctx, `INSERT INTO billing.subscription_items (merchant_id, id, subscription_id, customer_id, position, is_primary, product_id, price_id, provider_access_default_snapshot)
				VALUES ($1, $2, $3, $4, 0, true, $5, $6, true)`,
				mid.UUID(), uuid.New(), r.subID, r.custID, prodID, r.priceID); err != nil {
				return err
			}
			if _, err := pool.Exec(ctx, `INSERT INTO billing.psp_reads (merchant_id, subscription_id, psp_id, reasons, due_at)
				VALUES ($1, $2, $3, ARRAY['import'], $4)`,
				mid.UUID(), r.subID, pspID, now.Add(-time.Minute)); err != nil {
				return err
			}
			if _, err := pool.Exec(ctx, `INSERT INTO billing.import_records (merchant_id, import_id, psp_id, kind, source_id, provider_ref, object_id, customer_id, state)
				VALUES ($1, $2, $3, 'subscription', $4, $4, $5, $6, 'awaiting_read')`,
				mid.UUID(), impID, pspID, r.ref, r.subID, r.custID); err != nil {
				return err
			}
		}
		return nil
	}))

	mock := ccbillmock.New()
	t.Cleanup(mock.Close)
	mock.SetClock(clock)

	signupPriced := time.Date(2026, 10, 10, 8, 30, 0, 0, time.UTC)
	rebillPriced := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
	signupUnpriced := now.Add(-36 * time.Hour)
	rebillUnpriced := time.Date(2027, 1, 10, 0, 0, 0, 0, time.UTC)
	signupExpiry := time.Date(2026, 11, 15, 9, 0, 0, 0, time.UTC)
	expiryOnlyDate := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	laterStartForRenewed := now.Add(-30 * 24 * time.Hour)
	shorterRebillForRenewed := time.Date(2027, 1, 10, 0, 0, 0, 0, time.UTC)

	mock.AddMember(ccbillmock.Member{
		SubscriptionID: "0550001",
		Subaccount:     "0000",
		Username:       "priced",
		Email:          "priced@example.test",
		Signup:         signupPriced,
		Rebill:         &rebillPriced,
	})
	mock.AddMember(ccbillmock.Member{
		SubscriptionID: "0550002",
		Subaccount:     "0000",
		Username:       "unpriced",
		Email:          "unpriced@example.test",
		Signup:         signupUnpriced,
		Rebill:         &rebillUnpriced,
	})
	mock.AddMember(ccbillmock.Member{
		SubscriptionID: "0550003",
		Subaccount:     "0000",
		Username:       "expiry",
		Email:          "expiry@example.test",
		Signup:         signupExpiry,
		Expiry:         &expiryOnlyDate,
	})
	mock.AddMember(ccbillmock.Member{
		SubscriptionID: "0550004",
		Subaccount:     "0000",
		Username:       "renewed",
		Email:          "renewed@example.test",
		Signup:         laterStartForRenewed,
		Rebill:         &shorterRebillForRenewed,
	})
	// Historical rebill within the last 24h for subUnpriced (picked up on Slot #2).
	mock.AddRebill(ccbillmock.Rebill{
		SubscriptionID: "0550002",
		TransactionID:  "099550002",
		At:             now.Add(-6 * time.Hour),
		Amount:         "23.00",
	})

	dl := ccbillint.NewDataLinkClient(logger, &billing.CCBillPSP{
		ClientAccnum:     "945280",
		Subaccounts:      []string{"0000"},
		DatalinkUsername: "u",
		DatalinkPassword: "p",
		Environment:      billing.EnvironmentLive,
	})
	dl.BaseURL = mock.URL()
	dl.Pacing = ccbillint.Pacing{
		Slots: abusestate.New(logger, nil),
		Now:   clock,
	}

	// --- SLOT #1: must spend DataLink slot #1 on ACTIVEMEMBERS before any 24h transaction pull ---
	var wait1 time.Duration
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		var err error
		wait1, err = StepHistory(ctx, database, mid.UUID(), pspID, dl, now)
		return err
	}))
	require.Equal(t, ccbillint.DataLinkInterval, wait1, "paced slot #1 must yield for 1h after ACTIVEMEMBERS")

	reqs := mock.Requests()
	require.Len(t, reqs, 1, "slot #1 must issue exactly one DataLink request")
	require.Equal(t, "ACTIVEMEMBERS", reqs[0].Types, "slot #1 must call ACTIVEMEMBERS first")
	require.Empty(t, mock.Calls(), "slot #1 must not invoke per-subscription viewSubscriptionStatus")

	// Verify DB state immediately after Slot #1.
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		q := database.Gen(ctx)
		pool := database.DataPool()

		// 1. subPriced: started_at, bounded period, provider_read_at, provider_schedules, product_access, MRR projection, cleared psp_reads, import_records='read'.
		gotPriced, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: subPriced})
		require.NoError(t, err)
		require.NotNil(t, gotPriced.StartedAt)
		require.True(t, gotPriced.StartedAt.UTC().Equal(signupPriced), "started_at got %s, want %s", gotPriced.StartedAt.UTC(), signupPriced)
		wantPricedEnd := ccbillint.DayEnd(rebillPriced)
		wantPricedStart := wantPricedEnd.Add(-720 * time.Hour)
		require.NotNil(t, gotPriced.CurrentPeriodStartsAt)
		require.NotNil(t, gotPriced.CurrentPeriodEndsAt)
		require.True(t, gotPriced.CurrentPeriodStartsAt.UTC().Equal(wantPricedStart), "period start got %s, want %s", gotPriced.CurrentPeriodStartsAt.UTC(), wantPricedStart)
		require.True(t, gotPriced.CurrentPeriodEndsAt.UTC().Equal(wantPricedEnd), "period end got %s, want %s", gotPriced.CurrentPeriodEndsAt.UTC(), wantPricedEnd)
		require.NotNil(t, gotPriced.ProviderReadAt)
		require.True(t, gotPriced.ProviderReadAt.UTC().Equal(now))

		psPriced, err := q.GetProviderSchedule(ctx, gen.GetProviderScheduleParams{MerchantID: mid.UUID(), PspID: pspID, Rail: "ccbill", RailSubscriptionID: "550001"})
		require.NoError(t, err)
		require.Equal(t, "active", psPriced.Status)
		require.Equal(t, "roster", psPriced.ObservationSource)
		require.NotNil(t, psPriced.NextBillingAt)
		require.True(t, psPriced.NextBillingAt.UTC().Equal(wantPricedEnd))
		require.NotNil(t, psPriced.StartedAt)
		require.True(t, psPriced.StartedAt.UTC().Equal(signupPriced))
		require.True(t, psPriced.ObservedAt.UTC().Equal(now))

		// Subscription access is derived on read (#1376), not materialized into billing.product_access.
		entSvc := entitlements.NewEntitlementService(database, clockwork.NewFakeClockAt(now))
		held, err := entSvc.Check(ctx, custPriced, billing.CheckEntitlementsParams{
			CustomerID:   billing.CustomerID(custPriced),
			Entitlements: []string{"pro:usd"},
			At:           now,
		})
		require.NoError(t, err)
		require.True(t, held.Entitlements["pro:usd"], "active hydrated sub must grant derived entitlement immediately")
		liveAccess, _, err := entSvc.ListProductAccessPage(ctx, entitlements.ProductAccessFilter{
			Customers: []uuid.UUID{custPriced},
			LiveOnly:  true,
		}, nil, 10)
		require.NoError(t, err)
		var sawSubWindow bool
		for _, w := range liveAccess {
			if w.ProductID == prodID && w.SourceType == string(models.AccessSourceSubscription) && w.SourceID == subPriced.String() {
				sawSubWindow = true
			}
		}
		require.True(t, sawSubWindow, "active hydrated sub must expose a live derived subscription access window immediately")

		var pricedMRR int
		var pricedOccurredAt time.Time
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM billing.mrr_movement_lines WHERE merchant_id = $1 AND subscription_id = $2`,
			mid.UUID(), subPriced).Scan(&pricedMRR))
		require.Equal(t, 1, pricedMRR, "priced hydrated sub must project a single mrr_movement_lines row")
		require.NoError(t, pool.QueryRow(ctx, `SELECT occurred_at FROM billing.mrr_movement_lines WHERE merchant_id = $1 AND subscription_id = $2 LIMIT 1`,
			mid.UUID(), subPriced).Scan(&pricedOccurredAt))
		require.True(t, pricedOccurredAt.UTC().Equal(signupPriced), "MRR line must be backdated to started_at (%s), got %s", signupPriced, pricedOccurredAt.UTC())

		var renewedMRR int
		var renewedOccurredAt time.Time
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM billing.mrr_movement_lines WHERE merchant_id = $1 AND subscription_id = $2`,
			mid.UUID(), subRenewed).Scan(&renewedMRR))
		require.Equal(t, 1, renewedMRR, "already-started priced sub hydrated by ACTIVEMEMBERS must project MRR even when startChanged and bounded are false")
		require.NoError(t, pool.QueryRow(ctx, `SELECT occurred_at FROM billing.mrr_movement_lines WHERE merchant_id = $1 AND subscription_id = $2 LIMIT 1`,
			mid.UUID(), subRenewed).Scan(&renewedOccurredAt))
		require.True(t, renewedOccurredAt.UTC().Equal(earlierKnownStart), "already-started priced sub MRR line must backdate to started_at (%s), got %s", earlierKnownStart, renewedOccurredAt.UTC())

		// 2. subUnpriced: started_at + bounded period + provider_read_at stamped on Slot #1 (price still NULL until Slot #2 REBILL).
		gotUnpriced, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: subUnpriced})
		require.NoError(t, err)
		require.Nil(t, gotUnpriced.PriceID)
		require.NotNil(t, gotUnpriced.StartedAt)
		require.True(t, gotUnpriced.StartedAt.UTC().Equal(signupUnpriced))
		require.NotNil(t, gotUnpriced.CurrentPeriodEndsAt)
		require.True(t, gotUnpriced.CurrentPeriodEndsAt.UTC().Equal(ccbillint.DayEnd(rebillUnpriced)))
		require.NotNil(t, gotUnpriced.ProviderReadAt)

		// 3. subExpiryOnly: bounded from expiry_date (DayEnd).
		gotExpiry, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: subExpiryOnly})
		require.NoError(t, err)
		require.NotNil(t, gotExpiry.StartedAt)
		require.True(t, gotExpiry.StartedAt.UTC().Equal(signupExpiry))
		require.NotNil(t, gotExpiry.CurrentPeriodEndsAt)
		require.True(t, gotExpiry.CurrentPeriodEndsAt.UTC().Equal(ccbillint.DayEnd(expiryOnlyDate)))
		require.NotNil(t, gotExpiry.ProviderReadAt)

		// 4. subRenewed (Order-independence): fresher Jan 25 period end and earlier started_at MUST NOT be clobbered!
		gotRenewed, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: subRenewed})
		require.NoError(t, err)
		require.NotNil(t, gotRenewed.StartedAt)
		require.True(t, gotRenewed.StartedAt.UTC().Equal(earlierKnownStart), "earlier started_at must never be overwritten by a later ACTIVEMEMBERS start")
		require.NotNil(t, gotRenewed.CurrentPeriodStartsAt)
		require.True(t, gotRenewed.CurrentPeriodStartsAt.UTC().Equal(fresherStart))
		require.NotNil(t, gotRenewed.CurrentPeriodEndsAt)
		require.True(t, gotRenewed.CurrentPeriodEndsAt.UTC().Equal(fresherEnd), "fresher paid renewal period end must never be shortened by ACTIVEMEMBERS; got %s", gotRenewed.CurrentPeriodEndsAt.UTC())
		require.NotNil(t, gotRenewed.ProviderReadAt)

		// 5. subAbsent: ABSENT from ACTIVEMEMBERS -> MUST stay active (never falsely ended/revoked) and keep its psp_reads row!
		gotAbsent, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: subAbsent})
		require.NoError(t, err)
		require.Equal(t, "active", gotAbsent.Status, "subscription absent from ACTIVEMEMBERS must never be falsely ended")
		require.Nil(t, gotAbsent.EndedAt)
		require.Nil(t, gotAbsent.ProviderReadAt)

		// Verify psp_reads cleared for all 4 matched active members and preserved for the absent one.
		var remainingReads []uuid.UUID
		rows, err := pool.Query(ctx, `SELECT subscription_id FROM billing.psp_reads WHERE merchant_id = $1 AND psp_id = $2`, mid.UUID(), pspID)
		require.NoError(t, err)
		defer rows.Close()
		for rows.Next() {
			var id uuid.UUID
			require.NoError(t, rows.Scan(&id))
			remainingReads = append(remainingReads, id)
		}
		require.NoError(t, rows.Err())
		require.Equal(t, []uuid.UUID{subAbsent}, remainingReads, "matched active members' psp_reads must be cleared; absent member stays queued")

		// Verify import_records marked 'read' for all 4 matched active members and still 'awaiting_read' for absent.
		for _, id := range []uuid.UUID{subPriced, subUnpriced, subExpiryOnly, subRenewed} {
			var state string
			require.NoError(t, pool.QueryRow(ctx, `SELECT state FROM billing.import_records WHERE merchant_id = $1 AND object_id = $2`, mid.UUID(), id).Scan(&state))
			require.Equal(t, "read", state, "matched member %s import_record must be marked read", id)
		}
		var absentState string
		require.NoError(t, pool.QueryRow(ctx, `SELECT state FROM billing.import_records WHERE merchant_id = $1 AND object_id = $2`, mid.UUID(), subAbsent).Scan(&absentState))
		require.Equal(t, "awaiting_read", absentState, "absent member import_record must remain awaiting_read")

		// Verify durable roster mark was persisted.
		rosterAt, err := q.GetPSPRosterMark(ctx, gen.GetPSPRosterMarkParams{MerchantID: mid.UUID(), PspID: pspID})
		require.NoError(t, err)
		require.True(t, rosterAt.UTC().Equal(now))
		return nil
	}))

	// --- SLOT #2 (1h later): must NOT re-call ACTIVEMEMBERS even though subAbsent is still unread;
	// must proceed straight into the 24h backward transaction walk! ---
	now = now.Add(ccbillint.DataLinkInterval)
	var wait2 time.Duration
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		var err error
		wait2, err = StepHistory(ctx, database, mid.UUID(), pspID, dl, now)
		return err
	}))
	require.Equal(t, ccbillint.DataLinkInterval, wait2)

	reqs = mock.Requests()
	require.Len(t, reqs, 2, "slot #2 must issue exactly one 24h transaction export")
	require.Equal(t, "ACTIVEMEMBERS", reqs[0].Types)
	require.Equal(t, "NEW,REBILL,CANCELLATION,EXPIRE,REFUND,CHARGEBACK", reqs[1].Types, "slot #2 must go straight to 24h transaction walk")

	// Slot #2's REBILL row priced subUnpriced and recorded its payment.
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		q := database.Gen(ctx)
		gotUnpriced, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: subUnpriced})
		require.NoError(t, err)
		require.NotNil(t, gotUnpriced.PriceID, "slot #2 REBILL must bind price on previously unpriced sub")
		require.Equal(t, priceID, *gotUnpriced.PriceID)

		pays, err := q.ListPaymentsPage(ctx, gen.ListPaymentsPageParams{MerchantID: mid.UUID(), SubscriptionID: &subUnpriced, RowLimit: 10})
		require.NoError(t, err)
		require.Len(t, pays, 1)
		require.Equal(t, "99550002", pays[0].TransactionID)
		return nil
	}))

	// --- SLOT #3 (another 1h later): still must NOT re-call ACTIVEMEMBERS ---
	now = now.Add(ccbillint.DataLinkInterval)
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		_, err := StepHistory(ctx, database, mid.UUID(), pspID, dl, now)
		return err
	}))
	reqs = mock.Requests()
	require.Len(t, reqs, 3)
	require.Equal(t, "ACTIVEMEMBERS", reqs[0].Types)
	require.Equal(t, "NEW,REBILL,CANCELLATION,EXPIRE,REFUND,CHARGEBACK", reqs[1].Types)
	require.Equal(t, "NEW,REBILL,CANCELLATION,EXPIRE,REFUND,CHARGEBACK", reqs[2].Types)
	require.Empty(t, mock.Unexpected())
}
