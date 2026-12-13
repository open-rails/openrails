//go:build integration

package metrics

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
)

func TestCommittedNRRHeadlineRolling30dAndLayer2Parity(t *testing.T) {
	env := newParityEnv(t)
	ctx := env.mctx
	mid := env.mid.UUID()

	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	// 5 customers, all starting well before the 30d window ([2026-05-17, 2026-06-16)):
	// - custA ($100): stays active unchanged -> cmrr_start=100, cmrr_end=100
	// - custB ($100): cancels at period end on 2026-06-05 (period ends 2026-06-25 > To) -> cmrr_start=100, cmrr_end=0
	// - custC ($100): cancels immediately on 2026-05-22, reactivates on 2026-06-02 at $120 -> cmrr_start=100, cmrr_end=120
	// - custD ($100): schedules pending downgrade to $60 on 2026-06-08 -> cmrr_start=100, cmrr_end=60
	// - custE ($100): canceled at period end BEFORE window start (decided 2026-05-10, ends 2026-06-20) -> cmrr_start=0 (excluded!)
	// Headline 30d Committed NRR = (100 + 0 + 120 + 60) / (100 + 100 + 100 + 100) = 280 / 400 = 0.70.
	custA, custB := env.custA, env.custB
	custC, custD, custE := uuid.New(), uuid.New(), uuid.New()
	price100 := uuid.New()
	price120 := uuid.New()
	price60 := uuid.New()

	tStart := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	tPreCancelDecided := time.Date(2026, 5, 10, 0, 0, 0, 0, time.UTC)
	tPreCancelEnds := time.Date(2026, 6, 20, 0, 0, 0, 0, time.UTC)
	tCancelBDecided := time.Date(2026, 6, 5, 0, 0, 0, 0, time.UTC)
	tCancelBEnds := time.Date(2026, 6, 25, 0, 0, 0, 0, time.UTC)
	tCancelC := time.Date(2026, 5, 22, 0, 0, 0, 0, time.UTC)
	tReactivateC := time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC)
	tDowngradeD := time.Date(2026, 6, 8, 0, 0, 0, 0, time.UTC)
	tDowngradeDue := time.Date(2026, 6, 28, 0, 0, 0, 0, time.UTC)

	subA, itemA := uuid.New(), uuid.New()
	subB, itemB := uuid.New(), uuid.New()
	subC1, itemC1 := uuid.New(), uuid.New()
	subC2, itemC2 := uuid.New(), uuid.New()
	subD, itemD := uuid.New(), uuid.New()
	subE, itemE := uuid.New(), uuid.New()

	err := env.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		for _, c := range []uuid.UUID{custC, custD, custE} {
			_, err := tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid, c)
			require.NoError(t, err)
		}
		for _, pr := range []struct {
			id  uuid.UUID
			key string
			amt int64
		}{
			{price100, "p100", 100_000_000},
			{price120, "p120", 120_000_000},
			{price60, "p60", 60_000_000},
		} {
			_, err := tx.Exec(ctx, `INSERT INTO billing.prices (merchant_id, id, product_id, key, public_id, kind, amount, currency, billing_interval_months, archived, revision, edits)
				VALUES ($1, $2, $3, $4, 'prod-a:' || $4, 'fixed', $5, 'USD', 1, false, 1, 0)`,
				mid, pr.id, env.prodA, pr.key, pr.amt)
			require.NoError(t, err)
		}

		insertSub := func(subID, itemID, custID, priceID uuid.UUID, status string, startedAt time.Time, endedAt *time.Time) {
			var er *string
			if status == "ended" {
				s := "user"
				er = &s
			}
			_, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
				merchant_id, id, customer_id, psp_id, product_id, price_id, status, end_reason, rail, collection_policy, card_subscription, started_at, ended_at, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'stripe', 'engine', true, $9, $10, $9, $9)`,
				mid, subID, custID, env.pspID, env.prodA, priceID, status, er, startedAt, endedAt)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO billing.subscription_items (
				merchant_id, id, subscription_id, customer_id, product_id, price_id, is_primary, quantity, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, true, 1, $7, $7)`,
				mid, itemID, subID, custID, env.prodA, priceID, startedAt)
			require.NoError(t, err)
		}

		insertSub(subA, itemA, custA, price100, "active", tStart, nil)
		insertSub(subB, itemB, custB, price100, "active", tStart, nil)
		insertSub(subC1, itemC1, custC, price100, "ended", tStart, &tCancelC)
		insertSub(subC2, itemC2, custC, price120, "active", tReactivateC, nil)
		insertSub(subD, itemD, custD, price100, "active", tStart, nil)
		insertSub(subE, itemE, custE, price100, "active", tStart, nil)

		insertLevel := func(subID, itemID, custID, priceID uuid.UUID, at time.Time, before, after int64, returned bool) {
			_, err := tx.Exec(ctx, `INSERT INTO billing.mrr_log (
				merchant_id, subscription_id, subscription_item_id, customer_id, kind, occurred_at, change_id,
				currency, product_id, price_id, mrr_before, mrr, cause, imported, returned
			) VALUES ($1,$2,$3,$4,'level',$5,$6,'USD',$7,$8,$9,$10,'subscribed',false,$11)`,
				mid, subID, itemID, custID, at, uuid.New(), env.prodA, priceID, before, after, returned)
			require.NoError(t, err)
		}
		insertCancel := func(subID, custID uuid.UUID, decidedAt, endsAt time.Time) {
			_, err := tx.Exec(ctx, `INSERT INTO billing.mrr_log (
				merchant_id, subscription_id, customer_id, kind, occurred_at, change_id,
				action, end_reason, decided_at, ends_at
			) VALUES ($1,$2,$3,'cancel',$4,$5,'decided','user',$4,$6)`,
				mid, subID, custID, decidedAt, uuid.New(), endsAt)
			require.NoError(t, err)
		}

		insertLevel(subA, itemA, custA, price100, tStart, 0, 100_000_000, false)
		insertLevel(subB, itemB, custB, price100, tStart, 0, 100_000_000, false)
		insertCancel(subB, custB, tCancelBDecided, tCancelBEnds)

		insertLevel(subC1, itemC1, custC, price100, tStart, 0, 100_000_000, false)
		insertCancel(subC1, custC, tCancelC, tCancelC)
		insertLevel(subC2, itemC2, custC, price120, tReactivateC, 0, 120_000_000, true)

		insertLevel(subD, itemD, custD, price100, tStart, 0, 100_000_000, false)
		_, err := tx.Exec(ctx, `INSERT INTO billing.subscription_changes (
			merchant_id, id, subscription_id, subscription_item_id, kind, occurred_at, to_price_id, to_quantity, to_due_at
		) VALUES ($1, $2, $3, $4, 'pending_change', $5, $6, 1, $7)`,
			mid, uuid.Must(uuid.NewV7()), subD, itemD, tDowngradeD, price60, tDowngradeDue)
		require.NoError(t, err)

		insertLevel(subE, itemE, custE, price100, tStart, 0, 100_000_000, false)
		insertCancel(subE, custE, tPreCancelDecided, tPreCancelEnds)

		_, err = tx.Exec(ctx, `INSERT INTO billing.psp_sync_state (merchant_id, psp_id, stale_since, read_at)
			VALUES ($1, $2, NULL, $3)`, mid, env.pspID, now)
		require.NoError(t, err)
		return nil
	})
	require.NoError(t, err)

	_, err = mrrhistory.BackfillMerchant(ctx, env.db.DataPool(), mid)
	require.NoError(t, err)
	require.NoError(t, mrrhistory.AdvanceCheckpoints(ctx, env.db.DataPool(), mid))

	svc := NewService(env.db)
	usd := map[string][]string{"currency": {"USD"}}

	// 1. Headline 30d Committed NRR.
	headlinePlan, verr := ValidateAt(&Query{
		Measures: []string{"committed_nrr"},
		Filters:  usd,
		Range:    &QueryRange{Last: "30d"},
	}, now)
	require.Nil(t, verr)

	cteHead, err := svc.ExecuteCTE(ctx, headlinePlan)
	require.NoError(t, err)
	l2Head, err := svc.Execute(ctx, headlinePlan)
	require.NoError(t, err)
	require.Equal(t, canonicalResult(t, cteHead), canonicalResult(t, l2Head), "headline CTE vs Layer-2 parity")
	require.Len(t, l2Head.Rows, 1)
	require.InDelta(t, 0.70, l2Head.Rows[0][0].(float64), 1e-12, "committed_nrr = (100+0+120+60)/400 = 0.70")

	// 2. Daily rolling 30-day series: 30 buckets, ending on the exact 30d headline!
	dailyPlan, verr := ValidateAt(&Query{
		Measures: []string{"committed_nrr"},
		By:       []string{"time"},
		Grain:    "day",
		Filters:  usd,
		Range:    &QueryRange{Last: "30d"},
	}, now)
	require.Nil(t, verr)

	cteDaily, err := svc.ExecuteCTE(ctx, dailyPlan)
	require.NoError(t, err)
	l2Daily, err := svc.Execute(ctx, dailyPlan)
	require.NoError(t, err)
	require.Equal(t, canonicalResult(t, cteDaily), canonicalResult(t, l2Daily), "daily CTE vs Layer-2 parity")
	require.Len(t, l2Daily.Rows, 30)
	lastDaily := l2Daily.Rows[len(l2Daily.Rows)-1][1].(float64)
	require.InDelta(t, l2Head.Rows[0][0].(float64), lastDaily, 1e-12, "last daily rolling 30d point must match 30d headline exactly")

	// 3. Monthly period Committed NRR: CTE vs Layer-2 parity.
	monthlyPlan, verr := ValidateAt(&Query{
		Measures: []string{"committed_nrr"},
		By:       []string{"time"},
		Grain:    "month",
		Filters:  usd,
		Range:    &QueryRange{From: "2026-04-01", To: "2026-06-30"},
	}, now)
	require.Nil(t, verr)
	cteMonth, err := svc.ExecuteCTE(ctx, monthlyPlan)
	require.NoError(t, err)
	l2Month, err := svc.Execute(ctx, monthlyPlan)
	require.NoError(t, err)
	require.Equal(t, canonicalResult(t, cteMonth), canonicalResult(t, l2Month), "monthly CTE vs Layer-2 parity")
}

