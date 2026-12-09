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
		`INSERT INTO `+tbl("subscriptions")+` (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, sync_status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at)
		 VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', false, 'nmi-dead-1', 'active', 'verified', $7, $7, $8, $9)`,
		mid.UUID(), subCanceled, custCanceled, prodID, priceID, nmiPSP, periodStart, periodEnd, now)
	require.NoError(t, err)
	require.NoError(t, MarkProviderScheduleCanceled(ctx, q, mid.UUID(), nmiPSP, models.RailNMI, "nmi-dead-1", "deleted", nil, nil, now, ObservationSourceProbe))

	// 2. Provider paused + Local active -> stays live (reported in remaining & terms mismatch).
	custPaused := seedCustomer()
	subPaused := uuid.New()
	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("subscriptions")+` (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, sync_status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at)
		 VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', false, 'nmi-paused-1', 'active', 'verified', $7, $7, $8, $9)`,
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
		`INSERT INTO `+tbl("subscriptions")+` (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, sync_status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at)
		 VALUES ($1, $2, $3, $4, $5, $6, 'stripe', 'provider', false, 'sub_terms_1', 'active', 'verified', $7, $7, $8, $9)`,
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
		`INSERT INTO `+tbl("subscriptions")+` (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, sync_status, cancel_type, started_at, ended_at, provider_read_at)
		 VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', false, 'nmi-still-live-1', 'ended', 'verified', 'unknown', $7, $8, $8)`,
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
