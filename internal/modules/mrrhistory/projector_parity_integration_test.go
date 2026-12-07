//go:build integration

package mrrhistory

import (
	"context"
	"encoding/json"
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
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/sqlschema"
)

type projEnv struct {
	pool    *pgxpool.Pool
	db      *db.DB
	schema  string
	mid     billing.MerchantID
	mctx    context.Context
	pspA    uuid.UUID
	pspB    uuid.UUID
	prodA   uuid.UUID
	prodB   uuid.UUID
	priceA  uuid.UUID
	priceB  uuid.UUID
	priceB2 uuid.UUID
	priceC  uuid.UUID
}

func newProjEnv(t *testing.T) *projEnv {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "mrr_proj_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	env := &projEnv{
		pool:    rawPool,
		db:      database,
		schema:  schema,
		mid:     billing.MerchantID(uuid.New()),
		pspA:    uuid.New(),
		pspB:    uuid.New(),
		prodA:   uuid.New(),
		prodB:   uuid.New(),
		priceA:  uuid.New(),
		priceB:  uuid.New(),
		priceB2: uuid.New(),
		priceC:  uuid.New(),
	}
	env.mctx = merchant.WithID(ctx, env.mid)

	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`,
		env.mid.UUID(), "mproj-"+uuid.NewString()[:8])
	require.NoError(t, err)

	err = database.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO billing.psps (merchant_id, id, key, rail, environment, account_id)
			VALUES ($1, $2, 'stripe-a', 'stripe', 'test', 'acct_a'),
			       ($1, $3, 'nmi-b', 'nmi', 'test', 'acct_b')`, env.mid.UUID(), env.pspA, env.pspB)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO billing.products (merchant_id, id, key, display_name, tier_group, tier_rank, archived)
			VALUES ($1, $2, 'prod-a', 'Prod A', 'core', 1, false),
			       ($1, $3, 'prod-b', 'Prod B', NULL, 0, false)`, env.mid.UUID(), env.prodA, env.prodB)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO billing.prices (merchant_id, id, product_id, key, public_id, kind, amount, currency, billing_interval_months, archived, revision, edits)
			VALUES ($1, $2, $3, 'p-a', 'prod-a:p-a', 'fixed', 2000, 'USD', 1, false, 1, 0),
			       ($1, $4, $3, 'p-b', 'prod-a:p-b', 'fixed', 3500, 'USD', 1, false, 1, 0),
			       ($1, $5, $6, 'p-b2', 'prod-b:p-b2', 'fixed', 1000, 'USD', 1, false, 1, 0),
			       ($1, $7, $6, 'p-c', 'prod-b:p-c', 'fixed', 1500, 'EUR', 1, false, 1, 0)`,
			env.mid.UUID(), env.priceA, env.prodA, env.priceB, env.priceB2, env.prodB, env.priceC)
		require.NoError(t, err)
		return nil
	})
	require.NoError(t, err)
	return env
}

func (e *projEnv) addCustomer(t *testing.T) uuid.UUID {
	t.Helper()
	cid := uuid.New()
	err := e.db.MerchantTx(e.mctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, e.mid.UUID(), cid)
		return err
	})
	require.NoError(t, err)
	return cid
}

func (e *projEnv) addSub(t *testing.T, custID, pspID, prodID, priceID uuid.UUID, status string, startedAt time.Time) (uuid.UUID, uuid.UUID) {
	t.Helper()
	subID := uuid.New()
	itemID := uuid.New()
	var cancelType *string
	if status == "canceled" {
		ct := "user"
		cancelType = &ct
	}
	rail := "stripe"
	if pspID == e.pspB {
		rail = "nmi"
	}
	err := e.db.MerchantTx(e.mctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
			merchant_id, id, customer_id, psp_id, product_id, price_id, status, cancel_type, rail, collection_policy, card_subscription, started_at, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'engine', true, $10, $10, $10)`,
			e.mid.UUID(), subID, custID, pspID, prodID, priceID, status, cancelType, rail, startedAt)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO billing.subscription_items (
			merchant_id, id, subscription_id, customer_id, product_id, price_id, is_primary, quantity, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, true, 1, $7, $7)`,
			e.mid.UUID(), itemID, subID, custID, prodID, priceID, startedAt)
		return err
	})
	require.NoError(t, err)
	return subID, itemID
}

