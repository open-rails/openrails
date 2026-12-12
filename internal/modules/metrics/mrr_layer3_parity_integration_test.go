//go:build integration

package metrics

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
)

func canonicalResult(t *testing.T, res *Result) string {
	t.Helper()
	// Normalize Result to canonical JSON ignoring freshness timestamps if any.
	type snap struct {
		Timezone    string   `json:"timezone"`
		Grain       string   `json:"grain"`
		Columns     []Column `json:"columns"`
		Rows        [][]any  `json:"rows"`
		CompareRows [][]any  `json:"compare_rows"`
		Truncated   bool     `json:"truncated"`
	}
	b, err := json.Marshal(snap{
		Timezone:    res.Timezone,
		Grain:       res.Grain,
		Columns:     res.Columns,
		Rows:        res.Rows,
		CompareRows: res.CompareRows,
		Truncated:   res.Truncated,
	})
	require.NoError(t, err)
	return string(b)
}

func TestMRRLayer3AndLayer2MetricsParity(t *testing.T) {
	env := newParityEnv(t)
	ctx := env.mctx
	mid := env.mid.UUID()

	pspB := uuid.New()
	custC := uuid.New()
	custD := uuid.New()
	priceB2 := uuid.New()

	err := env.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO billing.psps (merchant_id, id, key, rail, environment, account_id)
			VALUES ($1, $2, 'nmi-main', 'nmi', 'test', 'acct_nmi')`, mid, pspB)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2), ($1, $3)`, mid, custC, custD)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `UPDATE billing.products SET tier_group = 'core' WHERE merchant_id = $1 AND id = $2`, mid, env.prodA)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO billing.prices (merchant_id, id, product_id, key, public_id, kind, amount, currency, billing_interval_months, archived, revision, edits)
			VALUES ($1, $2, $3, 'p-b2', 'prod-b:p-b2', 'fixed', 1200, 'USD', 1, false, 1, 0)`,
			mid, priceB2, env.prodB)
		require.NoError(t, err)
		return nil
	})
	require.NoError(t, err)

	addSub := func(custID, pspID, prodID, priceID uuid.UUID, status string, rail string, startedAt time.Time) (uuid.UUID, uuid.UUID) {
		subID := uuid.New()
		itemID := uuid.New()
		var er *string
		var endedAt *time.Time
		if status == "canceled" || status == "ended" {
			status = "ended"
			s := "user"
			er = &s
			ea := startedAt.Add(time.Hour)
			endedAt = &ea
		}
		err := env.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
				merchant_id, id, customer_id, psp_id, product_id, price_id, status, end_reason, rail, collection_policy, card_subscription, started_at, ended_at, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'engine', true, $10, $11, $10, $10)`,
				mid, subID, custID, pspID, prodID, priceID, status, er, rail, startedAt, endedAt)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO billing.subscription_items (
				merchant_id, id, subscription_id, customer_id, product_id, price_id, is_primary, quantity, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, true, 1, $7, $7)`,
				mid, itemID, subID, custID, prodID, priceID, startedAt)
			require.NoError(t, err)
			return nil
		})
		require.NoError(t, err)
		return subID, itemID
	}

	// Dates spanning DST transitions in America/New_York (March 8, 2026 & Nov 1, 2026) and multi-year history!
	t2025Nov := time.Date(2025, 11, 2, 5, 30, 0, 0, time.UTC) // right around US fall-back DST
	t2026Jan := time.Date(2026, 1, 10, 15, 0, 0, 0, time.UTC)
	t2026Feb := time.Date(2026, 2, 15, 10, 0, 0, 0, time.UTC)
	t2026MarDST := time.Date(2026, 3, 8, 7, 15, 0, 0, time.UTC) // right after US spring-forward DST
	t2026Apr := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)
	t2026May := time.Date(2026, 5, 15, 14, 10, 0, 0, time.UTC)
	asOf := time.Date(2026, 5, 15, 14, 23, 17, 0, time.UTC)              // mid-hour AsOf!
	tSameHourAfterAsOf := time.Date(2026, 5, 15, 14, 45, 0, 0, time.UTC) // same UTC hour as AsOf, AFTER AsOf!
	t2026JunFuture := time.Date(2026, 6, 20, 0, 0, 0, 0, time.UTC)

	subA1, itemA1 := addSub(env.custA, env.pspID, env.prodA, env.priceA, "active", "stripe", t2025Nov)
	subA2, itemA2 := addSub(env.custA, env.pspID, env.prodB, env.priceC, "active", "stripe", t2026Jan) // EUR
	subB1, itemB1 := addSub(env.custB, pspB, env.prodA, env.priceB, "active", "nmi", t2026Jan)
	subC1, itemC1 := addSub(custC, env.pspID, env.prodB, priceB2, "active", "stripe", t2026Feb)
	subD1, itemD1 := addSub(custD, env.pspID, env.prodA, env.priceA, "active", "stripe", t2026MarDST)
	subDold, _ := addSub(custD, env.pspID, env.prodA, env.priceA, "canceled", "stripe", time.Date(2021, 4, 1, 0, 0, 0, 0, time.UTC))

	insertLog := func(tx pgx.Tx, subID uuid.UUID, itemID *uuid.UUID, custID uuid.UUID, kind string, at time.Time, changeID uuid.UUID,
		currency *string, prodID, priceID *uuid.UUID, before, after *int64, cause *string, imported, returned *bool,
		action, endReason *string, decidedAt, endsAt *time.Time, riskReason *string) {
		_, err := tx.Exec(ctx, `INSERT INTO billing.mrr_log (
			merchant_id, subscription_id, subscription_item_id, customer_id, kind, occurred_at, change_id,
			currency, product_id, price_id, mrr_before, mrr, cause, imported, returned,
			action, end_reason, decided_at, ends_at, risk_reason
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20)`,
			mid, subID, itemID, custID, kind, at, changeID,
			currency, prodID, priceID, before, after, cause, imported, returned,
			action, endReason, decidedAt, endsAt, riskReason)
		require.NoError(t, err)
	}
	usd, eur := "USD", "EUR"
	bFalse := false
	i64 := func(v int64) *int64 { return &v }
	str := func(s string) *string { return &s }
	ts := func(t time.Time) *time.Time { return &t }

	err = env.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		// custA: starts USD $20 Nov 2025, expands to $35 Feb 2026, adds EUR €15 Jan 2026, contracts USD to $25 Apr 2026
		insertLog(tx, subA1, &itemA1, env.custA, "level", t2025Nov, uuid.New(), &usd, &env.prodA, &env.priceA, i64(0), i64(2000), str("subscribed"), &bFalse, &bFalse, nil, nil, nil, nil, nil)
		insertLog(tx, subA2, &itemA2, env.custA, "level", t2026Jan, uuid.New(), &eur, &env.prodB, &env.priceC, i64(0), i64(1500), str("subscribed"), &bFalse, &bFalse, nil, nil, nil, nil, nil)
		insertLog(tx, subA1, &itemA1, env.custA, "level", t2026Feb, uuid.New(), &usd, &env.prodA, &env.priceB, i64(2000), i64(3500), str("price_change"), &bFalse, &bFalse, nil, nil, nil, nil, nil)
		insertLog(tx, subA1, &itemA1, env.custA, "level", t2026Apr, uuid.New(), &usd, &env.prodA, &env.priceA, i64(3500), i64(2500), str("price_change"), &bFalse, &bFalse, nil, nil, nil, nil, nil)

		// custB: starts USD $35 on pspB Jan 2026, involuntary churn Mar 8 DST, reactivates May 15 14:10 (BEFORE mid-hour AsOf!)
		insertLog(tx, subB1, &itemB1, env.custB, "level", t2026Jan, uuid.New(), &usd, &env.prodA, &env.priceB, i64(0), i64(3500), str("subscribed"), &bFalse, &bFalse, nil, nil, nil, nil, nil)
		insertLog(tx, subB1, nil, env.custB, "cancel", t2026MarDST, uuid.New(), nil, nil, nil, nil, nil, nil, nil, nil, str("decided"), str("dunning_exhausted"), ts(t2026MarDST), ts(t2026MarDST), nil)
		insertLog(tx, subB1, nil, env.custB, "cancel", t2026May, uuid.New(), nil, nil, nil, nil, nil, nil, nil, nil, str("reversed"), nil, nil, nil, nil)

		// custC: starts USD $12 on prodB Feb 2026, CAPE decided May 10 ending May 15 14:45 (SAME UTC HOUR as AsOf, AFTER AsOf!)
		insertLog(tx, subC1, &itemC1, custC, "level", t2026Feb, uuid.New(), &usd, &env.prodB, &priceB2, i64(0), i64(1200), str("subscribed"), &bFalse, &bFalse, nil, nil, nil, nil, nil)
		cDec := time.Date(2026, 5, 10, 0, 0, 0, 0, time.UTC)
		insertLog(tx, subC1, nil, custC, "cancel", cDec, uuid.New(), nil, nil, nil, nil, nil, nil, nil, nil, str("decided"), str("user"), ts(cDec), ts(tSameHourAfterAsOf), nil)

		// custD: starts USD $20 Mar 8 DST, CAPE decided May 1 ending Jun 20 (future month!)
		insertLog(tx, subD1, &itemD1, custD, "level", t2026MarDST, uuid.New(), &usd, &env.prodA, &env.priceA, i64(0), i64(2000), str("subscribed"), &bFalse, &bFalse, nil, nil, nil, nil, nil)
		dDec := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
		insertLog(tx, subD1, nil, custD, "cancel", dDec, uuid.New(), nil, nil, nil, nil, nil, nil, nil, nil, str("decided"), str("user"), ts(dDec), ts(t2026JunFuture), nil)
		return nil
	})
	require.NoError(t, err)

	svc := NewService(env.db)
	nyZone, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)

	checkParity := func(t *testing.T, label string, q *Query, now time.Time, zone *time.Location) {
		t.Helper()
		plan, verr := ValidateIn(q, now, zone)
		require.Nil(t, verr, "%s: validation failed: %+v", label, verr)
		oracle, err := svc.ExecuteCTE(ctx, plan)
		require.NoError(t, err, "%s: ExecuteCTE failed", label)
		got, err := svc.Execute(ctx, plan)
		require.NoError(t, err, "%s: Execute failed", label)
		require.Equal(t, canonicalResult(t, oracle), canonicalResult(t, got), "%s: Layer-3/Layer-2 mismatch vs CTE oracle", label)
	}

	// 1. Before backfill: unbackfilled merchant must fall back cleanly and match oracle!
	checkParity(t, "unbackfilled_mrr", &Query{
		Measures: []string{"mrr", "subscribers"},
		By:       []string{"time", "currency"},
		Grain:    "month",
		Range:    &QueryRange{From: "2025-11-01", To: "2026-06-01"},
	}, asOf, time.UTC)

	// 2. Backfill merchant into Layer-2 & Layer-3!
	n, err := mrrhistory.BackfillMerchant(ctx, env.db.DataPool(), mid)
	require.NoError(t, err)
	require.Equal(t, 4, n)

	// Verify IsProjectedSnapshotConsistent is true at asOf and false at historical asOf < max_log_occurred_at!
	err = env.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		okNow, err := mrrhistory.IsProjectedSnapshotConsistent(ctx, tx, mid, asOf)
		require.NoError(t, err)
		require.True(t, okNow)
		okPast, err := mrrhistory.IsProjectedSnapshotConsistent(ctx, tx, mid, t2026Feb)
		require.NoError(t, err)
		require.False(t, okPast, "historical asOf < max_log_occurred_at must fall back cleanly")
		return nil
	})
	require.NoError(t, err)

	prodAStr := billing.ProductID(env.prodA).String()
	prodBStr := billing.ProductID(env.prodB).String()
	pspAStr := billing.PSPID(env.pspID).String()

	queries := []struct {
		name string
		q    *Query
		zone *time.Location
		now  time.Time
	}{
		// UTC snapshots including mid-hour AsOf & same-hour future CAPE end!
		{"mrr_utc_monthly_by_currency", &Query{Measures: []string{"mrr", "subscribers", "arpa"}, By: []string{"time", "currency"}, Grain: "month", Range: &QueryRange{From: "2025-11-01", To: "2026-06-01"}}, time.UTC, asOf},
		{"mrr_utc_daily_across_asof_hour", &Query{Measures: []string{"mrr", "subscribers"}, By: []string{"time", "currency"}, Grain: "day", Range: &QueryRange{From: "2026-05-10", To: "2026-05-20"}}, time.UTC, asOf},
		{"mrr_utc_subscribers_cross_currency", &Query{Measures: []string{"subscribers"}, By: []string{"time"}, Grain: "month", Range: &QueryRange{From: "2025-11-01", To: "2026-06-01"}}, time.UTC, asOf},
		{"mrr_utc_by_product_id", &Query{Measures: []string{"mrr", "subscribers"}, By: []string{"time", "currency", "product_id"}, Grain: "month", Range: &QueryRange{From: "2025-11-01", To: "2026-05-01"}}, time.UTC, asOf},
		{"mrr_utc_single_product_filter", &Query{Measures: []string{"mrr", "subscribers"}, By: []string{"time", "currency"}, Filters: map[string][]string{"product_id": {prodAStr}}, Grain: "month", Range: &QueryRange{From: "2025-11-01", To: "2026-05-01"}}, time.UTC, asOf},
		{"mrr_utc_multi_product_filter_layer2", &Query{Measures: []string{"mrr", "subscribers"}, By: []string{"time", "currency"}, Filters: map[string][]string{"product_id": {prodAStr, prodBStr}}, Grain: "month", Range: &QueryRange{From: "2025-11-01", To: "2026-06-01"}}, time.UTC, asOf},
		{"mrr_utc_by_product_group_layer2", &Query{Measures: []string{"mrr", "subscribers"}, By: []string{"time", "currency", "product_group"}, Grain: "month", Range: &QueryRange{From: "2025-11-01", To: "2026-06-01"}}, time.UTC, asOf},
		{"mrr_utc_after_same_hour_cape_end", &Query{Measures: []string{"mrr", "subscribers"}, By: []string{"time", "currency"}, Grain: "hour", Range: &QueryRange{From: "2026-05-15", To: "2026-05-16"}}, time.UTC, time.Date(2026, 5, 16, 0, 0, 0, 0, time.UTC)},

		// Flows (net_new_mrr, mrr_movements, subscriber_movements, gained, lost, net_change)
		{"flows_utc_monthly", &Query{Measures: []string{"net_new_mrr", "mrr_movements", "subscribers_gained", "subscribers_lost", "subscriber_net_change"}, By: []string{"time", "currency"}, Grain: "month", Range: &QueryRange{From: "2025-11-01", To: "2026-06-01"}}, time.UTC, asOf},
		{"flows_utc_by_movement", &Query{Measures: []string{"mrr_movements", "subscriber_movements"}, By: []string{"time", "currency", "movement"}, Grain: "month", Range: &QueryRange{From: "2025-11-01", To: "2026-06-01"}}, time.UTC, asOf},
		{"flows_utc_by_churn_type_layer2", &Query{Measures: []string{"subscribers_lost"}, By: []string{"time", "currency", "churn_type"}, Grain: "month", Range: &QueryRange{From: "2025-11-01", To: "2026-06-01"}}, time.UTC, asOf},
		{"flows_utc_by_product_completed", &Query{Measures: []string{"net_new_mrr", "mrr_movements", "subscribers_gained"}, By: []string{"time", "currency", "product_id"}, Grain: "month", Range: &QueryRange{From: "2025-11-01", To: "2026-05-01"}}, time.UTC, asOf},

		// NRR / GRR / Subscriber Churn Rate (completed UTC months -> Layer-3 mrr_retention_monthly; including May -> Layer-2)
		{"nrr_grr_churn_utc_completed_months", &Query{Measures: []string{"nrr", "grr", "subscriber_churn_rate"}, By: []string{"time", "currency"}, Grain: "month", Range: &QueryRange{From: "2025-12-01", To: "2026-05-01"}}, time.UTC, asOf},
		{"nrr_grr_churn_utc_including_current", &Query{Measures: []string{"nrr", "grr", "subscriber_churn_rate"}, By: []string{"time", "currency"}, Grain: "month", Range: &QueryRange{From: "2025-12-01", To: "2026-06-01"}}, time.UTC, asOf},
		{"churn_by_churn_type_completed", &Query{Measures: []string{"subscriber_churn_rate"}, By: []string{"time", "currency", "churn_type"}, Grain: "month", Range: &QueryRange{From: "2025-12-01", To: "2026-05-01"}}, time.UTC, asOf},
		{"churn_by_psp_layer2", &Query{Measures: []string{"subscriber_churn_rate"}, By: []string{"time", "currency", "psp"}, Filters: map[string][]string{"psp": {pspAStr}}, Grain: "month", Range: &QueryRange{From: "2025-12-01", To: "2026-05-01"}}, time.UTC, asOf},
		{"nrr_by_product_completed", &Query{Measures: []string{"nrr", "grr"}, By: []string{"time", "currency", "product_id"}, Grain: "month", Range: &QueryRange{From: "2025-12-01", To: "2026-05-01"}}, time.UTC, asOf},

		// Cohort Retention (UTC Layer-3 completed + partial May, by product_id, and America/New_York Layer-2)
		{"cohort_utc_both_bases", &Query{Measures: []string{"cohort_retention"}, By: []string{"currency", "cohort", "months_since_start", "basis"}, Range: &QueryRange{From: "2025-11-01", To: "2026-06-01"}}, time.UTC, asOf},
		{"cohort_utc_completed_only", &Query{Measures: []string{"cohort_retention"}, By: []string{"currency", "cohort", "months_since_start", "basis"}, Range: &QueryRange{From: "2025-11-01", To: "2026-05-01"}}, time.UTC, asOf},
		{"cohort_utc_by_product_completed", &Query{Measures: []string{"cohort_retention"}, By: []string{"currency", "product_id", "cohort", "months_since_start", "basis"}, Range: &QueryRange{From: "2025-11-01", To: "2026-05-01"}}, time.UTC, asOf},

		// Other Layer-2 served families: cancellations, net_expansion_mrr, ltv, compare!
		{"cancellations_layer2", &Query{Measures: []string{"cancellations"}, By: []string{"time", "end_reason", "reversed"}, Grain: "month", Range: &QueryRange{From: "2026-01-01", To: "2026-06-01"}}, time.UTC, asOf},
		{"net_expansion_layer2", &Query{Measures: []string{"net_expansion_mrr"}, By: []string{"time", "currency", "movement"}, Grain: "month", Range: &QueryRange{From: "2026-01-01", To: "2026-06-01"}}, time.UTC, asOf},
		{"ltv_layer2", &Query{Measures: []string{"ltv"}, By: []string{"time", "currency"}, Grain: "month", Range: &QueryRange{From: "2026-02-01", To: "2026-06-01"}}, time.UTC, asOf},
		{"mrr_compare_previous_period", &Query{Measures: []string{"mrr", "net_new_mrr"}, By: []string{"currency"}, Compare: "previous_period", Range: &QueryRange{From: "2026-03-01", To: "2026-05-01"}}, time.UTC, asOf},

		// Non-UTC timezone: America/New_York across BOTH DST transitions (Nov 2025 & Mar 2026)!
		{"mrr_ny_across_dst", &Query{Measures: []string{"mrr", "subscribers"}, By: []string{"time", "currency"}, Grain: "day", Range: &QueryRange{From: "2026-03-05", To: "2026-03-12"}}, nyZone, asOf},
		{"flows_ny_across_dst_by_movement", &Query{Measures: []string{"mrr_movements", "subscriber_movements"}, By: []string{"time", "currency", "movement"}, Grain: "day", Range: &QueryRange{From: "2026-03-05", To: "2026-03-12"}}, nyZone, asOf},
		{"flows_ny_across_dst_totals", &Query{Measures: []string{"net_new_mrr", "subscribers_gained", "subscribers_lost"}, By: []string{"time", "currency"}, Grain: "day", Range: &QueryRange{From: "2026-03-05", To: "2026-03-12"}}, nyZone, asOf},
		{"nrr_ny_monthly", &Query{Measures: []string{"nrr", "grr", "subscriber_churn_rate"}, By: []string{"time", "currency"}, Grain: "month", Range: &QueryRange{From: "2025-11-01", To: "2026-06-01"}}, nyZone, asOf},
		{"cohort_ny", &Query{Measures: []string{"cohort_retention"}, By: []string{"currency", "cohort", "months_since_start", "basis"}, Range: &QueryRange{From: "2025-11-01", To: "2026-06-01"}}, nyZone, asOf},

		// Historical asOf < max_log_occurred_at (must fall back cleanly and match oracle!)
		{"historical_asof_fallback", &Query{Measures: []string{"mrr", "subscribers", "net_new_mrr"}, By: []string{"time", "currency"}, Grain: "month", Range: &QueryRange{From: "2025-11-01", To: "2026-05-01"}}, time.UTC, t2026Apr},

		// Sentinel uuid.Nil, empty-string, and unmatched filter guards (HIGH-2)
		{"mrr_filter_psp_empty_string", &Query{Measures: []string{"subscriber_churn_rate"}, By: []string{"time", "currency"}, Filters: map[string][]string{"psp": {""}}, Grain: "month", Range: &QueryRange{From: "2025-12-01", To: "2026-05-01"}}, time.UTC, asOf},
		{"mrr_filter_psp_nil_sentinel", &Query{Measures: []string{"subscriber_churn_rate"}, By: []string{"time", "currency"}, Filters: map[string][]string{"psp": {"psp_00000000-0000-0000-0000-000000000000"}}, Grain: "month", Range: &QueryRange{From: "2025-12-01", To: "2026-05-01"}}, time.UTC, asOf},
		{"mrr_filter_product_unmatched", &Query{Measures: []string{"mrr", "subscribers"}, By: []string{"time", "currency"}, Filters: map[string][]string{"product_id": {billing.ProductID(uuid.New()).String()}}, Grain: "month", Range: &QueryRange{From: "2025-11-01", To: "2026-05-01"}}, time.UTC, asOf},
		{"flows_filter_product_unmatched", &Query{Measures: []string{"net_new_mrr", "mrr_movements"}, By: []string{"time", "currency"}, Filters: map[string][]string{"product_id": {billing.ProductID(uuid.New()).String()}}, Grain: "month", Range: &QueryRange{From: "2025-11-01", To: "2026-05-01"}}, time.UTC, asOf},

		// Multi-value churn_type filter WITHOUT By: ["churn_type"] (HIGH-3)
		{"churn_multi_type_filter_no_dim", &Query{Measures: []string{"subscriber_churn_rate"}, By: []string{"time", "currency"}, Filters: map[string][]string{"churn_type": {"voluntary", "involuntary"}}, Grain: "month", Range: &QueryRange{From: "2025-12-01", To: "2026-05-01"}}, time.UTC, asOf},
		{"churn_single_type_filter_no_dim", &Query{Measures: []string{"subscriber_churn_rate"}, By: []string{"time", "currency"}, Filters: map[string][]string{"churn_type": {"involuntary"}}, Grain: "month", Range: &QueryRange{From: "2025-12-01", To: "2026-05-01"}}, time.UTC, asOf},

		// Mid-month cohort_retention cut (MEDIUM-1 / cohort freshness bookThrough cut)
		{"cohort_mid_month_cut", &Query{Measures: []string{"cohort_retention"}, By: []string{"currency", "cohort", "months_since_start", "basis"}, Range: &QueryRange{From: "2025-11-01", To: "2026-04-17"}}, time.UTC, asOf},

		// Tenant-scoped WithLayer2 on unconfirmed_mrr (HIGH-4)
		{"unconfirmed_mrr_layer2", &Query{Measures: []string{"unconfirmed_mrr"}, By: []string{"time", "currency"}, Grain: "month", Range: &QueryRange{From: "2025-11-01", To: "2026-05-01"}}, time.UTC, asOf},
	}

	for _, tc := range queries {
		t.Run(tc.name, func(t *testing.T) {
			checkParity(t, tc.name, tc.q, tc.now, tc.zone)
		})
	}

	// 2b. Batch execution parity (exercises runMRRGroup Layer-3 + Layer-2 shared session!).
	batchQueries := []billing.MetricsBatchQuery{
		{ID: "q_mrr", Query: Query{Measures: []string{"mrr", "subscribers"}, By: []string{"time", "currency"}, Grain: "month", Range: &QueryRange{From: "2025-11-01", To: "2026-06-01"}}},
		{ID: "q_flows", Query: Query{Measures: []string{"mrr_movements", "subscriber_movements"}, By: []string{"time", "currency", "movement"}, Grain: "month", Range: &QueryRange{From: "2025-11-01", To: "2026-06-01"}}},
		{ID: "q_nrr", Query: Query{Measures: []string{"nrr", "grr", "subscriber_churn_rate"}, By: []string{"time", "currency"}, Grain: "month", Range: &QueryRange{From: "2025-12-01", To: "2026-05-01"}}},
		{ID: "q_cohort", Query: Query{Measures: []string{"cohort_retention"}, By: []string{"currency", "cohort", "months_since_start", "basis"}, Range: &QueryRange{From: "2025-11-01", To: "2026-06-01"}}},
		{ID: "q_cancels", Query: Query{Measures: []string{"cancellations"}, By: []string{"time", "end_reason"}, Grain: "month", Range: &QueryRange{From: "2026-01-01", To: "2026-06-01"}}},
	}
	batchRes := map[string]*Result{}
	err = svc.Batch(ctx, asOf, nil, batchQueries, func(*Plan) error { return nil }, func(Page) {}, func(a BatchAnswer) {
		require.NoError(t, a.Err, "batch %s", a.ID)
		require.Nil(t, a.Invalid, "batch %s", a.ID)
		batchRes[a.ID] = a.Result
	})
	require.NoError(t, err)
	for _, bq := range batchQueries {
		plan, verr := ValidateIn(&bq.Query, asOf, time.UTC)
		require.Nil(t, verr)
		oracle, err := svc.ExecuteCTE(ctx, plan)
		require.NoError(t, err)
		require.Equal(t, canonicalResult(t, oracle), canonicalResult(t, batchRes[bq.ID]), "batch %s mismatch vs CTE oracle", bq.ID)
	}

	// 3. Out-of-order 2021 Restate for custD: flips Mar 2026 'new' -> 'reactivation', shifts cohort 2026-03 -> 2021-04!
	// Because Restate enqueues custD into mrr_recompute_queue (< 50 dirty customers), the very next
	// svc.Execute call drains custD INLINE via CatchUpIfSmall and immediately matches the CTE oracle!
	t2021Sep := time.Date(2021, 9, 1, 0, 0, 0, 0, time.UTC)
	err = env.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE billing.subscriptions SET ended_at = $3, canceled_at = $3, end_reason = 'user', updated_at = $3 WHERE merchant_id = $1 AND id = $2`,
			mid, subDold, t2021Sep)
		require.NoError(t, err)
		insertLog(tx, subDold, nil, custD, "cancel", t2021Sep, uuid.New(), nil, nil, nil, nil, nil, nil, nil, nil, str("decided"), str("user"), ts(t2021Sep), ts(t2021Sep), nil)
		return mrrhistory.Restate(ctx, gen.New(tx), mid, []uuid.UUID{subDold}, asOf)
	})
	require.NoError(t, err)

	// Without calling DrainQueue manually — inline CatchUpIfSmall must drain custD and match oracle!
	checkParity(t, "post_2021_restate_inline_catchup_cohort", &Query{
		Measures: []string{"cohort_retention"},
		By:       []string{"currency", "cohort", "months_since_start", "basis"},
		Range:    &QueryRange{From: "2021-01-01", To: "2026-06-01"},
	}, asOf, time.UTC)
	checkParity(t, "post_2021_restate_inline_catchup_flows", &Query{
		Measures: []string{"mrr_movements", "subscriber_movements"},
		By:       []string{"time", "currency", "movement"},
		Grain:    "month",
		Range:    &QueryRange{From: "2026-01-01", To: "2026-06-01"},
	}, asOf, time.UTC)
	checkParity(t, "post_2021_restate_inline_catchup_mrr", &Query{
		Measures: []string{"mrr", "subscribers"},
		By:       []string{"time", "currency"},
		Grain:    "month",
		Range:    &QueryRange{From: "2021-01-01", To: "2026-06-01"},
	}, asOf, time.UTC)
}

