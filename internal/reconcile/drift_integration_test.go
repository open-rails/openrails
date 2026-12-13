//go:build integration

package reconcile

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

func TestDriftSQLDiffsAndProviderEndedAutoConverge(t *testing.T) {
	ctx, database, pool, schema, mid := setupMirrorTestDB(t)
	nmiPSP := seedMirrorPSP(t, ctx, pool, schema, mid, "nmi-drift", "nmi", "test", "gw-drift")
	stripePSP := seedMirrorPSP(t, ctx, pool, schema, mid, "stripe-drift", "stripe", "test", "acct_drift")

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	tbl := func(name string) string { return pgx.Identifier{schema, name}.Sanitize() }

	prodID := uuid.New()
	priceID := uuid.New()
	_, err := pool.Exec(ctx,
		`INSERT INTO `+tbl("products")+` (merchant_id, id, key, display_name, tier_rank, archived, entitlements) VALUES ($1, $2, 'pro', 'Pro', 1, false, ARRAY['pro:member'])`,
		mid.UUID(), prodID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("prices")+` (merchant_id, id, product_id, key, public_id, kind, archived, revision, edits, amount, currency, billing_interval_months) VALUES ($1, $2, $3, 'pro-monthly', 'price_pro_monthly', 'fixed', false, 1, 0, 19000000, 'USD', 1)`,
		mid.UUID(), priceID, prodID)
	require.NoError(t, err)

	seedCustomer := func() uuid.UUID {
		t.Helper()
		cid := uuid.New()
		_, cerr := pool.Exec(ctx, `INSERT INTO `+tbl("customers")+` (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), cid)
		require.NoError(t, cerr)
		return cid
	}

	// Mark merchant writes = readonly and destructive_armed = false to prove
	// verified provider-ended local convergence is never blocked by readonly.
	_, err = pool.Exec(ctx,
		`UPDATE `+tbl("merchants")+` SET writes = 'readonly', destructive_armed = false WHERE id = $1`,
		mid.UUID())
	require.NoError(t, err)

	// Record fresh PSP sync state so StaleRecord permits local convergence.
	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("psp_sync_state")+` (merchant_id, psp_id, read_at) VALUES ($1, $2, $3), ($1, $4, $3)`,
		mid.UUID(), nmiPSP, now, stripePSP)
	require.NoError(t, err)

	q := database.Gen(ctx)

	// 1. Provider canceled + Local active -> auto-converges locally to ended even under readonly!
	custCanceled := seedCustomer()
	subCanceled := uuid.New()
	periodStart := now.Add(-15 * 24 * time.Hour)
	periodEnd := now.Add(15 * 24 * time.Hour)
	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("subscriptions")+` (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at)
		 VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', false, 'nmi-dead-1', 'active', $7, $7, $8, $9)`,
		mid.UUID(), subCanceled, custCanceled, prodID, priceID, nmiPSP, periodStart, periodEnd, now)
	require.NoError(t, err)
	require.NoError(t, MarkProviderScheduleCanceled(ctx, q, mid.UUID(), nmiPSP, models.RailNMI, "nmi-dead-1", "deleted", nil, nil, now, ObservationSourceProbe))

	// 2. Provider paused + Local active -> stays live (reported in remaining & terms mismatch).
	custPaused := seedCustomer()
	subPaused := uuid.New()
	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("subscriptions")+` (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at)
		 VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', false, 'nmi-paused-1', 'active', $7, $7, $8, $9)`,
		mid.UUID(), subPaused, custPaused, prodID, priceID, nmiPSP, periodStart, periodEnd, now)
	require.NoError(t, err)
	require.NoError(t, MirrorProviderSchedule(ctx, q, mid.UUID(), nmiPSP, ProviderNMI, RemoteSubscription{
		RailSubscriptionID: "nmi-paused-1",
		Status:             SubscriptionStatusActive,
		Paused:             true,
		Amount:             "19.00",
		IntervalMonths:     1,
	}, now, ObservationSourceRoster, &now))

	// 3. Provider live + Local live + Terms mismatch (Stripe $25 vs local $19).
	custTerms := seedCustomer()
	subTerms := uuid.New()
	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("subscriptions")+` (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at)
		 VALUES ($1, $2, $3, $4, $5, $6, 'stripe', 'provider', false, 'sub_terms_1', 'active', $7, $7, $8, $9)`,
		mid.UUID(), subTerms, custTerms, prodID, priceID, stripePSP, periodStart, periodEnd, now)
	require.NoError(t, err)
	require.NoError(t, MirrorProviderSchedule(ctx, q, mid.UUID(), stripePSP, ProviderStripe, RemoteSubscription{
		RailSubscriptionID: "sub_terms_1",
		Status:             SubscriptionStatusActive,
		RawStatus:          "active",
		AmountCents:        2500,
		Currency:           "USD",
		IntervalMonths:     1,
	}, now, ObservationSourceRoster, &now))

	// 4. Provider live + No local subscription (unlinked schedule).
	require.NoError(t, MirrorProviderSchedule(ctx, q, mid.UUID(), stripePSP, ProviderStripe, RemoteSubscription{
		RailSubscriptionID: "sub_unlinked_1",
		Status:             SubscriptionStatusActive,
		RawStatus:          "active",
		CustomerID:         "cus_orphan",
		PlanID:             "price_orphan",
		AmountCents:        1900,
		Currency:           "USD",
		IntervalMonths:     1,
	}, now, ObservationSourceRoster, &now))

	// 5. Provider live + Local ended (still-billing canceled).
	custEnded := seedCustomer()
	subEnded := uuid.New()
	endedAt := now.Add(-30 * 24 * time.Hour)
	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("subscriptions")+` (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, end_reason, started_at, ended_at, provider_read_at)
		 VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', false, 'nmi-still-live-1', 'ended', 'unknown', $7, $8, $8)`,
		mid.UUID(), subEnded, custEnded, prodID, priceID, nmiPSP, now.Add(-90*24*time.Hour), endedAt)
	require.NoError(t, err)
	require.NoError(t, MirrorProviderSchedule(ctx, q, mid.UUID(), nmiPSP, ProviderNMI, RemoteSubscription{
		RailSubscriptionID: "nmi-still-live-1",
		Status:             SubscriptionStatusActive,
		Amount:             "19.00",
		IntervalMonths:     1,
	}, now, ObservationSourceRoster, &now))

	// Verify ConvergeProviderEnded auto-ends subCanceled under readonly while
	// leaving subPaused untouched.
	lc := subscriptions.NewSubscriptionLifecycleService(database, nil, nil, nil, nil, clockwork.NewFakeClockAt(now))
	converged, remaining, err := ConvergeProviderEnded(ctx, database, lc, mid.UUID(), nil, nil, now, 100)
	require.NoError(t, err)
	require.Equal(t, 1, converged, "confirmed canceled provider schedule auto-ends locally even under readonly")
	require.Len(t, remaining, 1)
	require.Equal(t, subPaused, remaining[0].SubscriptionID)
	require.Equal(t, ProviderSchedulePaused, remaining[0].ProviderStatus)

	gotCanceled, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: subCanceled})
	require.NoError(t, err)
	require.Equal(t, string(models.StatusEnded), gotCanceled.Status)

	// Verify HasNoLiveProviderSchedule detects paused schedule via provider_schedules mirror.
	noLivePaused, err := q.HasNoLiveProviderSchedule(ctx, gen.HasNoLiveProviderScheduleParams{
		MerchantID: mid.UUID(), SubscriptionID: subPaused, PausedReason: "the provider's schedule is paused",
	})
	require.NoError(t, err)
	require.True(t, noLivePaused)

	// Verify DiffUnlinkedProviderSchedules finds sub_unlinked_1.
	unlinked, err := DiffUnlinkedProviderSchedules(ctx, q, mid.UUID(), nil, 100)
	require.NoError(t, err)
	require.Len(t, unlinked, 1)
	require.Equal(t, "sub_unlinked_1", unlinked[0].RailSubscriptionID)

	// Verify DiffTermsMismatch finds subPaused (paused) and subTerms ($25 vs $19).
	termsDrifts, err := DiffTermsMismatch(ctx, q, mid.UUID(), nil, nil, 100)
	require.NoError(t, err)
	require.Len(t, termsDrifts, 2)
	bySub := map[uuid.UUID]TermsMismatchDrift{}
	for _, d := range termsDrifts {
		bySub[d.SubscriptionID] = d
	}
	require.True(t, bySub[subPaused].Paused)
	require.True(t, bySub[subTerms].AmountMismatch)

	// Verify ListDriftEndedLocalProviderLive finds subEnded via provider_schedules mirror.
	stillLive, err := q.ListDriftEndedLocalProviderLive(ctx, gen.ListDriftEndedLocalProviderLiveParams{
		MerchantID:      mid.UUID(),
		ActiveSince:     now.Add(-StillBillingActiveWindow),
		RefundSince:     now.Add(-StillBillingRefundWindow),
		Now:             now,
		NonTerminalOnly: true,
		RowLimit:        100,
	})
	require.NoError(t, err)
	require.Len(t, stillLive, 1)
	require.Equal(t, subEnded, stillLive[0].ID)
	require.NotNil(t, stillLive[0].ProviderStatus)
	require.Equal(t, "active", *stillLive[0].ProviderStatus)
}