func (e *projEnv) addItem(t *testing.T, subID, custID, prodID, priceID uuid.UUID, at time.Time) uuid.UUID {
	t.Helper()
	itemID := uuid.New()
	err := e.db.MerchantTx(e.mctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO billing.subscription_items (
			merchant_id, id, subscription_id, customer_id, product_id, price_id, is_primary, quantity, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, false, 1, $7, $7)`,
			e.mid.UUID(), itemID, subID, custID, prodID, priceID, at)
		return err
	})
	require.NoError(t, err)
	return itemID
}

func (e *projEnv) queryCanonical(t *testing.T, rawSQL string, args ...any) []string {
	t.Helper()
	rewritten, err := sqlschema.Rewrite(rawSQL, e.schema)
	require.NoError(t, err)
	var out []string
	err = e.db.MerchantTx(e.mctx, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, rewritten, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			vals, err := rows.Values()
			if err != nil {
				return err
			}
			parts := make([]string, len(vals))
			for i, v := range vals {
				switch x := v.(type) {
				case time.Time:
					parts[i] = x.UTC().Format(time.RFC3339Nano)
				case [16]byte:
					parts[i] = uuid.UUID(x).String()
				default:
					b, _ := json.Marshal(x)
					parts[i] = string(b)
				}
			}
			out = append(out, strings.Join(parts, "|"))
		}
		return rows.Err()
	})
	require.NoError(t, err, "SQL failed:\n%s", rewritten)
	slices.Sort(out)
	return out
}

func (e *projEnv) assertFullLayer2Parity(t *testing.T, asOf time.Time) {
	t.Helper()
	mid := e.mid.UUID()

	// 1. mrr_mv vs billing.mrr_movements
	oracleMV := e.queryCanonical(t, With(`
		SELECT id, customer_id, currency, occurred_at, delta, mrr_before, mrr_after,
		       logo_delta, customer_logo_delta, cohort_at, cause, kind, voluntary, scheduled
		FROM mrr_mv`, "$1::uuid", "$2::timestamptz"), mid, asOf)
	layer2MV := e.queryCanonical(t, `
		SELECT id, customer_id, currency, occurred_at, delta, mrr_before, mrr_after,
		       logo_delta, customer_logo_delta, cohort_at, cause, kind, voluntary, scheduled
		FROM billing.mrr_movements
		WHERE merchant_id = $1::uuid`, mid)
	require.Equal(t, oracleMV, layer2MV, "mrr_movements must match mrr_mv bit-for-bit")

	// 2. mrr_ln vs billing.mrr_movement_lines
	oracleLN := e.queryCanonical(t, With(`
		SELECT id, movement_id, subscription_id, subscription_item_id, customer_id,
		       currency, product_id, price_id, occurred_at, mrr_before, mrr_after,
		       delta, subscriber_delta, cause, imported, returned
		FROM mrr_ln`, "$1::uuid", "$2::timestamptz"), mid, asOf)
	layer2LN := e.queryCanonical(t, `
		SELECT id, movement_id, subscription_id, subscription_item_id, customer_id,
		       currency, product_id, price_id, occurred_at, mrr_before, mrr_after,
		       delta, subscriber_delta, cause, imported, returned
		FROM billing.mrr_movement_lines
		WHERE merchant_id = $1::uuid`, mid)
	require.Equal(t, oracleLN, layer2LN, "mrr_movement_lines must match mrr_ln bit-for-bit")

	// 3. mrr_ep vs billing.mrr_cancel_episodes
	oracleEP := e.queryCanonical(t, With(`
		SELECT id, subscription_id, customer_id, cancel_type, decided_at, ends_at, stated_at, reversed_at
		FROM mrr_ep`, "$1::uuid", "$2::timestamptz"), mid, asOf)
	layer2EP := e.queryCanonical(t, `
		SELECT id, subscription_id, customer_id, cancel_type, decided_at, ends_at, stated_at, reversed_at
		FROM billing.mrr_cancel_episodes
		WHERE merchant_id = $1::uuid`, mid)
	require.Equal(t, oracleEP, layer2EP, "mrr_cancel_episodes must match mrr_ep bit-for-bit")

	// 4. mrr_ep_items vs billing.mrr_cancel_episodes WHERE has_items
	oracleEPI := e.queryCanonical(t, With(`
		SELECT id, subscription_id, customer_id, cancel_type, decided_at, ends_at, stated_at, reversed_at
		FROM mrr_ep_items`, "$1::uuid", "$2::timestamptz"), mid, asOf)
	layer2EPI := e.queryCanonical(t, `
		SELECT id, subscription_id, customer_id, cancel_type, decided_at, ends_at, stated_at, reversed_at
		FROM billing.mrr_cancel_episodes
		WHERE merchant_id = $1::uuid AND has_items`, mid)
	require.Equal(t, oracleEPI, layer2EPI, "mrr_cancel_episodes(has_items) must match mrr_ep_items bit-for-bit")

	// 5. mrr_cs vs billing.mrr_risk_cases
	oracleCS := e.queryCanonical(t, With(`
		SELECT subscription_id, currency, opened_at, entry_reason, closed_at, outcome, mrr_at_exit, voluntary, product_id
		FROM mrr_cs`, "$1::uuid", "$2::timestamptz"), mid, asOf)
	layer2CS := e.queryCanonical(t, `
		SELECT subscription_id, currency, opened_at, entry_reason, closed_at, outcome, mrr_at_exit, voluntary, product_id
		FROM billing.mrr_risk_cases
		WHERE merchant_id = $1::uuid`, mid)
	require.Equal(t, oracleCS, layer2CS, "mrr_risk_cases must match mrr_cs bit-for-bit")

	// 6. mrr_now_items (mrr > 0) vs billing.mrr_item_intervals at asOf
	oracleNow := e.queryCanonical(t, With(`
		SELECT subscription_id, subscription_item_id, customer_id, currency, product_id, price_id, mrr, risk_reason
		FROM mrr_now_items
		WHERE mrr > 0`, "$1::uuid", "$2::timestamptz"), mid, asOf)
	layer2Intervals := e.queryCanonical(t, `
		SELECT subscription_id, subscription_item_id, customer_id, currency, product_id, price_id, mrr, risk_reason
		FROM billing.mrr_item_intervals
		WHERE merchant_id = $1::uuid AND valid_from <= $2::timestamptz AND $2::timestamptz < valid_to`, mid, asOf)
	require.Equal(t, oracleNow, layer2Intervals, "mrr_item_intervals at asOf must match live mrr_now_items bit-for-bit")

	// 7. Layer-3 checkpoints at asOf+1day must match cumulative sum of mrr_rollup_hourly
	ckptDay := time.Date(asOf.UTC().Year(), asOf.UTC().Month(), asOf.UTC().Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, 1)
	hourlySum := e.queryCanonical(t, `
		SELECT currency, product_id, psp_id,
		       sum(mrr_delta)::bigint, sum(logo_delta)::bigint, sum(customer_logo_delta)::bigint
		FROM billing.mrr_rollup_hourly
		WHERE merchant_id = $1::uuid AND bucket_at < $2::timestamptz
		GROUP BY currency, product_id, psp_id`, mid, ckptDay)
	ckptSnap := e.queryCanonical(t, `
		SELECT DISTINCT ON (currency, product_id, psp_id)
		       currency, product_id, psp_id, mrr, logos, customer_logos
		FROM billing.mrr_checkpoint_daily
		WHERE merchant_id = $1::uuid AND day_utc <= $2::date
		ORDER BY currency, product_id, psp_id, day_utc DESC`, mid, ckptDay.Format("2006-01-02"))
	require.Equal(t, hourlySum, ckptSnap, "mrr_checkpoint_daily must match cumulative mrr_rollup_hourly exactly")
}

func TestProjectorOracleParityComplexScenarios(t *testing.T) {
	env := newProjEnv(t)
	ctx := env.mctx
	mid := env.mid.UUID()

	t2024Jan := time.Date(2024, 1, 10, 12, 0, 0, 0, time.UTC)
	t2024Feb := time.Date(2024, 2, 15, 10, 0, 0, 0, time.UTC)
	t2024Mar := time.Date(2024, 3, 1, 8, 0, 0, 0, time.UTC)
	t2024Apr := time.Date(2024, 4, 1, 8, 0, 0, 0, time.UTC)
	t2024May := time.Date(2024, 5, 10, 14, 0, 0, 0, time.UTC)
	t2024Jun := time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC)
	t2024Jul := time.Date(2024, 7, 1, 0, 0, 0, 0, time.UTC)
	asOf := time.Date(2024, 6, 15, 12, 0, 0, 0, time.UTC)

	// Customer 1: Multi-item subscription + CAPE resumed BEFORE ends_at + risk case recovered + future CAPE
	c1 := env.addCustomer(t)
	sub1, item1a := env.addSub(t, c1, env.pspA, env.prodA, env.priceA, "active", t2024Jan)
	item1b := env.addItem(t, sub1, c1, env.prodB, env.priceB2, t2024Feb)

	// Customer 2: Same-change_id cross-sub zero-netting swap AND net-positive upgrade + CAPE resumed AFTER ends_at
	c2 := env.addCustomer(t)
	sub2a, item2a := env.addSub(t, c2, env.pspA, env.prodA, env.priceA, "canceled", t2024Jan)
	sub2b, item2b := env.addSub(t, c2, env.pspB, env.prodA, env.priceA, "canceled", t2024Feb)
	sub2c, item2c := env.addSub(t, c2, env.pspB, env.prodA, env.priceB, "active", t2024Mar)

	// Customer 3: Multi-currency (USD + EUR) + returned=true on EUR while USD is active (must be 'new', NOT reactivation!)
	// + risk case churned voluntarily
	c3 := env.addCustomer(t)
	sub3usd, item3usd := env.addSub(t, c3, env.pspA, env.prodA, env.priceA, "active", t2024Jan)
	sub3eur, item3eur := env.addSub(t, c3, env.pspA, env.prodB, env.priceC, "active", t2024Feb)

	// Customer 4: Imported 2024 subscription that will later get an out-of-order 2021 Restate!
	c4 := env.addCustomer(t)
	sub4old, item4old := env.addSub(t, c4, env.pspA, env.prodA, env.priceA, "canceled", time.Date(2021, 3, 1, 0, 0, 0, 0, time.UTC))
	sub4new, item4new := env.addSub(t, c4, env.pspA, env.prodA, env.priceB, "active", t2024Apr)

	// Customer 5: Cancel episode on a subscription with NO level rows (tests mrr_ep vs mrr_ep_items!)
	c5 := env.addCustomer(t)
	sub5, _ := env.addSub(t, c5, env.pspA, env.prodA, env.priceA, "canceled", t2024Jan)

	insertLog := func(tx pgx.Tx, subID uuid.UUID, itemID *uuid.UUID, custID uuid.UUID, kind string, at time.Time, changeID uuid.UUID,
		currency *string, prodID, priceID *uuid.UUID, before, after *int64, cause *string, imported, returned *bool,
		action, cancelType *string, decidedAt, endsAt *time.Time, riskReason *string) {
		_, err := tx.Exec(ctx, `INSERT INTO billing.mrr_log (
			merchant_id, subscription_id, subscription_item_id, customer_id, kind, occurred_at, change_id,
			currency, product_id, price_id, mrr_before, mrr, cause, imported, returned,
			action, cancel_type, decided_at, ends_at, risk_reason
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20)`,
			mid, subID, itemID, custID, kind, at, changeID,
			currency, prodID, priceID, before, after, cause, imported, returned,
			action, cancelType, decidedAt, endsAt, riskReason)
		require.NoError(t, err)
	}

	usd, eur := "USD", "EUR"
	bFalse, bTrue := false, true
	i64 := func(v int64) *int64 { return &v }
	str := func(s string) *string { return &s }
	ts := func(t time.Time) *time.Time { return &t }

	err := env.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		// C1: multi-item, CAPE decided + reversed BEFORE ends_at, risk past_due -> recovered, then future CAPE ends_at=t2024Jul
		insertLog(tx, sub1, &item1a, c1, "level", t2024Jan, uuid.New(), &usd, &env.prodA, &env.priceA, i64(0), i64(2000), str(CauseSubscribed), &bFalse, &bFalse, nil, nil, nil, nil, nil)
		insertLog(tx, sub1, &item1b, c1, "level", t2024Feb, uuid.New(), &usd, &env.prodB, &env.priceB2, i64(0), i64(1000), str(CauseItemAdded), &bFalse, &bFalse, nil, nil, nil, nil, nil)
		// CAPE decided Mar 1 ending Apr 1, reversed Mar 15 (before ends_at!)
		insertLog(tx, sub1, nil, c1, "cancel", t2024Mar, uuid.New(), nil, nil, nil, nil, nil, nil, nil, nil, str("decided"), str("user"), ts(t2024Mar), ts(t2024Apr), nil)
		insertLog(tx, sub1, nil, c1, "cancel", t2024Mar.Add(14*24*time.Hour), uuid.New(), nil, nil, nil, nil, nil, nil, nil, nil, str("reversed"), nil, nil, nil, nil)
		// Risk past_due -> healthy (recovered)
		insertLog(tx, sub1, nil, c1, "risk", t2024Apr, uuid.New(), nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, str("past_due"))
		insertLog(tx, sub1, nil, c1, "risk", t2024Apr.Add(5*24*time.Hour), uuid.New(), nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
		// Future CAPE cancel decided Jun 1 ending Jul 1 (> asOf!)
		insertLog(tx, sub1, nil, c1, "cancel", t2024Jun, uuid.New(), nil, nil, nil, nil, nil, nil, nil, nil, str("decided"), str("user"), ts(t2024Jun), ts(t2024Jul), nil)

		// C2: starts sub2a ($20), zero-net swap to sub2b ($20) under same change_id, then upgrade to sub2c ($35) under same change_id,
		// then CAPE ending Apr 1, resumed AFTER ends_at on May 10!
		insertLog(tx, sub2a, &item2a, c2, "level", t2024Jan, uuid.New(), &usd, &env.prodA, &env.priceA, i64(0), i64(2000), str(CauseSubscribed), &bFalse, &bFalse, nil, nil, nil, nil, nil)
		swapCh := uuid.New()
		insertLog(tx, sub2a, nil, c2, "cancel", t2024Feb, swapCh, nil, nil, nil, nil, nil, nil, nil, nil, str("decided"), str("upgrade"), ts(t2024Feb), ts(t2024Feb), nil)
		insertLog(tx, sub2b, &item2b, c2, "level", t2024Feb, swapCh, &usd, &env.prodA, &env.priceA, i64(0), i64(2000), str(CauseSubscribed), &bFalse, &bFalse, nil, nil, nil, nil, nil)
		upgCh := uuid.New()
		insertLog(tx, sub2b, nil, c2, "cancel", t2024Mar, upgCh, nil, nil, nil, nil, nil, nil, nil, nil, str("decided"), str("upgrade"), ts(t2024Mar), ts(t2024Mar), nil)
		insertLog(tx, sub2c, &item2c, c2, "level", t2024Mar, upgCh, &usd, &env.prodA, &env.priceB, i64(0), i64(3500), str(CauseSubscribed), &bFalse, &bFalse, nil, nil, nil, nil, nil)
		// CAPE ending Apr 1, resumed AFTER ends_at on May 10
		insertLog(tx, sub2c, nil, c2, "cancel", t2024Mar.Add(10*24*time.Hour), uuid.New(), nil, nil, nil, nil, nil, nil, nil, nil, str("decided"), str("expired"), ts(t2024Mar.Add(10*24*time.Hour)), ts(t2024Apr), nil)
		insertLog(tx, sub2c, nil, c2, "cancel", t2024May, uuid.New(), nil, nil, nil, nil, nil, nil, nil, nil, str("reversed"), nil, nil, nil, nil)

		// C3: USD starts Jan 10, EUR starts Feb 15 with returned=true while USD is active -> EUR must still be 'new'!
		// Then USD goes past_due Mar 1 and cancels voluntarily Apr 1 (risk case churned voluntary).
		insertLog(tx, sub3usd, &item3usd, c3, "level", t2024Jan, uuid.New(), &usd, &env.prodA, &env.priceA, i64(0), i64(2000), str(CauseSubscribed), &bFalse, &bFalse, nil, nil, nil, nil, nil)
		insertLog(tx, sub3eur, &item3eur, c3, "level", t2024Feb, uuid.New(), &eur, &env.prodB, &env.priceC, i64(0), i64(1500), str(CauseSubscribed), &bFalse, &bTrue, nil, nil, nil, nil, nil)
		insertLog(tx, sub3usd, nil, c3, "risk", t2024Mar, uuid.New(), nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, str("past_due"))
		insertLog(tx, sub3usd, nil, c3, "cancel", t2024Apr, uuid.New(), nil, nil, nil, nil, nil, nil, nil, nil, str("decided"), str("user"), ts(t2024Apr), ts(t2024Apr), nil)

		// C4: Starts live sub4new in Apr 2024 (initially 'new' with cohort_at = Apr 2024).
		insertLog(tx, sub4new, &item4new, c4, "level", t2024Apr, uuid.New(), &usd, &env.prodA, &env.priceB, i64(0), i64(3500), str(CauseSubscribed), &bFalse, &bFalse, nil, nil, nil, nil, nil)

		// C5: Cancel decision without any level rows.
		insertLog(tx, sub5, nil, c5, "cancel", t2024Feb, uuid.New(), nil, nil, nil, nil, nil, nil, nil, nil, str("decided"), str("user"), ts(t2024Feb), ts(t2024Feb), nil)
		return nil
	})
	require.NoError(t, err)

	// Backfill merchant into Layer-2 & Layer-3.
	n, err := BackfillMerchant(ctx, env.db.DataPool(), mid)
	require.NoError(t, err)
	require.Equal(t, 5, n)

	// Assert 100% bit-for-bit parity at asOf = 2024-06-15 AND at future asOf = 2024-07-15 (after C1's CAPE end!).
	env.assertFullLayer2Parity(t, asOf)
	env.assertFullLayer2Parity(t, time.Date(2024, 7, 15, 0, 0, 0, 0, time.UTC))

	// Snapshot Layer-3 tables before idempotent double-run.
	hourlyBefore := env.queryCanonical(t, `SELECT currency, product_id, psp_id, bucket_at, mrr_delta, logo_delta, customer_logo_delta, new_mrr, expansion_mrr, contraction_mrr, churn_mrr, reactivation_mrr, correction_mrr, scheduled_churn_mrr FROM billing.mrr_rollup_hourly WHERE merchant_id = $1::uuid`, mid)
	cohortBefore := env.queryCanonical(t, `SELECT currency, product_id, cohort_month, activity_month, cohort_members, mrr_delta, logo_delta FROM billing.mrr_cohort_monthly WHERE merchant_id = $1::uuid`, mid)
	retBefore := env.queryCanonical(t, `SELECT currency, product_id, month_utc, base_mrr_drop, base_mrr_lost, base_mrr_corrected, base_pruned, churned_voluntary, churned_involuntary, churned_chargeback, churned_unknown FROM billing.mrr_retention_monthly WHERE merchant_id = $1::uuid`, mid)

	// Idempotent double-run: re-backfill all customers and verify ZERO rollup drift!
	n2, err := BackfillMerchant(ctx, env.db.DataPool(), mid)
	require.NoError(t, err)
	require.Equal(t, 5, n2)
	require.Equal(t, hourlyBefore, env.queryCanonical(t, `SELECT currency, product_id, psp_id, bucket_at, mrr_delta, logo_delta, customer_logo_delta, new_mrr, expansion_mrr, contraction_mrr, churn_mrr, reactivation_mrr, correction_mrr, scheduled_churn_mrr FROM billing.mrr_rollup_hourly WHERE merchant_id = $1::uuid`, mid))
	require.Equal(t, cohortBefore, env.queryCanonical(t, `SELECT currency, product_id, cohort_month, activity_month, cohort_members, mrr_delta, logo_delta FROM billing.mrr_cohort_monthly WHERE merchant_id = $1::uuid`, mid))
	require.Equal(t, retBefore, env.queryCanonical(t, `SELECT currency, product_id, month_utc, base_mrr_drop, base_mrr_lost, base_mrr_corrected, base_pruned, churned_voluntary, churned_involuntary, churned_chargeback, churned_unknown FROM billing.mrr_retention_monthly WHERE merchant_id = $1::uuid`, mid))

	// Now simulate an out-of-order 2021 Restate for C4 (sub4old: 2021-03-01 .. 2021-09-01)!
	// This mutates C4's 2024-04 movement from 'new' -> 'reactivation' and moves cohort_at from 2024-04 -> 2021-03!
	t2021Mar := time.Date(2021, 3, 1, 0, 0, 0, 0, time.UTC)
	t2021Sep := time.Date(2021, 9, 1, 0, 0, 0, 0, time.UTC)
	err = env.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE billing.subscriptions SET ended_at = $3, canceled_at = $3, cancel_type = 'user', updated_at = $3 WHERE merchant_id = $1 AND id = $2`,
			mid, sub4old, t2021Sep)
		require.NoError(t, err)
		// Insert cancel decision for sub4old + run Restate (which writes imported level + enqueues c4!)
		insertLog(tx, sub4old, nil, c4, "cancel", t2021Sep, uuid.New(), nil, nil, nil, nil, nil, nil, nil, nil, str("decided"), str("user"), ts(t2021Sep), ts(t2021Sep), nil)
		q := gen.New(tx)
		return Restate(ctx, q, mid, []uuid.UUID{sub4old}, asOf)
	})
	require.NoError(t, err)

	// Verify Restate enqueued c4 automatically and RunProjectorPass drains it cleanly!
	drained, err := RunProjectorPass(ctx, env.db.DataPool(), 10, 50)
	require.NoError(t, err)
	require.Equal(t, 1, drained)

	// Verify C4's 2024-04 movement flipped from 'new' -> 'reactivation' and cohort moved from 2024-04 -> 2021-03!
	c4Movs := env.queryCanonical(t, `SELECT occurred_at, kind, cohort_at FROM billing.mrr_movements WHERE merchant_id = $1::uuid AND customer_id = $2::uuid`, mid, c4)
	require.Contains(t, c4Movs, t2024Apr.Format(time.RFC3339Nano)+"|\"reactivation\"|"+t2021Mar.Format(time.RFC3339Nano))

	// Verify ZERO drift on old 2024-04 cohort row (C4 was the ONLY 2024-04 cohort member, so 2024-04 cohort must be pruned to 0 rows!)
	c2024AprCohort := env.queryCanonical(t, `SELECT cohort_month, cohort_members, mrr_delta FROM billing.mrr_cohort_monthly WHERE merchant_id = $1::uuid AND cohort_month = '2024-04-01'`, mid)
	require.Empty(t, c2024AprCohort, "restated 2024-04 cohort must have zero stale members after (-old, +new) compensation")

	// Assert 100% bit-for-bit parity across ALL Layer-2 tables and checkpoints after 2021 Restate!
	env.assertFullLayer2Parity(t, asOf)
	_ = item4old
	_ = item4new
}