func TestCustomerCentricRetentionGRRLTVAndLayer3Parity(t *testing.T) {
	env := newParityEnv(t)
	ctx := env.mctx
	mid := env.mid.UUID()

	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	cust1, cust2 := env.custA, env.custB
	cust3 := uuid.New()

	tJan := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	// Month Feb (2026-02-01..2026-03-01):
	// - cust1 starts at $10, expands to $20 (Feb 5), contracts to $15 (Feb 15) -> ends at $15 >= $10 (GRR 100%, NRR 150%)
	// - cust2 starts at $20, churns to $0 (Feb 6), reactivates to $10 (Feb 18) -> retained at $10 (churn 0, NRR 50%, GRR 50%)
	// - cust3 starts at $10, churns to $0 (Feb 8), reactivates to $10 (Feb 12), expands to $25 (Feb 20) -> retained at $25 (churn 0, net_expansion includes +$15!)
	// Opening base Feb: $40 (3 subs). Ending retained Feb: $15 + $10 + $25 = $50 -> NRR = 50/40 = 1.25.
	// GRR Feb: LEAST(15,10) + LEAST(10,20) + LEAST(25,10) = 10 + 10 + 10 = $30 -> GRR = 30/40 = 0.75.
	// Subscriber churn Feb: 0/3 = 0.0!
	// Net expansion Feb: cust1 (+10 - 5 = +5) + cust3 (+15) = +$20!
	// Trailing 3m churn at end of Mar (2026-04-01, window Jan 1..Apr 1 -> wait use May 1 with window Feb 1..May 1):
	// cust2 churned and reactivated in Feb, so 0 of 3 base customers churned in [Feb 1, May 1) -> trailing churn = 0 (ltv = nil), NOT 1/3!
	tFeb5 := time.Date(2026, 2, 5, 0, 0, 0, 0, time.UTC)
	tFeb6 := time.Date(2026, 2, 6, 0, 0, 0, 0, time.UTC)
	tFeb8 := time.Date(2026, 2, 8, 0, 0, 0, 0, time.UTC)
	tFeb12 := time.Date(2026, 2, 12, 0, 0, 0, 0, time.UTC)
	tFeb15 := time.Date(2026, 2, 15, 0, 0, 0, 0, time.UTC)
	tFeb18 := time.Date(2026, 2, 18, 0, 0, 0, 0, time.UTC)
	tFeb20 := time.Date(2026, 2, 20, 0, 0, 0, 0, time.UTC)

	sub1, item1 := uuid.New(), uuid.New()
	sub2a, item2a := uuid.New(), uuid.New()
	sub2b, item2b := uuid.New(), uuid.New()
	sub3a, item3a := uuid.New(), uuid.New()
	sub3b, item3b := uuid.New(), uuid.New()

	err := env.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid, cust3)
		require.NoError(t, err)

		addSub := func(subID, itemID, custID uuid.UUID, status string, startedAt time.Time, endedAt *time.Time) {
			var er *string
			if status == "ended" {
				s := "user"
				er = &s
			}
			_, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
				merchant_id, id, customer_id, psp_id, product_id, price_id, status, end_reason, rail, collection_policy, card_subscription, started_at, ended_at, created_at, updated_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,'stripe','engine',true,$9,$10,$9,$9)`,
				mid, subID, custID, env.pspID, env.prodA, env.priceA, status, er, startedAt, endedAt)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO billing.subscription_items (
				merchant_id, id, subscription_id, customer_id, product_id, price_id, is_primary, quantity, created_at, updated_at
			) VALUES ($1,$2,$3,$4,$5,$6,true,1,$7,$7)`,
				mid, itemID, subID, custID, env.prodA, env.priceA, startedAt)
			require.NoError(t, err)
		}

		addSub(sub1, item1, cust1, "active", tJan, nil)
		addSub(sub2a, item2a, cust2, "ended", tJan, &tFeb6)
		addSub(sub2b, item2b, cust2, "active", tFeb18, nil)
		addSub(sub3a, item3a, cust3, "ended", tJan, &tFeb8)
		addSub(sub3b, item3b, cust3, "active", tFeb12, nil)

		insertLevel := func(subID, itemID, custID uuid.UUID, at time.Time, before, after int64, cause string, returned bool) {
			_, err := tx.Exec(ctx, `INSERT INTO billing.mrr_log (
				merchant_id, subscription_id, subscription_item_id, customer_id, kind, occurred_at, change_id,
				currency, product_id, price_id, mrr_before, mrr, cause, imported, returned
			) VALUES ($1,$2,$3,$4,'level',$5,$6,'USD',$7,$8,$9,$10,$11,false,$12)`,
				mid, subID, itemID, custID, at, uuid.New(), env.prodA, env.priceA, before, after, cause, returned)
			require.NoError(t, err)
		}
		insertCancel := func(subID, custID uuid.UUID, at time.Time) {
			_, err := tx.Exec(ctx, `INSERT INTO billing.mrr_log (
				merchant_id, subscription_id, customer_id, kind, occurred_at, change_id,
				action, end_reason, decided_at, ends_at
			) VALUES ($1,$2,$3,'cancel',$4,$5,'decided','user',$4,$4)`,
				mid, subID, custID, at, uuid.New())
			require.NoError(t, err)
		}

		insertLevel(sub1, item1, cust1, tJan, 0, 10_000_000, mrrhistory.CauseSubscribed, false)
		insertLevel(sub1, item1, cust1, tFeb5, 10_000_000, 20_000_000, mrrhistory.CausePriceChange, false)
		insertLevel(sub1, item1, cust1, tFeb15, 20_000_000, 15_000_000, mrrhistory.CausePriceChange, false)

		insertLevel(sub2a, item2a, cust2, tJan, 0, 20_000_000, mrrhistory.CauseSubscribed, false)
		insertCancel(sub2a, cust2, tFeb6)
		insertLevel(sub2b, item2b, cust2, tFeb18, 0, 10_000_000, mrrhistory.CauseSubscribed, true)

		insertLevel(sub3a, item3a, cust3, tJan, 0, 10_000_000, mrrhistory.CauseSubscribed, false)
		insertCancel(sub3a, cust3, tFeb8)
		insertLevel(sub3b, item3b, cust3, tFeb12, 0, 10_000_000, mrrhistory.CauseSubscribed, true)
		insertLevel(sub3b, item3b, cust3, tFeb20, 10_000_000, 25_000_000, mrrhistory.CausePriceChange, false)

		_, err = tx.Exec(ctx, `INSERT INTO billing.psp_sync_state (merchant_id, psp_id, stale_since, read_at)
			VALUES ($1, $2, NULL, $3)`, mid, env.pspID, now)
		require.NoError(t, err)
		return nil
	})
	require.NoError(t, err)

	_, err = mrrhistory.BackfillMerchant(ctx, env.db.DataPool(), mid)
	require.NoError(t, err)
	require.NoError(t, mrrhistory.AdvanceCheckpoints(ctx, env.db.DataPool(), mid))

	svc := NewService(env.db)
	usd := map[string][]string{"currency": {"USD"}}

	// Completed UTC monthly series (uses Layer-3 mrr_retention_monthly on Execute vs CTE on ExecuteCTE!).
	plan, verr := ValidateAt(&Query{
		Measures: []string{"nrr", "grr", "subscriber_churn_rate", "net_expansion_mrr"},
		By:       []string{"time"},
		Grain:    "month",
		Filters:  usd,
		Range:    &QueryRange{From: "2026-02-01", To: "2026-02-28"},
	}, now)
	require.Nil(t, verr)

	cteRes, err := svc.ExecuteCTE(ctx, plan)
	require.NoError(t, err)
	l3Res, err := svc.Execute(ctx, plan)
	require.NoError(t, err)
	require.Equal(t, canonicalResult(t, cteRes), canonicalResult(t, l3Res), "Layer-3 mrr_retention_monthly must match CTE bit-for-bit")
	require.Len(t, l3Res.Rows, 1)
	row := l3Res.Rows[0]
	require.InDelta(t, 1.25, row[1].(float64), 1e-12, "NRR = 50/40 = 1.25")
	require.InDelta(t, 0.75, row[2].(float64), 1e-12, "GRR = (10+10+10)/40 = 0.75")
	require.InDelta(t, 0.0, row[3].(float64), 1e-12, "subscriber_churn_rate = 0 (all 3 base customers retained at end of Feb)")
	require.Equal(t, MoneyCell{Amount: 20_000_000, Scale: 6}, row[4], "net_expansion_mrr = +5 (cust1) + 15 (cust3) = +20")

	// Trailing 3m LTV over [2026-02-01, 2026-05-01): 0 net churn because cust2 & cust3 reactivated -> ltv is nil (0% trailing churn).
	ltvPlan, verr := ValidateAt(&Query{
		Measures: []string{"ltv"},
		Filters:  usd,
		Range:    &QueryRange{From: "2026-04-01", To: "2026-04-30"},
	}, now)
	require.Nil(t, verr)
	ltvRes, err := svc.Execute(ctx, ltvPlan)
	require.NoError(t, err)
	require.Len(t, ltvRes.Rows, 1)
	require.Nil(t, ltvRes.Rows[0][0], "within-3m reactivations must not produce bogus trailing churn / understated LTV")
}