func TestConvergeProviderEndedUsesHistoricalLastPaidPeriodEnd(t *testing.T) {
	ctx, database, pool, schema, mid := setupMirrorTestDB(t)
	nmiPSP := seedMirrorPSP(t, ctx, pool, schema, mid, "nmi-hist-end", "nmi", "test", "gw-hist-end")

	now := time.Date(2026, 12, 9, 20, 22, 0, 0, time.UTC)
	tbl := func(name string) string { return pgx.Identifier{schema, name}.Sanitize() }

	prodID := uuid.New()
	priceID := uuid.New()
	_, err := pool.Exec(ctx,
		`INSERT INTO `+tbl("products")+` (merchant_id, id, key, display_name, tier_rank, archived, entitlements) VALUES ($1, $2, 'pro', 'Pro', 1, false, ARRAY['pro:member'])`,
		mid.UUID(), prodID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("prices")+` (merchant_id, id, product_id, key, public_id, kind, archived, revision, edits, amount, currency, billing_interval_months) VALUES ($1, $2, $3, 'pro-monthly', 'price_pro_hist', 'fixed', false, 1, 0, 19000000, 'USD', 1)`,
		mid.UUID(), priceID, prodID)
	require.NoError(t, err)

	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("psp_sync_state")+` (merchant_id, psp_id, read_at) VALUES ($1, $2, $3)`,
		mid.UUID(), nmiPSP, now)
	require.NoError(t, err)

	custID := uuid.New()
	_, err = pool.Exec(ctx, `INSERT INTO `+tbl("customers")+` (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
	require.NoError(t, err)

	// Undated imported NMI schedule whose last settled payment was 6 months ago
	// and whose schedule was already deleted at NMI before observation today.
	subID := uuid.New()
	startedAt := time.Date(2025, 4, 9, 12, 0, 0, 0, time.UTC)
	lastPayAt := time.Date(2026, 6, 9, 12, 0, 0, 0, time.UTC)
	wantEndedAt := time.Date(2026, 7, 9, 12, 0, 0, 0, time.UTC)

	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("subscriptions")+` (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, provider_read_at)
		 VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', false, 'nmi-old-dead-1', 'active', $7, $8)`,
		mid.UUID(), subID, custID, prodID, priceID, nmiPSP, startedAt, now)
	require.NoError(t, err)

	invID := uuid.New()
	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("invoices")+` (id, merchant_id, customer_id, subscription_id, origin, subscription_bill_kind, status, currency, subtotal, total, number, payment_status, collection_method, collection_owner, period_starts_at, period_ends_at, due_at, completed_at, finalized_at)
		 VALUES ($1, $2, $3, $4, 'subscription', 'renewal', 'paid', 'USD', 19000000, 19000000, 1, 'succeeded', 'charge_automatically', 'provider', $5, $6, $5, $5, $5)`,
		invID, mid.UUID(), custID, subID, lastPayAt, wantEndedAt)
	require.NoError(t, err)

	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("payments")+` (merchant_id, id, customer_id, psp_id, subscription_id, invoice_id, channel, rail, transaction_id, amount, currency, occurred_at)
		 VALUES ($1, $2, $3, $4, $5, $6, 'rail', 'nmi', 'nmi-txn-6mo-ago', 19000000, 'USD', $7)`,
		mid.UUID(), uuid.New(), custID, nmiPSP, subID, invID, lastPayAt)
	require.NoError(t, err)

	q := database.Gen(ctx)
	require.NoError(t, MarkProviderScheduleCanceled(ctx, q, mid.UUID(), nmiPSP, models.RailNMI, "nmi-old-dead-1", "deleted", nil, nil, now, ObservationSourceProbe))

	lc := subscriptions.NewSubscriptionLifecycleService(database, nil, nil, nil, nil, clockwork.NewFakeClockAt(now))
	converged, remaining, err := ConvergeProviderEnded(ctx, database, lc, mid.UUID(), nil, nil, now, 100)
	require.NoError(t, err)
	require.Equal(t, 1, converged)
	require.Empty(t, remaining)

	got, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: subID})
	require.NoError(t, err)
	require.Equal(t, string(models.StatusEnded), got.Status)
	require.NotNil(t, got.EndedAt)
	require.True(t, got.EndedAt.UTC().Equal(wantEndedAt), "expected historical last paid period end %s, got %s", wantEndedAt, got.EndedAt.UTC())
	require.NotNil(t, got.CanceledAt)
	require.True(t, got.CanceledAt.UTC().Equal(wantEndedAt), "expected canceled_at <= ended_at (%s), got %s", wantEndedAt, got.CanceledAt.UTC())
}