// TestDrainQueuePreservesLowerIDInFlightCommit verifies that an in-flight writer
// holding a lower bigserial queue ID that commits AFTER a higher-ID writer and
// an intervening DrainQueue call is NEVER deleted unprojected.
func TestDrainQueuePreservesLowerIDInFlightCommit(t *testing.T) {
	env := newProjEnv(t)
	ctx := env.mctx
	mid := env.mid.UUID()

	cust := env.addCustomer(t)
	t1 := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 2, 10, 12, 0, 0, 0, time.UTC)
	sub1, item1 := env.addSub(t, cust, env.pspA, env.prodA, env.priceA, "active", t1)
	sub2, item2 := env.addSub(t, cust, env.pspB, env.prodB, env.priceB2, "active", t2)
	asOf := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

	// Mark merchant backfilled first.
	_, err := BackfillMerchant(ctx, env.db.DataPool(), mid)
	require.NoError(t, err)

	// Tx1 starts FIRST, gets a LOWER bigserial ID in mrr_recompute_queue, but stays uncommitted!
	tx1, err := env.db.DataPool().Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx1.Rollback(context.Background()) }()
	_, err = tx1.Exec(ctx, `INSERT INTO billing.mrr_log (
		merchant_id, subscription_id, subscription_item_id, customer_id, kind, occurred_at, change_id,
		currency, product_id, price_id, mrr_before, mrr, cause, imported, returned
	) VALUES ($1,$2,$3,$4,'level',$5,$6,'USD',$7,$8,0,2000,'subscribed',false,false)`,
		mid, sub1, item1, cust, t1, uuid.New(), env.prodA, env.priceA)
	require.NoError(t, err)
	var lowID int64
	err = tx1.QueryRow(ctx, `INSERT INTO billing.mrr_recompute_queue (merchant_id, customer_id) VALUES ($1, $2) RETURNING id`, mid, cust).Scan(&lowID)
	require.NoError(t, err)

	// Tx2 starts SECOND, gets a HIGHER bigserial ID, and commits BEFORE Tx1!
	tx2, err := env.db.DataPool().Begin(ctx)
	require.NoError(t, err)
	_, err = tx2.Exec(ctx, `INSERT INTO billing.mrr_log (
		merchant_id, subscription_id, subscription_item_id, customer_id, kind, occurred_at, change_id,
		currency, product_id, price_id, mrr_before, mrr, cause, imported, returned
	) VALUES ($1,$2,$3,$4,'level',$5,$6,'USD',$7,$8,0,1000,'subscribed',false,false)`,
		mid, sub2, item2, cust, t2, uuid.New(), env.prodB, env.priceB2)
	require.NoError(t, err)
	var highID int64
	err = tx2.QueryRow(ctx, `INSERT INTO billing.mrr_recompute_queue (merchant_id, customer_id) VALUES ($1, $2) RETURNING id`, mid, cust).Scan(&highID)
	require.NoError(t, err)
	require.Greater(t, highID, lowID)
	require.NoError(t, tx2.Commit(ctx))

	// DrainQueue runs while Tx1 is still uncommitted: must claim & delete ONLY highID!
	drained, err := DrainQueue(ctx, env.db.DataPool(), mid, 10)
	require.NoError(t, err)
	require.Equal(t, 1, drained)

	// Now Tx1 commits! Its lower-ID queue row MUST still be present!
	require.NoError(t, tx1.Commit(ctx))

	var remaining int64
	err = env.db.DataPool().QueryRow(ctx, `SELECT count(*) FROM billing.mrr_recompute_queue WHERE merchant_id = $1 AND id = $2`, mid, lowID).Scan(&remaining)
	require.NoError(t, err)
	require.Equal(t, int64(1), remaining, "lower bigserial queue row from late-committing tx must survive intervening DrainQueue")

	// Next DrainQueue projects Tx1's row too, reaching exact bit-for-bit oracle parity ($30 total MRR)!
	drained2, err := DrainQueue(ctx, env.db.DataPool(), mid, 10)
	require.NoError(t, err)
	require.Equal(t, 1, drained2)
	require.NoError(t, AdvanceCheckpoints(ctx, env.db.DataPool(), mid))

	env.assertFullLayer2Parity(t, asOf)
}