func TestForecastExcludesPastDueRebillBoundsAndCancellationsItems(t *testing.T) {
	env := newParityEnv(t)
	ctx := env.mctx
	mid := env.mid.UUID()

	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	custA, custB := env.custA, env.custB
	subActive, itemActive := uuid.New(), uuid.New()
	subPastDue, itemPastDue := uuid.New(), uuid.New()
	subUnpaid := uuid.New()

	dueSoon := now.Add(10 * 24 * time.Hour)
	pastPeriodEnd := now.Add(-5 * 24 * time.Hour)
	autoAdvancedNextBill := now.Add(25 * 24 * time.Hour)

	err := env.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		nmiPSP := uuid.New()
		_, err := tx.Exec(ctx, `INSERT INTO billing.psps (merchant_id, id, key, rail, environment, account_id)
			VALUES ($1, $2, 'nmi-test', 'nmi', 'test', 'acct_nmi_fc')`, mid, nmiPSP)
		require.NoError(t, err)

		// Active sub ($20/mo, env.priceA=2000) due in 10d.
		_, err = tx.Exec(ctx, `INSERT INTO billing.subscriptions (
			merchant_id, id, customer_id, psp_id, product_id, price_id, status, rail, collection_policy, card_subscription,
			started_at, current_period_starts_at, current_period_ends_at, rail_subscription_id, provider_read_at, created_at, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,'active','nmi','nmi_schedule',true,$7,$8,$9,'sub_act',$10,$7,$7)`,
			mid, subActive, custA, nmiPSP, env.prodA, env.priceA, now.Add(-60*24*time.Hour), now.Add(-20*24*time.Hour), dueSoon, now)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO billing.subscription_items (
			merchant_id, id, subscription_id, customer_id, product_id, price_id, is_primary, quantity, created_at, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,true,NULL,$7,$7)`,
			mid, itemActive, subActive, custA, env.prodA, env.priceA, now.Add(-60*24*time.Hour))
		require.NoError(t, err)

		// Past-due sub ($35/mo, env.priceB=3500) whose current_period_ends_at already passed,
		// with an NMI provider_schedule whose next_billing_at auto-advanced into the future!
		_, err = tx.Exec(ctx, `INSERT INTO billing.subscriptions (
			merchant_id, id, customer_id, psp_id, product_id, price_id, status, rail, collection_policy, card_subscription,
			started_at, current_period_starts_at, current_period_ends_at, rail_subscription_id, provider_read_at, created_at, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,'past_due','nmi','nmi_schedule',true,$7,$8,$9,'sub_pd',$10,$7,$7)`,
			mid, subPastDue, custB, nmiPSP, env.prodA, env.priceB, now.Add(-60*24*time.Hour), now.Add(-35*24*time.Hour), pastPeriodEnd, now)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO billing.subscription_items (
			merchant_id, id, subscription_id, customer_id, product_id, price_id, is_primary, quantity, created_at, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,true,NULL,$7,$7)`,
			mid, itemPastDue, subPastDue, custB, env.prodA, env.priceB, now.Add(-60*24*time.Hour))
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO billing.provider_schedules (
			merchant_id, psp_id, rail, rail_subscription_id, status, amount, currency, next_billing_at, observed_at, observation_source, updated_at
		) VALUES ($1,$2,'nmi','sub_pd','active',2500,'USD',$3,$4,'roster',$4)`,
			mid, nmiPSP, autoAdvancedNextBill, now)
		require.NoError(t, err)

		// Unpaid / zero-MRR subscription with a cancel log row but NO level rows.
		endedUnpaid := now.Add(-2 * 24 * time.Hour)
		_, err = tx.Exec(ctx, `INSERT INTO billing.subscriptions (
			merchant_id, id, customer_id, psp_id, product_id, price_id, status, end_reason, rail, collection_policy, card_subscription,
			started_at, ended_at, canceled_at, created_at, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,'ended','user','stripe','engine',true,$7,$8,$8,$7,$7)`,
			mid, subUnpaid, custB, env.pspID, env.prodA, env.priceA, now.Add(-10*24*time.Hour), endedUnpaid)
		require.NoError(t, err)

		// MRR log: subActive & subPastDue have level rows; subActive has a future cancel; subUnpaid has cancel ONLY.
		_, err = tx.Exec(ctx, `INSERT INTO billing.mrr_log (
			merchant_id, subscription_id, subscription_item_id, customer_id, kind, occurred_at, change_id,
			currency, product_id, price_id, mrr_before, mrr, cause, imported, returned
		) VALUES
			($1,$2,$3,$4,'level',$8,$9,'USD',$10,$11,0,1000,'subscribed',false,false),
			($1,$5,$6,$7,'level',$8,$12,'USD',$10,$13,0,2500,'subscribed',false,false)`,
			mid, subActive, itemActive, custA, subPastDue, itemPastDue, custB,
			now.Add(-60*24*time.Hour), uuid.New(), env.prodA, env.priceA, uuid.New(), env.priceB)
		require.NoError(t, err)

		cancelDecided := now.Add(-2 * 24 * time.Hour)
		_, err = tx.Exec(ctx, `INSERT INTO billing.mrr_log (
			merchant_id, subscription_id, customer_id, kind, occurred_at, change_id, action, end_reason, decided_at, ends_at
		) VALUES
			($1,$2,$3,'cancel',$6,$7,'decided','user',$6,$8),
			($1,$4,$5,'cancel',$6,$9,'decided','user',$6,$6)`,
			mid, subActive, custA, subUnpaid, custB, cancelDecided, uuid.New(), dueSoon.Add(30*24*time.Hour), uuid.New())
		require.NoError(t, err)

		// Rebill cycles:
		// - Cycle 1 due 2026-06-10 12:00Z, approved 2026-06-10 12:01Z (before @to = 2026-06-15 00:00Z)
		// - Cycle 2 due 2026-06-14 23:55Z (< @to), approved 2026-06-15 00:05Z (> @to)
		due1 := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
		due2 := time.Date(2026, 6, 14, 23, 55, 0, 0, time.UTC)
		_, err = tx.Exec(ctx, `INSERT INTO billing.payment_attempts (
			merchant_id, id, subscription_id, customer_id, psp_id, rail, owner, kind, step, card_entry, source, observed_via,
			outcome, amount, currency, renewal_due_at, attempted_at
		) VALUES
			($1,$2,$3,$4,$5,'nmi','nmi_schedule','rebill','charge','saved','provider_schedule','pull','approved',1000,'USD',$6,$7),
			($1,$8,$3,$4,$5,'nmi','nmi_schedule','rebill','charge','saved','provider_schedule','pull','approved',1000,'USD',$9,$10)`,
			mid, uuid.Must(uuid.NewV7()), subActive, custA, nmiPSP,
			due1, due1.Add(time.Minute),
			uuid.Must(uuid.NewV7()), due2, due2.Add(10*time.Minute))
		require.NoError(t, err)

		_, err = tx.Exec(ctx, `INSERT INTO billing.psp_sync_state (merchant_id, psp_id, stale_since, read_at)
			VALUES ($1, $2, NULL, $4), ($1, $3, NULL, $4)`, mid, env.pspID, nmiPSP, now)
		require.NoError(t, err)
		return nil
	})
	require.NoError(t, err)

	_, err = mrrhistory.BackfillMerchant(ctx, env.db.DataPool(), mid)
	require.NoError(t, err)

	svc := NewService(env.db)
	usd := map[string][]string{"currency": {"USD"}}

	// 1. Forecast renewals_due must exclude past_due subPastDue ($35) and only count active subActive ($20).
	fcPlan, verr := ValidateAt(&Query{
		Measures: []string{"renewals_due"},
		Filters:  usd,
		Range:    &QueryRange{Next: "30d"},
	}, now)
	require.Nil(t, verr)
	fcRes, err := svc.Execute(ctx, fcPlan)
	require.NoError(t, err)
	require.Len(t, fcRes.Rows, 1)
	require.Equal(t, MoneyCell{Amount: 2000, Scale: 6}, fcRes.Rows[0][0], "past_due subscription must not inflate renewals_due")

	// 2. Payment health rebill_rate must NOT be lower than first_try_rebill_approval_rate when a cycle is paid after @to.
	rebillPlan, verr := ValidateAt(&Query{
		Measures: []string{"rebill_rate", "first_try_rebill_approval_rate"},
		Range:    &QueryRange{From: "2026-06-01", To: "2026-06-14"},
	}, now)
	require.Nil(t, verr)
	rebillRes, err := svc.Execute(ctx, rebillPlan)
	require.NoError(t, err)
	require.Len(t, rebillRes.Rows, 1)
	rebillRate := rebillRes.Rows[0][0].(float64)
	firstTry := rebillRes.Rows[0][1].(float64)
	require.InDelta(t, 1.0, firstTry, 1e-12)
	require.GreaterOrEqual(t, rebillRate, firstTry, "rebill_rate must never be lower than first_try_rebill_approval_rate")

	// 3. Cancellations must only count paying subscriptions (mrr_ep_items), excluding subUnpaid.
	cancelPlan, verr := ValidateAt(&Query{
		Measures: []string{"cancellations"},
		Range:    &QueryRange{Last: "30d"},
	}, now)
	require.Nil(t, verr)
	cancelCTE, err := svc.ExecuteCTE(ctx, cancelPlan)
	require.NoError(t, err)
	cancelL2, err := svc.Execute(ctx, cancelPlan)
	require.NoError(t, err)
	require.Equal(t, canonicalResult(t, cancelCTE), canonicalResult(t, cancelL2))
	require.Len(t, cancelL2.Rows, 1)
	require.Equal(t, int64(1), cancelL2.Rows[0][0], "unpaid no-MRR subscription cancel must be excluded")
}

func TestMembersReturningStateAccountUpdaterAndNoImportCliff(t *testing.T) {
	env := newParityEnv(t)
	ctx := env.mctx
	mid := env.mid.UUID()

	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	custReturning := env.custA
	custAutoUpdated := env.custB
	custExpiringImported := uuid.New()

	pmAutoUpdated := uuid.New()
	pmExpiringImported := uuid.New()
	subRetOld := uuid.New()
	subRetNew := uuid.New()
	subAuto := uuid.New()
	subExp := uuid.New()

	err := env.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		nmiPSP, vaultID := uuid.New(), uuid.New()
		_, err := tx.Exec(ctx, `INSERT INTO billing.psps (merchant_id, id, key, rail, environment, account_id)
			VALUES ($1, $2, 'nmi-mem', 'nmi', 'test', 'acct_nmi_mem')`, mid, nmiPSP)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO billing.card_vaults (merchant_id, id, psp_id, kind) VALUES ($1, $2, $3, 'nmi')`, mid, vaultID, nmiPSP)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `UPDATE billing.products SET entitlements = ARRAY['member'] WHERE merchant_id = $1 AND id = $2`, mid, env.prodA)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid, custExpiringImported)
		require.NoError(t, err)

		// Payment methods:
		// - pmAutoUpdated: card expired 2026-03 (expires_at 2026-04-01), but subscription billed cleanly in June!
		// - pmExpiringImported: card expires 2026-06 (expires_at 2026-07-01 <= renews 2026-07-05), created_at = TODAY (import date)!
		_, err = tx.Exec(ctx, `INSERT INTO billing.payment_methods (
			merchant_id, id, customer_id, psp_id, rail, custodian, card_vault_id, charge_via, status, card_brand, card_last4, card_exp_month, card_exp_year, created_at, updated_at
		) VALUES
			($1, $2, $3, $4, 'nmi', 'nmi', $5, 'pan_proxy', 'active', 'visa', '4242', 3, 2026, $6, $6),
			($1, $7, $8, $4, 'nmi', 'nmi', $5, 'pan_proxy', 'active', 'visa', '4242', 6, 2026, $9, $9)`,
			mid, pmAutoUpdated, custAutoUpdated, nmiPSP, vaultID, now.Add(-120*24*time.Hour),
			pmExpiringImported, custExpiringImported, now)
		require.NoError(t, err)

		// 1. Returning member: prior ended sub in Jan, new active sub started Jun 10 (first period).
		jan1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		feb1 := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
		jun10 := time.Date(2026, 6, 10, 0, 0, 0, 0, time.UTC)
		jul10 := time.Date(2026, 7, 10, 0, 0, 0, 0, time.UTC)
		_, err = tx.Exec(ctx, `INSERT INTO billing.subscriptions (
			merchant_id, id, customer_id, psp_id, product_id, price_id, status, end_reason, rail, collection_policy, card_subscription,
			started_at, ended_at, current_period_starts_at, current_period_ends_at, provider_read_at, created_at, updated_at
		) VALUES
			($1, $2, $3, $4, $5, $6, 'ended', 'user', 'stripe', 'engine', true, $7, $8, $7, $8, $9, $7, $8),
			($1, $10, $3, $4, $5, $6, 'active', NULL, 'stripe', 'engine', true, $11, NULL, $11, $12, $9, $11, $11)`,
			mid, subRetOld, custReturning, env.pspID, env.prodA, env.priceA, jan1, feb1, now, subRetNew, jun10, jul10)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO billing.product_access (
			merchant_id, id, customer_id, product_id, source_type, source_id, starts_at, ends_at, created_at, updated_at
		) VALUES
			($1, $2, $3, $4, 'subscription', $5, $6, $7, $6, $6),
			($1, $8, $3, $4, 'subscription', $9, $10, $11, $10, $10)`,
			mid, uuid.Must(uuid.NewV7()), custReturning, env.prodA, subRetOld.String(), jan1, feb1,
			uuid.Must(uuid.NewV7()), subRetNew.String(), jun10, jul10)
		require.NoError(t, err)

		// 2. Account-Updater member: started Jan 1, active period Jun 5..Jul 5 (>= card expiry 2026-04-01!).
		jun5 := time.Date(2026, 6, 5, 0, 0, 0, 0, time.UTC)
		jul5 := time.Date(2026, 7, 5, 0, 0, 0, 0, time.UTC)
		_, err = tx.Exec(ctx, `INSERT INTO billing.subscriptions (
			merchant_id, id, customer_id, psp_id, product_id, price_id, payment_method_id, status, rail, collection_policy, card_subscription,
			started_at, current_period_starts_at, current_period_ends_at, provider_read_at, created_at, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,'active','nmi','nmi_schedule',true,$8,$9,$10,$11,$8,$11)`,
			mid, subAuto, custAutoUpdated, nmiPSP, env.prodA, env.priceA, pmAutoUpdated, jan1, jun5, jul5, now)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO billing.product_access (
			merchant_id, id, customer_id, product_id, source_type, source_id, starts_at, ends_at, created_at, updated_at
		) VALUES ($1,$2,$3,$4,'subscription',$5,$6,$7,$6,$6)`,
			mid, uuid.Must(uuid.NewV7()), custAutoUpdated, env.prodA, subAuto.String(), jun5, jul5)
		require.NoError(t, err)

		// 3. Truly expiring-card member whose pm.created_at is TODAY (import date Jun 15), period Jun 5..Jul 5.
		_, err = tx.Exec(ctx, `INSERT INTO billing.subscriptions (
			merchant_id, id, customer_id, psp_id, product_id, price_id, payment_method_id, status, rail, collection_policy, card_subscription,
			started_at, current_period_starts_at, current_period_ends_at, provider_read_at, created_at, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,'active','nmi','nmi_schedule',true,$8,$9,$10,$11,$8,$11)`,
			mid, subExp, custExpiringImported, nmiPSP, env.prodA, env.priceA, pmExpiringImported, jan1, jun5, jul5, now)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO billing.product_access (
			merchant_id, id, customer_id, product_id, source_type, source_id, starts_at, ends_at, created_at, updated_at
		) VALUES ($1,$2,$3,$4,'subscription',$5,$6,$7,$6,$6)`,
			mid, uuid.Must(uuid.NewV7()), custExpiringImported, env.prodA, subExp.String(), jun5, jul5)
		require.NoError(t, err)

		_, err = tx.Exec(ctx, `INSERT INTO billing.psp_sync_state (merchant_id, psp_id, stale_since, read_at)
			VALUES ($1, $2, NULL, $4), ($1, $3, NULL, $4)`, mid, env.pspID, nmiPSP, now)
		require.NoError(t, err)
		return nil
	})
	require.NoError(t, err)

	env.db.SetMerchantConfig(stubForecastMerchantConfig{})
	svc := NewService(env.db)
	plan, verr := ValidateAt(&Query{
		Measures: []string{"members"},
		By:       []string{"time", "member_state"},
		Grain:    "day",
		Range:    &QueryRange{From: "2026-06-14", To: "2026-06-15"},
	}, now)
	require.Nil(t, verr)

	res, err := svc.Execute(ctx, plan)
	require.NoError(t, err)

	byDayState := map[string]map[string]int64{}
	for _, r := range res.Rows {
		day := r[0].(string)[:10]
		st := r[1].(string)
		n := r[2].(int64)
		if byDayState[day] == nil {
			byDayState[day] = map[string]int64{}
		}
		byDayState[day][st] = n
	}

	for _, day := range []string{"2026-06-14", "2026-06-15"} {
		require.Equal(t, int64(1), byDayState[day]["returning"], "%s: returning customer must be labeled 'returning', not 'new'", day)
		require.Equal(t, int64(0), byDayState[day]["new"], "%s: returning customer must not appear under 'new'", day)
		require.Equal(t, int64(1), byDayState[day]["stable"], "%s: Account-Updater post-expiry billing continuity must suppress at_risk -> stable", day)
		require.Equal(t, int64(1), byDayState[day]["at_risk"], "%s: imported expiring card must be at_risk on both Jun 14 and Jun 15 (no pm.created_at cliff)", day)
	}
}

func TestRestatePreservesReturnedFlagAcrossStartedAtPullback(t *testing.T) {
	env := newParityEnv(t)
	ctx := env.mctx
	mid := env.mid.UUID()

	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	subID, itemID := uuid.New(), uuid.New()
	origStart := time.Date(2026, 4, 10, 0, 0, 0, 0, time.UTC)
	pulledBackStart := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

	err := env.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		nmiPSP := uuid.New()
		_, err := tx.Exec(ctx, `INSERT INTO billing.psps (merchant_id, id, key, rail, environment, account_id)
			VALUES ($1, $2, 'nmi-rst', 'nmi', 'test', 'acct_nmi_rst')`, mid, nmiPSP)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO billing.subscriptions (
			merchant_id, id, customer_id, psp_id, product_id, price_id, status, rail, collection_policy, card_subscription,
			started_at, current_period_starts_at, current_period_ends_at, provider_read_at, created_at, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,'active','nmi','nmi_schedule',true,$7,$7,$8,$9,$7,$9)`,
			mid, subID, env.custA, nmiPSP, env.prodA, env.priceA, pulledBackStart, now.Add(15*24*time.Hour), now)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO billing.subscription_items (
			merchant_id, id, subscription_id, customer_id, product_id, price_id, is_primary, quantity, created_at, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,true,NULL,$7,$7)`,
			mid, itemID, subID, env.custA, env.prodA, env.priceA, pulledBackStart)
		require.NoError(t, err)
		// Prior imported level row recorded at origStart with returned = true.
		_, err = tx.Exec(ctx, `INSERT INTO billing.mrr_log (
			merchant_id, subscription_id, subscription_item_id, customer_id, kind, occurred_at, change_id,
			currency, product_id, price_id, mrr_before, mrr, cause, imported, returned
		) VALUES ($1,$2,$3,$4,'level',$5,$6,'USD',$7,$8,0,1000,'subscribed',true,true)`,
			mid, subID, itemID, env.custA, origStart, uuid.New(), env.prodA, env.priceA)
		require.NoError(t, err)

		q := gen.New(tx)
		return mrrhistory.Restate(ctx, q, mid, []uuid.UUID{subID}, now)
	})
	require.NoError(t, err)

	var gotAt time.Time
	var gotReturned bool
	err = env.db.DataPool().QueryRow(ctx, `SELECT occurred_at, returned FROM billing.mrr_log WHERE merchant_id = $1 AND subscription_id = $2 AND kind = 'level'`, mid, subID).Scan(&gotAt, &gotReturned)
	require.NoError(t, err)
	require.True(t, gotAt.Equal(pulledBackStart), "restate must pull occurred_at back to StartedAt")
	require.True(t, gotReturned, "restate must preserve returned=true across StartedAt pullback")
}

func TestMembersNewVsReturningMidnightAnchoredProductAccess(t *testing.T) {
	env := newParityEnv(t)
	ctx := env.mctx
	mid := env.mid.UUID()

	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	custNewMidnight := env.custA
	custReturning := env.custB
	custPriorGrant := uuid.New()

	subNew := uuid.New()
	subRetOld := uuid.New()
	subRetNew := uuid.New()
	subAfterGrant := uuid.New()

	dec5Midnight := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	dec5Afternoon := time.Date(2026, 12, 5, 14, 30, 0, 0, time.UTC)
	jan5Midnight := time.Date(2027, 1, 5, 0, 0, 0, 0, time.UTC)
	oct1 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	nov1 := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	nov15 := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)

	err := env.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		nmiPSP := uuid.New()
		_, err := tx.Exec(ctx, `INSERT INTO billing.psps (merchant_id, id, key, rail, environment, account_id)
			VALUES ($1, $2, 'nmi-mid', 'nmi', 'test', 'acct_nmi_mid')`, mid, nmiPSP)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `UPDATE billing.products SET entitlements = ARRAY['member'] WHERE merchant_id = $1 AND id = $2`, mid, env.prodA)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid, custPriorGrant)
		require.NoError(t, err)

		// 1. Brand-new single-subscription NMI customer: subscriptions.started_at has exact time-of-day (14:30Z),
		// while its own product_access.starts_at is anchored at UTC midnight (00:00Z). Must classify as "new".
		_, err = tx.Exec(ctx, `INSERT INTO billing.subscriptions (
			merchant_id, id, customer_id, psp_id, product_id, price_id, status, rail, collection_policy, card_subscription,
			started_at, current_period_starts_at, current_period_ends_at, provider_read_at, created_at, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,'active','nmi','nmi_schedule',true,$7,$8,$9,$10,$7,$10)`,
			mid, subNew, custNewMidnight, nmiPSP, env.prodA, env.priceA, dec5Afternoon, dec5Midnight, jan5Midnight, now)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO billing.product_access (
			merchant_id, id, customer_id, product_id, source_type, source_id, starts_at, ends_at, created_at, updated_at
		) VALUES ($1,$2,$3,$4,'subscription',$5,$6,$7,$6,$6)`,
			mid, uuid.Must(uuid.NewV7()), custNewMidnight, env.prodA, subNew.String(), dec5Midnight, jan5Midnight)
		require.NoError(t, err)

		// 2. Genuine returning customer: prior ended subscription in Oct..Nov, new active NMI sub on Dec 5.
		_, err = tx.Exec(ctx, `INSERT INTO billing.subscriptions (
			merchant_id, id, customer_id, psp_id, product_id, price_id, status, end_reason, rail, collection_policy, card_subscription,
			started_at, ended_at, current_period_starts_at, current_period_ends_at, provider_read_at, created_at, updated_at
		) VALUES
			($1,$2,$3,$4,$5,$6,'ended','user','nmi','nmi_schedule',true,$7,$8,$7,$8,$9,$7,$8),
			($1,$10,$3,$4,$5,$6,'active',NULL,'nmi','nmi_schedule',true,$11,NULL,$12,$13,$9,$11,$9)`,
			mid, subRetOld, custReturning, nmiPSP, env.prodA, env.priceA, oct1, nov1, now, subRetNew, dec5Afternoon, dec5Midnight, jan5Midnight)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO billing.product_access (
			merchant_id, id, customer_id, product_id, source_type, source_id, starts_at, ends_at, created_at, updated_at
		) VALUES
			($1,$2,$3,$4,'subscription',$5,$6,$7,$6,$6),
			($1,$8,$3,$4,'subscription',$9,$10,$11,$10,$10)`,
			mid, uuid.Must(uuid.NewV7()), custReturning, env.prodA, subRetOld.String(), oct1, nov1,
			uuid.Must(uuid.NewV7()), subRetNew.String(), dec5Midnight, jan5Midnight)
		require.NoError(t, err)

		// 3. Returning customer via prior non-subscription comp grant in Nov, followed by new NMI sub on Dec 5.
		_, err = tx.Exec(ctx, `INSERT INTO billing.product_access (
			merchant_id, id, customer_id, product_id, source_type, source_id, grant_reason, actor, starts_at, ends_at, created_at, updated_at
		) VALUES ($1,$2,$3,$4,'grant','comp-1','comp','staff:test',$5,$6,$5,$5)`,
			mid, uuid.Must(uuid.NewV7()), custPriorGrant, env.prodA, nov1, nov15)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO billing.subscriptions (
			merchant_id, id, customer_id, psp_id, product_id, price_id, status, rail, collection_policy, card_subscription,
			started_at, current_period_starts_at, current_period_ends_at, provider_read_at, created_at, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,'active','nmi','nmi_schedule',true,$7,$8,$9,$10,$7,$10)`,
			mid, subAfterGrant, custPriorGrant, nmiPSP, env.prodA, env.priceA, dec5Afternoon, dec5Midnight, jan5Midnight, now)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO billing.product_access (
			merchant_id, id, customer_id, product_id, source_type, source_id, starts_at, ends_at, created_at, updated_at
		) VALUES ($1,$2,$3,$4,'subscription',$5,$6,$7,$6,$6)`,
			mid, uuid.Must(uuid.NewV7()), custPriorGrant, env.prodA, subAfterGrant.String(), dec5Midnight, jan5Midnight)
		require.NoError(t, err)

		_, err = tx.Exec(ctx, `INSERT INTO billing.psp_sync_state (merchant_id, psp_id, stale_since, read_at)
			VALUES ($1, $2, NULL, $4), ($1, $3, NULL, $4)`, mid, env.pspID, nmiPSP, now)
		require.NoError(t, err)
		return nil
	})
	require.NoError(t, err)

	env.db.SetMerchantConfig(stubForecastMerchantConfig{})
	svc := NewService(env.db)

	plan, verr := ValidateAt(&Query{
		Measures: []string{"members"},
		By:       []string{"time", "member_state"},
		Grain:    "day",
		Range:    &QueryRange{From: "2026-12-05", To: "2026-12-06"},
	}, now)
	require.Nil(t, verr)

	res, err := svc.Execute(ctx, plan)
	require.NoError(t, err)

	byDayState := map[string]map[string]int64{}
	for _, r := range res.Rows {
		day := r[0].(string)[:10]
		st := r[1].(string)
		n := r[2].(int64)
		if byDayState[day] == nil {
			byDayState[day] = map[string]int64{}
		}
		byDayState[day][st] = n
	}

	for _, day := range []string{"2026-12-05", "2026-12-06"} {
		require.Equal(t, int64(1), byDayState[day]["new"], "%s: brand-new subscriber with midnight-anchored product_access must classify as 'new'", day)
		require.Equal(t, int64(2), byDayState[day]["returning"], "%s: prior-sub and prior-grant subscribers must classify as 'returning'", day)
		require.Equal(t, int64(0), byDayState[day]["stable"], "%s: first-period subscribers must not classify as 'stable'", day)
	}
}

// TestNewSalesBrandNewVsReturningAndDuplicateExclusionPG verifies that New Sales
// (subscriber_movements filtered to movement IN ('new', 'reactivation')) counts
// brand-new first-ever acquisitions separately from returning (reactivated after
// a gap) acquisitions and excludes active-overlap duplicate subscriptions.
func TestNewSalesBrandNewVsReturningAndDuplicateExclusionPG(t *testing.T) {
	now := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	env := newParityEnv(t)
	ctx := env.mctx
	mid := env.mid.UUID()

	oct1 := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	nov1 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	nov20 := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	dec1 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	dec5 := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)

	custNew := uuid.Must(uuid.NewV7())
	custReturning := uuid.Must(uuid.NewV7())
	custOverlapDup := uuid.Must(uuid.NewV7())

	err := env.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		for _, c := range []uuid.UUID{custNew, custReturning, custOverlapDup} {
			if _, err := tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid, c); err != nil {
				return err
			}
		}
		insertSubAndLevel := func(custID uuid.UUID, status string, startedAt time.Time, endedAt *time.Time, returned bool) {
			subID, itemID := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
			var er *string
			if status == "ended" {
				s := "user"
				er = &s
			}
			_, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
				merchant_id, id, customer_id, psp_id, product_id, price_id, status, end_reason, rail, collection_policy, card_subscription, rail_subscription_id, started_at, ended_at, created_at, updated_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,'stripe','provider',true,$9,$10,$11,$10,$10)`,
				mid, subID, custID, env.pspID, env.prodA, env.priceA, status, er, "sub_"+subID.String(), startedAt, endedAt)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO billing.subscription_items (
				merchant_id, id, subscription_id, customer_id, product_id, price_id, is_primary, quantity, created_at, updated_at
			) VALUES ($1,$2,$3,$4,$5,$6,true,1,$7,$7)`,
				mid, itemID, subID, custID, env.prodA, env.priceA, startedAt)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO billing.mrr_log (
				merchant_id, subscription_id, subscription_item_id, customer_id, kind, occurred_at, change_id,
				currency, product_id, price_id, mrr_before, mrr, cause, imported, returned
			) VALUES ($1,$2,$3,$4,'level',$5,$6,'USD',$7,$8,0,10000000,'subscribed',false,$9)`,
				mid, subID, itemID, custID, startedAt, uuid.New(), env.prodA, env.priceA, returned)
			require.NoError(t, err)
			if endedAt != nil {
				_, err = tx.Exec(ctx, `INSERT INTO billing.mrr_log (
					merchant_id, subscription_id, customer_id, kind, occurred_at, change_id,
					action, end_reason, decided_at, ends_at
				) VALUES ($1,$2,$3,'cancel',$4,$5,'decided','user',$4,$4)`,
					mid, subID, custID, *endedAt, uuid.New())
				require.NoError(t, err)
			}
		}

		// 1. Brand-new customer starts first subscription on Dec 1.
		insertSubAndLevel(custNew, "active", dec1, nil, false)

		// 2. Returning customer had a prior ended subscription Oct 1..Nov 1, then reactivated on Dec 5 after a gap.
		insertSubAndLevel(custReturning, "ended", oct1, &nov1, false)
		insertSubAndLevel(custReturning, "active", dec5, nil, true)

		// 3. Existing active customer (started Oct 1) adds an overlapping duplicate subscription on Dec 5:
		// classified as expansion (logo_delta=0), NOT brand new and NOT returning.
		insertSubAndLevel(custOverlapDup, "active", oct1, nil, false)
		insertSubAndLevel(custOverlapDup, "active", dec5, nil, false)

		_, err := tx.Exec(ctx, `INSERT INTO billing.psp_sync_state (merchant_id, psp_id, stale_since, read_at) VALUES ($1, $2, NULL, $3)`,
			mid, env.pspID, now)
		return err
	})
	require.NoError(t, err)

	_, err = mrrhistory.BackfillMerchant(ctx, env.db.DataPool(), mid)
	require.NoError(t, err)
	require.NoError(t, mrrhistory.AdvanceCheckpoints(ctx, env.db.DataPool(), mid))

	env.db.SetMerchantConfig(stubForecastMerchantConfig{})
	svc := NewService(env.db)

	// Headline total over Nov 20..Dec 13: 1 brand new + 1 returning = 2 (active-overlap duplicate excluded).
	totalPlan, verr := ValidateAt(&Query{
		Measures: []string{"subscriber_movements"},
		Filters:  map[string][]string{"movement": {"new", "reactivation"}},
		Range:    &QueryRange{From: nov20.Format("2006-01-02"), To: now.Format("2006-01-02")},
	}, now)
	require.Nil(t, verr)
	totalRes, err := svc.Execute(ctx, totalPlan)
	require.NoError(t, err)
	require.Len(t, totalRes.Rows, 1)
	require.Equal(t, int64(2), totalRes.Rows[0][0])

	// Brand-new vs returning split.
	splitPlan, verr := ValidateAt(&Query{
		Measures: []string{"subscriber_movements"},
		By:       []string{"movement"},
		Filters:  map[string][]string{"movement": {"new", "reactivation"}},
		Range:    &QueryRange{From: nov20.Format("2006-01-02"), To: now.Format("2006-01-02")},
	}, now)
	require.Nil(t, verr)
	splitRes, err := svc.Execute(ctx, splitPlan)
	require.NoError(t, err)

	byKind := map[string]int64{}
	for _, r := range splitRes.Rows {
		byKind[r[0].(string)] = r[1].(int64)
	}
	require.Equal(t, int64(1), byKind["new"], "brand-new customer must count as new")
	require.Equal(t, int64(1), byKind["reactivation"], "returning customer after gap must count as reactivation")
	require.Zero(t, byKind["expansion"], "active-overlap duplicate must not appear in new sales")
}