func TestConvergeSubscriptionAbsentFromRosterUsesHistoricalPaidEnd(t *testing.T) {
	ctx, database, pool, schema, mid := setupMirrorTestDB(t)
	nmiPSP := seedMirrorPSP(t, ctx, pool, schema, mid, "nmi-absent-hist", "nmi", "test", "gw-absent-hist")

	now := time.Date(2026, 12, 11, 1, 45, 25, 0, time.UTC)
	tbl := func(name string) string { return pgx.Identifier{schema, name}.Sanitize() }

	prodID := uuid.New()
	priceID := uuid.New()
	_, err := pool.Exec(ctx,
		`INSERT INTO `+tbl("products")+` (merchant_id, id, key, display_name, tier_rank, archived, entitlements) VALUES ($1, $2, 'pro', 'Pro', 1, false, ARRAY['pro:member'])`,
		mid.UUID(), prodID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("prices")+` (merchant_id, id, product_id, key, public_id, kind, archived, revision, edits, amount, currency, billing_interval_hours) VALUES ($1, $2, $3, 'pro-30d', 'price_pro_30d', 'fixed', false, 1, 0, 23000000, 'USD', 720)`,
		mid.UUID(), priceID, prodID)
	require.NoError(t, err)

	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("psp_sync_state")+` (merchant_id, psp_id, read_at) VALUES ($1, $2, $3)`,
		mid.UUID(), nmiPSP, now)
	require.NoError(t, err)

	custID := uuid.New()
	_, err = pool.Exec(ctx, `INSERT INTO `+tbl("customers")+` (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
	require.NoError(t, err)

	subID := uuid.New()
	startedAt := time.Date(2025, 11, 2, 23, 59, 20, 0, time.UTC)
	lastPayAt := time.Date(2026, 7, 30, 9, 59, 22, 0, time.UTC)
	wantEndedAt := lastPayAt.Add(720 * time.Hour)

	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("subscriptions")+` (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at)
		 VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', false, 'nmi-absent-1', 'active', $7)`,
		mid.UUID(), subID, custID, prodID, priceID, nmiPSP, startedAt)
	require.NoError(t, err)

	repo := subscriptions.NewSubscriptionRepo(database)
	sub, err := repo.GetByID(ctx, subID)
	require.NoError(t, err)

	snap := &RemoteSnapshot{
		Provider:     ProviderNMI,
		FetchedAt:    now,
		Coverage:     SnapshotCoverage{SubscriptionsExhaustive: true},
		Capabilities: Capabilities{Subscriptions: true, Transactions: true},
		Transactions: []RemoteTransaction{
			{
				TransactionID:  "nmi-hist-sale-1",
				SubscriptionID: "nmi-absent-1",
				Type:           TransactionTypeSale,
				Success:        true,
				Amount:         "23.00",
				Currency:       "USD",
				OccurredAt:     lastPayAt,
			},
		},
	}

	lc := subscriptions.NewSubscriptionLifecycleService(database, nil, nil, nil, nil, clockwork.NewFakeClockAt(now))
	res, err := ConvergeSubscriptionFromSnapshot(ctx, database.Log, database, lc, sub, snap, now, 7*24*time.Hour)
	require.NoError(t, err)
	require.True(t, res.Applied)

	got, err := database.Gen(ctx).GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: subID})
	require.NoError(t, err)
	require.Equal(t, string(models.StatusEnded), got.Status)
	require.NotNil(t, got.EndReason)
	require.Equal(t, string(models.EndReasonProviderEnded), *got.EndReason)
	require.NotNil(t, got.EndedAt)
	require.True(t, got.EndedAt.UTC().Equal(wantEndedAt), "expected historical ended_at %s, got %s", wantEndedAt, got.EndedAt.UTC())
	require.NotNil(t, got.CanceledAt)
	require.True(t, got.CanceledAt.UTC().Equal(wantEndedAt), "expected historical canceled_at %s, got %s", wantEndedAt, got.CanceledAt.UTC())

	var logEndsAt time.Time
	err = pool.QueryRow(ctx,
		`SELECT to_ended_at FROM `+tbl("subscription_changes")+` WHERE merchant_id = $1 AND subscription_id = $2 AND kind = 'status' AND cancel_action IS NOT NULL ORDER BY occurred_at DESC, id DESC LIMIT 1`,
		mid.UUID(), subID).Scan(&logEndsAt)
	require.NoError(t, err)
	require.True(t, logEndsAt.UTC().Equal(wantEndedAt), "expected subscription_changes cancel to_ended_at %s, got %s", wantEndedAt, logEndsAt.UTC())
}