func TestMRRLayer3PerformanceAndBuffers(t *testing.T) {
	env := newParityEnv(t)
	ctx := env.mctx
	mid := env.mid.UUID()

	// Seed 400 customers with ~2,400 mrr_log rows across 2022–2026 so EXPLAIN (ANALYZE, BUFFERS)
	// clearly compares the 20-CTE replay against the Layer-3 rollup read.
	const numCustomers = 400
	baseStart := time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC)
	asOf := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	err := env.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		for i := 0; i < numCustomers; i++ {
			cid := uuid.New()
			subID := uuid.New()
			itemID := uuid.New()
			startAt := baseStart.AddDate(0, i%48, (i%25)+1)
			_, err := tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid, cid)
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `INSERT INTO billing.subscriptions (
				merchant_id, id, customer_id, psp_id, product_id, price_id, status, rail, collection_policy, card_subscription, started_at, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, 'active', 'stripe', 'engine', true, $7, $7, $7)`,
				mid, subID, cid, env.pspID, env.prodA, env.priceA, startAt)
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `INSERT INTO billing.subscription_items (
				merchant_id, id, subscription_id, customer_id, product_id, price_id, is_primary, quantity, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, true, 1, $7, $7)`,
				mid, itemID, subID, cid, env.prodA, env.priceA, startAt)
			if err != nil {
				return err
			}
			// Start -> expand -> contract -> (optional) cancel -> (optional) resume
			_, err = tx.Exec(ctx, `INSERT INTO billing.mrr_log (
				merchant_id, subscription_id, subscription_item_id, customer_id, kind, occurred_at, change_id,
				currency, product_id, price_id, mrr_before, mrr, cause, imported, returned
			) VALUES
				($1,$2,$3,$4,'level',$5,$6,'USD',$7,$8,0,2000,'subscribed',false,false),
				($1,$2,$3,$4,'level',$9,$10,'USD',$7,$11,2000,3500,'price_change',false,false),
				($1,$2,$3,$4,'level',$12,$13,'USD',$7,$8,3500,2500,'price_change',false,false)`,
				mid, subID, itemID, cid,
				startAt, uuid.New(), env.prodA, env.priceA,
				startAt.AddDate(0, 2, 0), uuid.New(), env.priceB,
				startAt.AddDate(0, 4, 0), uuid.New())
			if err != nil {
				return err
			}
			if i%3 == 0 {
				cancelAt := startAt.AddDate(0, 6, 0)
				if cancelAt.Before(asOf) {
					_, err = tx.Exec(ctx, `INSERT INTO billing.mrr_log (
						merchant_id, subscription_id, customer_id, kind, occurred_at, change_id,
						action, end_reason, decided_at, ends_at
					) VALUES ($1,$2,$3,'cancel',$4,$5,'decided','user',$4,$4)`,
						mid, subID, cid, cancelAt, uuid.New())
					if err != nil {
						return err
					}
					if i%6 == 0 && cancelAt.AddDate(0, 2, 0).Before(asOf) {
						resAt := cancelAt.AddDate(0, 2, 0)
						_, err = tx.Exec(ctx, `INSERT INTO billing.mrr_log (
							merchant_id, subscription_id, customer_id, kind, occurred_at, change_id, action
						) VALUES ($1,$2,$3,'cancel',$4,$5,'reversed')`,
							mid, subID, cid, resAt, uuid.New())
						if err != nil {
							return err
						}
					}
				}
			}
		}
		return nil
	})
	require.NoError(t, err)

	tBackfillStart := time.Now()
	n, err := mrrhistory.BackfillMerchant(ctx, env.db.DataPool(), mid)
	require.NoError(t, err)
	require.Equal(t, numCustomers, n)
	backfillDur := time.Since(tBackfillStart)

	svc := NewService(env.db)
	benchPlans := []struct {
		name string
		q    *Query
	}{
		{"mrr_90d_daily", &Query{Measures: []string{"mrr", "subscribers"}, By: []string{"time", "currency"}, Grain: "day", Range: &QueryRange{From: "2026-03-15", To: "2026-06-15"}}},
		{"mrr_flows_12m", &Query{Measures: []string{"mrr_movements", "subscriber_movements"}, By: []string{"time", "currency", "movement"}, Grain: "month", Range: &QueryRange{From: "2025-06-01", To: "2026-06-01"}}},
		{"nrr_grr_12m", &Query{Measures: []string{"nrr", "grr", "subscriber_churn_rate"}, By: []string{"time", "currency"}, Grain: "month", Range: &QueryRange{From: "2025-06-01", To: "2026-06-01"}}},
		{"cohort_retention_12m", &Query{Measures: []string{"cohort_retention"}, By: []string{"currency", "cohort", "months_since_start", "basis"}, Range: &QueryRange{From: "2025-06-01", To: "2026-06-01"}}},
	}

	type explainNode struct {
		Plan struct {
			SharedHitBlocks  int64   `json:"Shared Hit Blocks"`
			SharedReadBlocks int64   `json:"Shared Read Blocks"`
			ActualTotalTime  float64 `json:"Actual Total Time"`
		} `json:"Plan"`
		ExecutionTime float64 `json:"Execution Time"`
	}
	explain := func(st stmt) (execMs float64, buffers int64) {
		var raw string
		err := svc.readTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+st.sql, st.args...).Scan(&raw)
		})
		require.NoError(t, err)
		var nodes []explainNode
		require.NoError(t, json.Unmarshal([]byte(raw), &nodes))
		require.NotEmpty(t, nodes)
		return nodes[0].ExecutionTime, nodes[0].Plan.SharedHitBlocks + nodes[0].Plan.SharedReadBlocks
	}

	t.Logf("Backfill %d customers: %v", numCustomers, backfillDur)
	for _, bp := range benchPlans {
		plan, verr := ValidateAt(bp.q, asOf)
		require.Nil(t, verr)

		// Verify exact parity first!
		oracle, err := svc.ExecuteCTE(ctx, plan)
		require.NoError(t, err)
		got, err := svc.Execute(ctx, plan)
		require.NoError(t, err)
		require.Equal(t, canonicalResult(t, oracle), canonicalResult(t, got), "%s mismatch", bp.name)

		// Compare EXPLAIN (ANALYZE, BUFFERS) between old CTE and new Layer-3 statements.
		cteStmts, err := compile(plan, mid, nil, delinquentSet{})
		require.NoError(t, err)
		l3Stmts, err := compileRawWithProjection(plan, mid, nil, delinquentSet{}, true)
		require.NoError(t, err)
		for i := range l3Stmts {
			if l3Stmts[i].usesLog {
				l3Stmts[i].args = append(l3Stmts[i].args, mid)
				l3Stmts[i].sql = mrrhistory.WithLayer2(l3Stmts[i].sql, fmt.Sprintf("$%d::uuid", len(l3Stmts[i].args)))
			}
		}

		var cteMs, l3Ms float64
		var cteBuf, l3Buf int64
		for _, st := range cteStmts {
			ms, b := explain(st)
			cteMs += ms
			cteBuf += b
		}
		for _, st := range l3Stmts {
			ms, b := explain(st)
			l3Ms += ms
			l3Buf += b
		}
		t.Logf("%-22s | CTE: %6.2f ms (%5d bufs) -> Layer-3: %6.2f ms (%5d bufs) | speedup: %.1fx",
			bp.name, cteMs, cteBuf, l3Ms, l3Buf, cteMs/max(l3Ms, 0.01))
	}
}