// TestDrainQueueAndAdvanceCheckpointsConcurrent verifies that overlapping
// DrainQueue and AdvanceCheckpoints calls never wipe dirty_from or leave
// mrr_checkpoint_daily drifted from mrr_rollup_hourly, and that
// RunProjectorPass automatically backfills unbackfilled merchants.
func TestDrainQueueAndAdvanceCheckpointsConcurrent(t *testing.T) {
	env := newProjEnv(t)
	ctx := env.mctx
	mid := env.mid.UUID()
	asOf := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

	// Seed 20 customers BEFORE any backfill so RunProjectorPass discovers and backfills them automatically!
	const nCust = 20
	custs := make([]uuid.UUID, nCust)
	subs := make([]uuid.UUID, nCust)
	items := make([]uuid.UUID, nCust)
	for i := 0; i < nCust; i++ {
		custs[i] = env.addCustomer(t)
		startAt := time.Date(2026, 1, (i%20)+1, 10, 0, 0, 0, time.UTC)
		subs[i], items[i] = env.addSub(t, custs[i], env.pspA, env.prodA, env.priceA, "active", startAt)
		err := env.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO billing.mrr_log (
				merchant_id, subscription_id, subscription_item_id, customer_id, kind, occurred_at, change_id,
				currency, product_id, price_id, mrr_before, mrr, cause, imported, returned
			) VALUES ($1,$2,$3,$4,'level',$5,$6,'USD',$7,$8,0,2000,'subscribed',false,false)`,
				mid, subs[i], items[i], custs[i], startAt, uuid.New(), env.prodA, env.priceA)
			return err
		})
		require.NoError(t, err)
	}

	// RunProjectorPass must auto-discover and backfill the unbackfilled merchant!
	processed, err := RunProjectorPass(ctx, env.db.DataPool(), 10, 50)
	require.NoError(t, err)
	require.Equal(t, nCust, processed)
	env.assertFullLayer2Parity(t, asOf)

	// Now enqueue expansion updates across all 20 customers while running concurrent
	// DrainQueue workers AND concurrent AdvanceCheckpoints!
	for i := 0; i < nCust; i++ {
		expAt := time.Date(2026, 3, (i%20)+1, 12, 0, 0, 0, time.UTC)
		err := env.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO billing.mrr_log (
				merchant_id, subscription_id, subscription_item_id, customer_id, kind, occurred_at, change_id,
				currency, product_id, price_id, mrr_before, mrr, cause, imported, returned
			) VALUES ($1,$2,$3,$4,'level',$5,$6,'USD',$7,$8,2000,3500,'price_change',false,false)`,
				mid, subs[i], items[i], custs[i], expAt, uuid.New(), env.prodA, env.priceB)
			if err != nil {
				return err
			}
			return gen.New(tx).EnqueueMRRRecompute(ctx, gen.EnqueueMRRRecomputeParams{
				MerchantID:  mid,
				CustomerIds: []uuid.UUID{custs[i]},
			})
		})
		require.NoError(t, err)
	}

	errCh := make(chan error, 6)
	for w := 0; w < 3; w++ {
		go func() {
			for {
				n, err := DrainQueue(ctx, env.db.DataPool(), mid, 3)
				if err != nil {
					errCh <- err
					return
				}
				if n == 0 {
					errCh <- nil
					return
				}
			}
		}()
	}
	for c := 0; c < 3; c++ {
		go func() {
			for k := 0; k < 5; k++ {
				if err := AdvanceCheckpoints(ctx, env.db.DataPool(), mid); err != nil {
					errCh <- err
					return
				}
			}
			errCh <- nil
		}()
	}
	for i := 0; i < 6; i++ {
		require.NoError(t, <-errCh)
	}

	// Final AdvanceCheckpoints after all drains settle must bring checkpoints to exact parity!
	require.NoError(t, AdvanceCheckpoints(ctx, env.db.DataPool(), mid))
	env.assertFullLayer2Parity(t, asOf)
}