func TestDriftObserveMerchantsSkipsResumedPeriodEndCancel(t *testing.T) {
	ctx, database, pool, schema, mid := setupMirrorTestDB(t)
	stripePSP := seedMirrorPSP(t, ctx, pool, schema, mid, "stripe-resumed", "stripe", "test", "acct_resumed")

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	tbl := func(name string) string { return pgx.Identifier{schema, name}.Sanitize() }
	q := database.Gen(ctx)

	prodID := uuid.New()
	priceID := uuid.New()
	_, err := pool.Exec(ctx,
		`INSERT INTO `+tbl("products")+` (merchant_id, id, key, display_name, tier_rank, archived, entitlements) VALUES ($1, $2, 'pro', 'Pro', 1, false, ARRAY['pro:member'])`,
		mid.UUID(), prodID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("prices")+` (merchant_id, id, product_id, key, public_id, kind, archived, revision, edits, amount, currency, billing_interval_months) VALUES ($1, $2, $3, 'pro-monthly', 'price_pro_monthly', 'fixed', false, 1, 0, 19000000, 'USD', 1)`,
		mid.UUID(), priceID, prodID)
	require.NoError(t, err)

	custID := uuid.New()
	_, err = pool.Exec(ctx, `INSERT INTO `+tbl("customers")+` (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
	require.NoError(t, err)

	subID := uuid.New()
	periodStart := now.Add(-15 * 24 * time.Hour)
	periodEnd := now.Add(15 * 24 * time.Hour)
	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("subscriptions")+` (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at)
		 VALUES ($1, $2, $3, $4, $5, $6, 'stripe', 'provider', false, 'sub_resumed_1', 'active', $7, $7, $8, $9)`,
		mid.UUID(), subID, custID, prodID, priceID, stripePSP, periodStart, periodEnd, now)
	require.NoError(t, err)

	require.NoError(t, MarkProviderScheduleCanceled(ctx, q, mid.UUID(), stripePSP, models.RailStripe, "sub_resumed_1", "cancel_at_period_end", nil, nil, now, ObservationSourceAction))

	params := gen.ListDriftObserveMerchantsParams{
		AfterMerchantID: uuid.Nil,
		ActiveSince:     now.Add(-StillBillingActiveWindow),
		MerchantLimit:   100000,
	}
	page, err := database.GenDirectory().ListDriftObserveMerchants(ctx, params)
	require.NoError(t, err)
	require.NotContains(t, page, mid.UUID(), "a resumed member's period-end cancel record is not drift")

	require.NoError(t, MarkProviderScheduleCanceled(ctx, q, mid.UUID(), stripePSP, models.RailStripe, "sub_resumed_1", "deleted", nil, nil, now, ObservationSourceAction))

	page, err = database.GenDirectory().ListDriftObserveMerchants(ctx, params)
	require.NoError(t, err)
	require.Contains(t, page, mid.UUID())
}
