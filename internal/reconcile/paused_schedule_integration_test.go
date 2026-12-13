//go:build integration

package reconcile

import (
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/collection"
)

func TestSettleHotWindowPausedNMISchedules(t *testing.T) {
	ctx, database, pool, schema, mid := setupMirrorTestDB(t)
	nmiPSP := seedMirrorPSP(t, ctx, pool, schema, mid, "nmi-hot-paused", "nmi", "test", "gw-hot-paused")
	tbl := func(name string) string { return pgx.Identifier{schema, name}.Sanitize() }

	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	readAt := now.Add(-15 * time.Minute)
	rollingFuture := now.Add(90 * day)

	prodID := uuid.New()
	priceMonthly := uuid.New()
	priceAnnual := uuid.New()
	_, err := pool.Exec(ctx,
		`INSERT INTO `+tbl("products")+` (merchant_id, id, key, display_name, tier_rank, archived, entitlements) VALUES ($1, $2, 'pro', 'Pro', 1, false, ARRAY['pro:member'])`,
		mid.UUID(), prodID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("prices")+` (merchant_id, id, product_id, key, public_id, kind, archived, revision, edits, amount, currency, billing_interval_hours)
		 VALUES ($1, $2, $3, 'pro-30d', 'price_pro_30d', 'fixed', false, 1, 0, 20000000, 'USD', 720)`,
		mid.UUID(), priceMonthly, prodID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("prices")+` (merchant_id, id, product_id, key, public_id, kind, archived, revision, edits, amount, currency, billing_interval_months)
		 VALUES ($1, $2, $3, 'pro-annual', 'price_pro_annual', 'fixed', false, 1, 0, 200000000, 'USD', 12)`,
		mid.UUID(), priceAnnual, prodID)
	require.NoError(t, err)

	q := database.Gen(ctx)
	// Initial import stale episode (stale_since set, caught_up_at NULL) and
	// hot-window history cursor at now - 35d.
	require.NoError(t, q.OpenImportedPSPEpisodes(ctx, gen.OpenImportedPSPEpisodesParams{
		MerchantID: mid.UUID(), PspIds: []uuid.UUID{nmiPSP}, AsOf: now.Add(-time.Hour),
	}))
	require.NoError(t, q.UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
		MerchantID: mid.UUID(), PspID: nmiPSP, EventDomain: HistoryCursor, WatermarkAt: now.Add(-35 * day),
	}))

	awaitInvSeq := 9000
	seedPaused := func(railSubID string, priceID uuid.UUID, status string, dunningState *string, startedAt time.Time, periodEnd *time.Time, days, months int) (uuid.UUID, uuid.UUID) {
		t.Helper()
		custID := uuid.New()
		subID := uuid.New()
		_, err := pool.Exec(ctx, `INSERT INTO `+tbl("customers")+` (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
		require.NoError(t, err)
		_, err = pool.Exec(ctx,
			`INSERT INTO `+tbl("subscriptions")+` (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, provider_access_default_snapshot, rail_subscription_id, status, started_at, current_period_ends_at, provider_read_at)
			 VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', false, true, $7, $8, $9, $10, $11)`,
			mid.UUID(), subID, custID, prodID, priceID, nmiPSP, railSubID, status, startedAt, periodEnd, readAt)
		require.NoError(t, err)
		_, err = pool.Exec(ctx,
			`INSERT INTO `+tbl("subscription_items")+` (merchant_id, id, subscription_id, customer_id, position, is_primary, product_id, price_id, provider_access_default_snapshot)
			 VALUES ($1, $2, $3, $4, 0, true, $5, $6, true)`,
			mid.UUID(), uuid.New(), subID, custID, prodID, priceID)
		require.NoError(t, err)
		if status == "past_due" && dunningState != nil && *dunningState == "awaiting_method" && periodEnd != nil {
			awaitInvSeq++
			_, err = pool.Exec(ctx,
				`INSERT INTO `+tbl("invoices")+` (merchant_id, customer_id, subscription_id, number, origin, subscription_bill_kind, collection_owner, status, payment_status, collection_method, currency, subtotal, total, period_starts_at, period_ends_at, due_at, dunning_declines, dunning_transient_declines, dunning_wait, dunning_ends_at, finalized_at, created_at, updated_at)
				 VALUES ($1, $2, $3, $4, 'subscription', 'renewal', 'nmi_schedule', 'open', 'requires_payment_method', 'charge_automatically', 'USD', 20000000, 20000000, $5, $6, $5, 1, 0, 'payment_method', $7, $8, $8, $8)`,
				mid.UUID(), custID, subID, awaitInvSeq, *periodEnd, periodEnd.Add(30*day), now.Add(14*day), now)
			require.NoError(t, err)
		}
		require.NoError(t, MirrorProviderSchedule(ctx, q, mid.UUID(), nmiPSP, ProviderNMI, RemoteSubscription{
			RailSubscriptionID: railSubID,
			Status:             SubscriptionStatusUnknown,
			RawStatus:          "paused",
			Paused:             true,
			NextBillingAt:      &rollingFuture,
			Amount:             "20.00",
			IntervalDays:       days,
			IntervalMonths:     months,
		}, readAt, ObservationSourceRoster, &readAt))
		return custID, subID
	}

	invSeq := 0
	seedPayment := func(custID, subID uuid.UUID, txnID string, occurredAt time.Time) {
		t.Helper()
		invSeq++
		invID := uuid.New()
		_, err := pool.Exec(ctx,
			`INSERT INTO `+tbl("invoices")+` (id, merchant_id, customer_id, subscription_id, origin, subscription_bill_kind, status, currency, subtotal, total, number, payment_status, collection_method, collection_owner, period_starts_at, period_ends_at, due_at, completed_at, finalized_at)
			 VALUES ($1, $2, $3, $4, 'subscription', 'renewal', 'paid', 'USD', 20000000, 20000000, $5, 'succeeded', 'charge_automatically', 'provider', $6, $7, $6, $6, $6)`,
			invID, mid.UUID(), custID, subID, invSeq, occurredAt, occurredAt.Add(30*day))
		require.NoError(t, err)
		_, err = pool.Exec(ctx,
			`INSERT INTO `+tbl("payments")+` (merchant_id, id, customer_id, psp_id, subscription_id, invoice_id, channel, rail, transaction_id, amount, currency, occurred_at)
			 VALUES ($1, $2, $3, $4, $5, $6, 'rail', 'nmi', $7, 20000000, 'USD', $8)`,
			mid.UUID(), uuid.New(), custID, nmiPSP, subID, invID, txnID, occurredAt)
		require.NoError(t, err)
	}

	// 1. Paused monthly with recent payment (paid_through > now) -> active + cancel_at_period_end.
	recentPay := now.Add(-10 * day)
	liveCust, liveSub := seedPaused("nmi-hot-live", priceMonthly, "active", nil, now.Add(-40*day), nil, 30, 0)
	seedPayment(liveCust, liveSub, "txn-hot-live", recentPay)

	// 2. Paused monthly with expired payment (paid_through <= now) -> ended at paid_through.
	oldPay := now.Add(-60 * day)
	expCust, expiredSub := seedPaused("nmi-hot-expired", priceMonthly, "active", nil, now.Add(-90*day), nil, 30, 0)
	seedPayment(expCust, expiredSub, "txn-hot-expired", oldPay)

	// 3. Paused monthly never paid, covered by 35d hot window -> ended at started_at.
	neverStart := now.Add(-50 * day)
	_, neverSub := seedPaused("nmi-hot-never", priceMonthly, "active", nil, neverStart, nil, 30, 0)

	// 4. Paused annual never paid, NOT covered by 35d hot window -> stays active/unconfirmed.
	_, annualSub := seedPaused("nmi-hot-annual", priceAnnual, "active", nil, now.Add(-100*day), nil, 0, 12)

	// 5. Intentional OpenRails past_due/awaiting_method pause -> left untouched.
	awaiting := string(models.DunningStateAwaitingMethod)
	dunningEnd := now.Add(-10 * day)
	_, dunningSub := seedPaused("nmi-hot-dunning", priceMonthly, "past_due", &awaiting, now.Add(-60*day), &dunningEnd, 30, 0)

	v := &Verifier{
		DB:    database,
		Clock: clockwork.NewFakeClockAt(now),
		Log:   slog.Default(),
	}
	settled, hadDeferred, err := v.settleHotWindowSubscriptions(ctx, mid, nmiPSP, now)
	require.NoError(t, err)
	require.True(t, hadDeferred)
	require.Equal(t, 3, settled, "live-paid, expired-paid, and covered-never-paid paused schedules settle")

	// 1. Live paid paused schedule -> active + cancel_at_period_end through recentPay + 30d.
	gotLive, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: liveSub})
	require.NoError(t, err)
	require.Equal(t, string(models.StatusActive), gotLive.Status)
	require.True(t, gotLive.CancelAtPeriodEnd)
	require.NotNil(t, gotLive.EndReason)
	require.Equal(t, string(models.EndReasonProviderEnded), *gotLive.EndReason)
	require.NotNil(t, gotLive.CurrentPeriodStartsAt)
	require.True(t, recentPay.Equal(gotLive.CurrentPeriodStartsAt.UTC()))
	require.NotNil(t, gotLive.CurrentPeriodEndsAt)
	require.True(t, recentPay.Add(30*day).Equal(gotLive.CurrentPeriodEndsAt.UTC()))
	hasLiveAccess, err := q.HasLiveProductAccess(ctx, gen.HasLiveProductAccessParams{
		MerchantID: mid.UUID(), CustomerID: liveCust, ProductID: prodID, AtTime: now,
	})
	require.NoError(t, err)
	require.True(t, hasLiveAccess, "paid_through > now paused schedule must preserve active product access")

	// 2. Expired paid paused schedule -> ended at oldPay + 30d.
	gotExp, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: expiredSub})
	require.NoError(t, err)
	require.Equal(t, string(models.StatusEnded), gotExp.Status)
	require.NotNil(t, gotExp.EndReason)
	require.Equal(t, string(models.EndReasonProviderEnded), *gotExp.EndReason)
	require.NotNil(t, gotExp.EndedAt)
	require.True(t, oldPay.Add(30*day).Equal(gotExp.EndedAt.UTC()))

	// 3. Never-paid monthly covered by 35d hot window -> ended at started_at.
	gotNever, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: neverSub})
	require.NoError(t, err)
	require.Equal(t, string(models.StatusEnded), gotNever.Status)
	require.NotNil(t, gotNever.EndReason)
	require.Equal(t, string(models.EndReasonProviderEnded), *gotNever.EndReason)
	require.NotNil(t, gotNever.EndedAt)
	require.True(t, neverStart.Equal(gotNever.EndedAt.UTC()))

	// 4. Uncovered annual -> stays active and parked as unverified in psp_reads.
	gotAnnual, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: annualSub})
	require.NoError(t, err)
	require.Equal(t, string(models.StatusActive), gotAnnual.Status)
	require.False(t, gotAnnual.CancelAtPeriodEnd)
	require.Nil(t, gotAnnual.CurrentPeriodEndsAt)
	var annualParked int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM `+tbl("psp_reads")+` WHERE merchant_id = $1 AND subscription_id = $2 AND 'unverified' = ANY(reasons)`,
		mid.UUID(), annualSub).Scan(&annualParked))
	require.Equal(t, 1, annualParked)

	// 5. Intentional past_due/awaiting_method pause -> untouched.
	gotDunning, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: dunningSub})
	require.NoError(t, err)
	require.Equal(t, string(models.StatusPastDue), gotDunning.Status)
	require.NotNil(t, gotDunning.CurrentPeriodEndsAt)
	invRow, err := q.GetSubscriptionCaseAt(ctx, gen.GetSubscriptionCaseAtParams{
		MerchantID:      mid.UUID(),
		SubscriptionID:  dunningSub,
		CollectionOwner: gotDunning.CollectionPolicy,
		DueAt:           gotDunning.CurrentPeriodEndsAt.UTC(),
	})
	require.NoError(t, err)
	dunningCase, hasCase := collection.CaseOf(invRow)
	require.True(t, hasCase)
	require.Equal(t, models.DunningStateAwaitingMethod, collection.DeriveDunningState(models.SubscriptionStatus(gotDunning.Status), models.CollectionPolicy(gotDunning.CollectionPolicy), dunningCase, hasCase))
}
