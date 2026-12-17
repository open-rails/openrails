//go:build integration

package metrics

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
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/sqlschema"
)

type parityEnv struct {
	pool   *pgxpool.Pool
	db     *db.DB
	schema string
	mid    billing.MerchantID
	mctx   context.Context
	pspID  uuid.UUID
	custA  uuid.UUID
	custB  uuid.UUID
	prodA  uuid.UUID
	prodB  uuid.UUID
	priceA uuid.UUID
	priceB uuid.UUID
	priceC uuid.UUID
}

func newParityEnv(t *testing.T) *parityEnv {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "metrics_parity_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	env := &parityEnv{
		pool:   rawPool,
		db:     database,
		schema: schema,
		mid:    billing.MerchantID(uuid.New()),
		pspID:  uuid.New(),
		custA:  uuid.New(),
		custB:  uuid.New(),
		prodA:  uuid.New(),
		prodB:  uuid.New(),
		priceA: uuid.New(),
		priceB: uuid.New(),
		priceC: uuid.New(),
	}
	env.mctx = merchant.WithID(ctx, env.mid)

	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`,
		env.mid.UUID(), "mpar-"+uuid.NewString()[:8])
	require.NoError(t, err)

	err = database.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO `+schema+`.psps (merchant_id, id, key, rail, environment, account_id) VALUES ($1, $2, 'stripe-main', 'stripe', 'test', 'acct_par')`, env.mid.UUID(), env.pspID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2), ($1, $3)`, env.mid.UUID(), env.custA, env.custB)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived)
			VALUES ($1, $2, 'prod-a', 'Prod A', 0, false), ($1, $3, 'prod-b', 'Prod B', 0, false)`, env.mid.UUID(), env.prodA, env.prodB)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.prices (merchant_id, id, product_id, key, public_id, kind, amount, currency, billing_interval_months, archived, revision, edits)
			VALUES ($1, $2, $3, 'p-a', 'price_a', 'fixed', 2000, 'USD', 1, false, 1, 0),
			       ($1, $4, $3, 'p-b', 'price_b', 'fixed', 3500, 'USD', 1, false, 1, 0),
			       ($1, $5, $6, 'p-c', 'price_c', 'fixed', 1500, 'EUR', 1, false, 1, 0)`,
			env.mid.UUID(), env.priceA, env.prodA, env.priceB, env.priceC, env.prodB)
		require.NoError(t, err)
		return nil
	})
	require.NoError(t, err)
	return env
}

func (e *parityEnv) queryCanonicalRows(t *testing.T, rawSQL string, args ...any) []string {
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

func TestPerfParityDepletion(t *testing.T) {
	env := newParityEnv(t)
	now := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
	edges := []time.Time{
		now.Add(-4 * 24 * time.Hour),
		now.Add(-3 * 24 * time.Hour),
		now.Add(-2 * 24 * time.Hour),
		now.Add(-1 * 24 * time.Hour),
		now,
	}

	legacyDepletion := func(burns []burn) (string, []any) {
		be, bc, bcur, bamt := make([]time.Time, 0, len(burns)), make([]uuid.UUID, 0, len(burns)), make([]string, 0, len(burns)), make([]int64, 0, len(burns))
		for _, b := range burns {
			be, bc, bcur, bamt = append(be, b.edge), append(bc, b.customer), append(bcur, b.currency), append(bamt, b.amount)
		}
		sql := fmt.Sprintf(`SELECT edge.bucket AS bucket, COUNT(DISTINCT x.customer_id) AS m_customers_at_depletion_risk
FROM unnest($2::timestamptz[]) AS edge(bucket)
LEFT JOIN LATERAL (
  SELECT bal.customer_id
  FROM (
    SELECT b.customer_id, b.currency,
           b.balance - COALESCE((SELECT SUM(x.amount) FROM billing.credit_transactions x
               WHERE x.merchant_id = b.merchant_id AND x.customer_id = b.customer_id AND x.currency = b.currency
                 AND x.created_at >= edge.bucket), 0) AS balance
    FROM billing.credit_balances b
    WHERE b.merchant_id = $1 AND b.opened_at IS NOT NULL
  ) bal
  JOIN unnest($3::timestamptz[], $4::uuid[], $5::text[], $6::bigint[]) AS burn(edge, customer_id, currency, burn)
    ON burn.edge = edge.bucket AND burn.customer_id = bal.customer_id AND burn.currency = bal.currency
  WHERE burn.burn > 0 AND bal.balance <= (burn.burn / 7.0) * %d
) x ON TRUE
GROUP BY edge.bucket`, depletionRiskDays)
		return sql, []any{env.mid.UUID(), edges, be, bc, bcur, bamt}
	}

	plan, verr := ValidateAt(&Query{
		Measures: []string{"customers_at_depletion_risk"},
		By:       []string{"time"},
		Grain:    "day",
		Range:    &QueryRange{From: edges[0].Add(-24 * time.Hour).Format("2006-01-02"), To: edges[len(edges)-1].Format("2006-01-02")},
	}, now)
	require.Nil(t, verr)
	plan.Buckets = []time.Time{edges[0].Add(-24 * time.Hour), edges[0], edges[1], edges[2], edges[3]}
	plan.To = edges[4]

	// 1. Empty dataset parity.
	stEmpty, err := compileDepletion(plan, env.mid.UUID(), []*Measure{measureByName["customers_at_depletion_risk"]}, nil)
	require.NoError(t, err)
	legSQL, legArgs := legacyDepletion(nil)
	require.Equal(t, env.queryCanonicalRows(t, legSQL, legArgs...), env.queryCanonicalRows(t, stEmpty.sql, stEmpty.args...))

	// 2. Rich edge-case dataset: exact boundary tx timestamps (at edge, edge-1us,
	// before first edge, after last edge), multi-currency (custA safe in USD, at
	// risk in EUR), unopened wallet (custB EUR), negative/zero/positive amounts.
	err = env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
		gAUSD, gAEUR, gBUSD, gBEUR := uuid.New(), uuid.New(), uuid.New(), uuid.New()
		_, err := tx.Exec(ctx, `INSERT INTO `+env.schema+`.credit_balances (merchant_id, customer_id, currency, balance, opened_at)
			VALUES ($1, $2, 'USD', 500, $4),
			       ($1, $2, 'EUR', 100, $4),
			       ($1, $3, 'USD', 1000, $4),
			       ($1, $3, 'EUR', 0, NULL)`, env.mid.UUID(), env.custA, env.custB, edges[0].Add(-48*time.Hour))
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+env.schema+`.credit_grants (merchant_id, id, customer_id, currency, unit_scale, amount, remaining, priority, funding_source, paid_amount, paid_currency, source, invoker, effective_at)
			VALUES ($1, $4, $2, 'USD', 2, 1000, 500, 1, 'purchase', 1000, 'USD', 'purchase', 'sys', $8),
			       ($1, $5, $2, 'EUR', 2, 1000, 100, 1, 'purchase', 1000, 'EUR', 'purchase', 'sys', $8),
			       ($1, $6, $3, 'USD', 2, 1000, 1000, 1, 'purchase', 1000, 'USD', 'purchase', 'sys', $8),
			       ($1, $7, $3, 'EUR', 2, 1000, 10, 1, 'purchase', 1000, 'EUR', 'purchase', 'sys', $8)`,
			env.mid.UUID(), env.custA, env.custB, gAUSD, gAEUR, gBUSD, gBEUR, edges[0].Add(-48*time.Hour))
		require.NoError(t, err)
		insertTx := func(cust uuid.UUID, cur string, grant uuid.UUID, typ string, amt int64, at time.Time, srcID string) {
			_, err := tx.Exec(ctx, `INSERT INTO `+env.schema+`.credit_transactions
				(merchant_id, customer_id, currency, type, grant_id, amount, ending_balance, operation, source, source_id, occurred_at, created_at)
				VALUES ($1, $2, $3, $4, $5, $6, 0, 'usage', 'usage', $7, $8, $8)`,
				env.mid.UUID(), cust, cur, typ, grant, amt, srcID, at)
			require.NoError(t, err)
		}
		// Before first edge (must not affect any edge's future_sum)
		insertTx(env.custA, "USD", gAUSD, "spend", -300, edges[0].Add(-time.Microsecond), "tx-before")
		// Exactly at edges[0] (must be included at edges[0], excluded at edges[1])
		insertTx(env.custA, "USD", gAUSD, "spend", -400, edges[0], "tx-e0")
		// Between edges[1] and edges[2]
		insertTx(env.custA, "USD", gAUSD, "deposit", 200, edges[1].Add(time.Hour), "tx-e1-mid")
		// Positive spend (reversal) at edges[2] (wallet_transactions_type_check requires spend <> 0)
		insertTx(env.custA, "USD", gAUSD, "spend", 50, edges[2], "tx-e2-rev")
		insertTx(env.custA, "USD", gAUSD, "spend", -50, edges[2], "tx-e2-net0")
		// After last edge (must affect ALL edges)
		insertTx(env.custA, "USD", gAUSD, "spend", -100, edges[4].Add(time.Second), "tx-after")
		// EUR spend exactly at edges[3]
		insertTx(env.custA, "EUR", gAEUR, "spend", -500, edges[3], "tx-eur-e3")
		// custB spend at edges[2]-1us
		insertTx(env.custB, "USD", gBUSD, "spend", -950, edges[2].Add(-time.Microsecond), "tx-b-e2m1")
		return nil
	})
	require.NoError(t, err)

	var burns []burn
	for _, e := range edges {
		burns = append(burns,
			burn{edge: e, customer: env.custA, currency: "USD", amount: 700},
			burn{edge: e, customer: env.custA, currency: "EUR", amount: 300},
			burn{edge: e, customer: env.custB, currency: "USD", amount: 1200},
			burn{edge: e, customer: env.custB, currency: "EUR", amount: 500}, // unopened wallet
			burn{edge: e, customer: env.custB, currency: "USD", amount: 0},   // zero burn
		)
	}
	st, err := compileDepletion(plan, env.mid.UUID(), []*Measure{measureByName["customers_at_depletion_risk"]}, burns)
	require.NoError(t, err)
	legSQL, legArgs = legacyDepletion(burns)
	require.Equal(t, env.queryCanonicalRows(t, legSQL, legArgs...), env.queryCanonicalRows(t, st.sql, st.args...))
}

func TestPerfParitySnapshots(t *testing.T) {
	env := newParityEnv(t)
	// Choose AsOf between day 3 and day 4 so trailing edges clamp to AsOf (testing deduplication!).
	base := time.Date(2026, 6, 10, 0, 0, 0, 0, time.UTC)
	asOf := base.Add(3*24*time.Hour + 12*time.Hour)

	err := env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
		// Seed incidents covering every boundary case.
		insertInc := func(typ, subj, sev string, needsPerson bool, created time.Time, resolved *time.Time) {
			state := "open"
			if resolved != nil {
				state = "resolved"
			}
			_, err := tx.Exec(ctx, `INSERT INTO `+env.schema+`.incidents
				(merchant_id, type, subject, severity, state, needs_person, created_at, last_seen_at, resolved_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $7, $8)`,
				env.mid.UUID(), typ, subj, sev, state, needsPerson, created, resolved)
			require.NoError(t, err)
		}
		pt := func(ts time.Time) *time.Time { return &ts }
		// Open from before range, never resolved.
		insertInc(incidents.AccessMissing, "s1", "high", true, base.Add(-24*time.Hour), nil)
		// Created exactly at edge 1 (base+1d), resolved exactly at edge 3 (base+3d).
		insertInc(incidents.AccessUnjustified, "s2", "medium", false, base.Add(24*time.Hour), pt(base.Add(3*24*time.Hour)))
		// Created and resolved strictly between edge 1 and edge 2 (must not appear at any edge!).
		insertInc(incidents.DriftDuplicateBilling, "s3", "low", true, base.Add(25*time.Hour), pt(base.Add(30*time.Hour)))
		// Resolved 1us after edge 2 (included at edge 2, excluded at edge 3).
		insertInc(incidents.AccessMissing, "s4", "high", false, base.Add(12*time.Hour), pt(base.Add(2*24*time.Hour+time.Microsecond)))
		// Ops-audience incident (must be excluded!).
		if ops := incidents.OpsTypes(); len(ops) > 0 {
			insertInc(ops[0], "ops1", "high", true, base.Add(-time.Hour), nil)
		}

		pspNMI := uuid.New()
		_, err := tx.Exec(ctx, `INSERT INTO `+env.schema+`.psps (merchant_id, id, key, rail, environment, account_id) VALUES ($1, $2, 'nmi-main', 'nmi', 'test', 'acct_nmi')`, env.mid.UUID(), pspNMI)
		require.NoError(t, err)

		// Seed subscriptions covering every verification_pressure boundary case.
		insertSub := func(custID, pspID, prodID, priceID uuid.UUID, rail, status string, started, cpe, ended, deleted *time.Time) {
			var providerReadAt *time.Time
			dbStatus := status
			if status == "unverified" {
				dbStatus = "active"
			} else {
				t := base.Add(-48 * time.Hour)
				providerReadAt = &t
			}
			policy := "provider"
			if rail == "nmi" {
				policy = "nmi_schedule"
			}
			_, err := tx.Exec(ctx, `INSERT INTO `+env.schema+`.subscriptions
				(merchant_id, customer_id, psp_id, product_id, price_id, status, provider_read_at, rail, collection_policy, card_subscription, started_at, current_period_ends_at, ended_at, deleted_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, true, $10, $11, $12, $13)`,
				env.mid.UUID(), custID, pspID, prodID, priceID, dbStatus, providerReadAt, rail, policy, started, cpe, ended, deleted)
			require.NoError(t, err)
		}
		// Active sub (must not count in verification_pressure).
		insertSub(env.custA, env.pspID, env.prodA, env.priceA, "stripe", "active", pt(base.Add(-48*time.Hour)), pt(base.Add(-24*time.Hour)), nil, nil)
		// Unverified, open (ended_at IS NULL), overdue before edge 1.
		insertSub(env.custA, env.pspID, env.prodA, env.priceA, "stripe", "unverified", pt(base.Add(-48*time.Hour)), pt(base.Add(12*time.Hour)), nil, nil)
		// Unverified, cpe == edge 2 (strict < means excluded at edge 2, included at edge 3!).
		insertSub(env.custA, env.pspID, env.prodA, env.priceA, "stripe", "unverified", pt(base), pt(base.Add(2*24*time.Hour)), nil, nil)
		// Unverified, bounded (ended_at == edge 3 -> active at edge 2, gone at edge 3!), oldest cpe!
		insertSub(env.custA, env.pspID, env.prodA, env.priceA, "stripe", "unverified", pt(base.Add(-72*time.Hour)), pt(base.Add(-36*time.Hour)), pt(base.Add(3*24*time.Hour)), nil)
		// Unverified, deleted (must not count).
		insertSub(env.custA, env.pspID, env.prodA, env.priceA, "stripe", "unverified", pt(base.Add(-48*time.Hour)), pt(base.Add(-24*time.Hour)), nil, pt(base))
		// Unverified, started_at IS NULL (must not count).
		insertSub(env.custA, env.pspID, env.prodA, env.priceA, "stripe", "unverified", nil, pt(base.Add(-24*time.Hour)), nil, nil)
		// Second rail where an unverified sub ends mid-range while an active sub
		// remains across all edges: trailing buckets must emit float64(0) for age.
		insertSub(env.custB, pspNMI, env.prodA, env.priceA, "nmi", "active", pt(base.Add(-48*time.Hour)), pt(base.Add(-24*time.Hour)), nil, nil)
		insertSub(env.custB, pspNMI, env.prodB, env.priceC, "nmi", "unverified", pt(base.Add(-48*time.Hour)), pt(base.Add(-12*time.Hour)), pt(base.Add(2*24*time.Hour)), nil)
		return nil
	})
	require.NoError(t, err)

	legacySnapshot := func(plan *Plan, fam Family, leaves []*Measure) (string, []any) {
		spec := families[fam]
		var args []any
		arg := func(v any) string { args = append(args, v); return fmt.Sprintf("$%d", len(args)) }
		edges := snapshotEdges(plan, leaves)
		sel := []string{"edge.at AS bucket"}
		group := []string{"1", "edge.bucket"}
		on := []string{merchantCols[fam] + " = " + arg(env.mid.UUID())}
		if spec.BaseWhere != "" {
			on = append(on, spec.BaseWhere)
		}
		for _, d := range plan.Dims {
			sel = append(sel, spec.DimExprs[d]+" AS dim_"+d)
			group = append(group, fmt.Sprintf("%d", len(sel)))
		}
		for _, m := range leaves {
			sel = append(sel, m.Expr+" AS m_"+m.Name)
		}
		for _, d := range sortedFilterDims(plan.Filters) {
			on = append(on, fmt.Sprintf("%s = ANY(%s)", spec.DimExprs[d], arg(plan.Filters[d])))
		}
		joined := spec.From
		if strings.Contains(joined, "JOIN") {
			joined = "(" + joined + ")"
		}
		sql := "SELECT " + strings.Join(sel, ",\n       ") +
			"\nFROM (SELECT u.at, least(u.at, " + arg(plan.AsOf) + "::timestamptz) AS bucket FROM unnest(" + arg(edges) + "::timestamptz[]) AS u(at)) AS edge" +
			"\nLEFT JOIN " + joined + " ON " + strings.Join(on, "\n  AND ") +
			"\nGROUP BY " + strings.Join(group, ", ")
		return sql, args
	}

	// Compare via full Execute (handles zero-fill and NULL-dim dropping) AND verify
	// exact values on both ungrouped and grouped queries with clamped trailing edges.
	svc := NewService(env.db)
	queries := []Query{
		{Measures: []string{"open_incidents"}, By: []string{"time"}, Grain: "day", Range: &QueryRange{From: "2026-06-10", To: "2026-06-15"}},
		{Measures: []string{"open_incidents"}, By: []string{"time", "incident_group", "needs_person"}, Grain: "day", Range: &QueryRange{From: "2026-06-10", To: "2026-06-15"}},
		{Measures: []string{"open_incidents"}, By: []string{"severity"}, Filters: map[string][]string{"severity": {"high", "medium"}}, Range: &QueryRange{From: "2026-06-10", To: "2026-06-15"}},
		{Measures: []string{"verification_pressure", "verification_pressure_age_seconds"}, By: []string{"time"}, Grain: "day", Range: &QueryRange{From: "2026-06-10", To: "2026-06-15"}},
		{Measures: []string{"verification_pressure", "verification_pressure_age_seconds"}, By: []string{"time", "rail", "psp"}, Grain: "day", Range: &QueryRange{From: "2026-06-10", To: "2026-06-15"}},
		{Measures: []string{"verification_pressure"}, By: []string{"time", "rail"}, Grain: "day", Range: &QueryRange{From: "2026-06-10", To: "2026-06-15"}},
	}
	for i, q := range queries {
		plan, verr := ValidateAt(&q, asOf)
		require.Nil(t, verr, "q[%d]", i)
		gotRes, err := svc.Execute(env.mctx, plan)
		require.NoError(t, err, "q[%d]", i)

		// Also execute legacy SQL through scanStmt/zeroFill/assemble for 100% end-to-end parity.
		var leaves []*Measure
		for _, m := range plan.Measures {
			leaves = append(leaves, m)
		}
		fam := leaves[0].Family
		legSQL, legArgs := legacySnapshot(plan, fam, leaves)
		legRewritten, err := sqlschema.Rewrite(legSQL, env.schema)
		require.NoError(t, err)
		legStmt := stmt{family: fam, sql: legRewritten, args: legArgs, leaves: leaves, hasTime: true, snapshot: true, atEnd: plan.HasTime}
		groups := map[string]*group{}
		err = env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			return scanStmt(ctx, tx, plan, legStmt, groups)
		})
		require.NoError(t, err, "legacy q[%d]", i)
		zeroFill(plan, groups)
		reg, err := svc.moneyRegistry(env.mctx, plan, groups)
		require.NoError(t, err)
		wantRows, err := assemble(plan, groups, reg)
		require.NoError(t, err)
		require.ElementsMatch(t, wantRows, gotRes.Rows, "snapshot parity mismatch on q[%d]: %+v", i, q)
	}

	// Verify sub-microsecond timestamps collapse into strictly ascending
	// microsecond-aligned buckets for PostgreSQL width_bucket.
	subUsEdges := []time.Time{
		base.Add(100 * time.Nanosecond),
		base.Add(500 * time.Nanosecond),
		base.Add(time.Microsecond + 200*time.Nanosecond),
		base.Add(2 * time.Microsecond),
	}
	subUsAsOf := base.Add(time.Microsecond + 900*time.Nanosecond)
	gotBuckets, gotKeys, ok := clampedSnapshotBuckets(subUsEdges, subUsAsOf)
	require.True(t, ok)
	wantBuckets := []time.Time{base, base.Add(time.Microsecond)}
	require.Len(t, gotBuckets, len(wantBuckets))
	for i := range wantBuckets {
		require.True(t, wantBuckets[i].Equal(gotBuckets[i]), "bucket %d: want %v got %v", i, wantBuckets[i], gotBuckets[i])
	}
	require.Equal(t, []int32{1, 1, 2, 2}, gotKeys)
}

func TestPerfParityRevenueSQL(t *testing.T) {
	env := newParityEnv(t)
	base := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	from := base
	to := base.Add(30 * 24 * time.Hour)
	edges := []time.Time{base, base.Add(10 * 24 * time.Hour), base.Add(20 * 24 * time.Hour), to}

	// Seed grants with multiple wallet_transactions (including identical created_at
	// tie-breaking by id, out-of-order occurred_at, refunds, order_line spends),
	// usage invoices + payments + dispute_reversal with receivable_change_at in
	// window while occurred_at < from, and NULL receivable_change_at.
	var invFiat, invUnit, invUsage, payFiat, payUsage, payUsageRev uuid.UUID
	err := env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
		invFiat, invUnit, invUsage = uuid.New(), uuid.New(), uuid.New()
		payFiat, payUsage, payUsageRev = uuid.New(), uuid.New(), uuid.New()
		_, err := tx.Exec(ctx, `INSERT INTO `+env.schema+`.credit_balances (merchant_id, customer_id, currency, balance, opened_at)
			VALUES ($1, $2, 'USD', 450, $3), ($1, $2, 'EUR', 200, $3)`, env.mid.UUID(), env.custA, base.Add(-48*time.Hour))
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+env.schema+`.receivables (merchant_id, customer_id, currency, amount_due)
			VALUES ($1, $2, 'USD', 800)`, env.mid.UUID(), env.custA)
		require.NoError(t, err)

		_, err = tx.Exec(ctx, `INSERT INTO `+env.schema+`.invoices
			(merchant_id, id, customer_id, psp_id, origin, status, currency, subtotal, total, number, payment_status, collection_method, collection_owner, dunning_declines, dunning_transient_declines, finalized_at, completed_at, period_starts_at, period_ends_at, due_at, amount_paid, tax, billing_contacts)
			VALUES ($1, $2, $5, $6, 'merchant', 'paid', 'USD', 1000, 1000, 1, 'succeeded', 'charge_automatically', 'provider', NULL, NULL, $7, $7, NULL, NULL, NULL, NULL, NULL, NULL),
			       ($1, $3, $5, $6, 'merchant', 'paid', 'CRED', 500, 500, 2, 'succeeded', 'charge_automatically', 'engine', 0, 0, $7, $7, NULL, NULL, NULL, NULL, NULL, NULL),
			       ($1, $4, $5, $6, 'usage', 'paid', 'USD', 600, 600, 3, 'succeeded', 'charge_automatically', 'engine', 0, 0, $8, $8, $9, $8, $8, 600, '{}'::jsonb, '[]'::jsonb)`,
			env.mid.UUID(), invFiat, invUnit, invUsage, env.custA, env.pspID, base.Add(2*24*time.Hour), base.Add(-5*24*time.Hour), base.Add(-35*24*time.Hour))
		require.NoError(t, err)
		lineUnit := uuid.New()
		_, err = tx.Exec(ctx, `INSERT INTO `+env.schema+`.invoice_lines
			(merchant_id, id, invoice_id, customer_id, product_id, ownership, position, description, quantity, unit_amount, amount, service_starts_at, service_ends_at)
			VALUES ($1, $5, $2, $9, $4, 'consumable', 0, 'fiat', 1, 1000, 1000, $6, $7),
			       ($1, $8, $3, $9, $4, 'consumable', 0, 'unit', 1, 500, 500, $6, $7)`,
			env.mid.UUID(), invFiat, invUnit, env.prodA, uuid.New(), base.Add(2*24*time.Hour), base.Add(32*24*time.Hour), lineUnit, env.custA)
		require.NoError(t, err)

		payFiatRev := uuid.New()
		payUsageCB := uuid.New()
		payUsageWinNull := uuid.New()
		payUsageWinAfter := uuid.New()
		payUsageOver := uuid.New()
		_, err = tx.Exec(ctx, `INSERT INTO `+env.schema+`.payments
			(merchant_id, id, customer_id, psp_id, invoice_id, channel, rail, transaction_id, amount, currency, occurred_at, created_at)
			VALUES ($1, $2, $5, $6, $3, 'rail', 'stripe', 'tx-f1', 1000, 'USD', $7, $7),
			       ($1, $4, $5, $6, $8, 'rail', 'stripe', 'tx-u1', 600, 'USD', $9, $9)`,
			env.mid.UUID(), payFiat, invFiat, payUsage, env.custA, env.pspID, base.Add(2*24*time.Hour), invUsage, base.Add(-5*24*time.Hour))
		require.NoError(t, err)
		// Fiat refund + usage chargeback + usage dispute_reversal whose occurred_at < from
		// but receivable_change_at is inside [from, to) + dispute_reversal with NULL
		// receivable_change_at + dispute_reversal whose receivable_change_at >= to!
		_, err = tx.Exec(ctx, `INSERT INTO `+env.schema+`.payments
			(merchant_id, id, customer_id, psp_id, invoice_id, channel, rail, transaction_id, amount, currency, occurred_at, created_at, reversal_kind, refunded_payment_id, status, receivable_change, receivable_change_at, refund_reason, metadata)
			VALUES ($1, $2, $7, $8, $9, 'rail', 'stripe', 'tx-fr1', -200, 'USD', $11, $11, 'refund', $10, 'succeeded', NULL, NULL, 'requested_by_customer', '{}'::jsonb),
			       ($1, $3, $7, $8, $12, 'rail', 'stripe', 'tx-ucb', -600, 'USD', $13, $13, 'chargeback', $14, 'succeeded', 600, $13, NULL, '{}'::jsonb),
			       ($1, $4, $7, $8, $12, 'rail', 'stripe', 'tx-uwin', 600, 'USD', $15, $15, 'dispute_reversal', $14, 'succeeded', -600, $16, NULL, '{}'::jsonb),
			       ($1, $5, $7, $8, $12, 'rail', 'stripe', 'tx-uwin2', 100, 'USD', $17, $17, 'dispute_reversal', $14, 'succeeded', NULL, NULL, NULL, '{}'::jsonb),
			       ($1, $6, $7, $8, $12, 'rail', 'stripe', 'tx-uwin3', 50, 'USD', $17, $17, 'dispute_reversal', $14, 'succeeded', -50, $18, NULL, '{}'::jsonb)`,
			env.mid.UUID(), payFiatRev, payUsageCB, payUsageRev, payUsageWinNull, payUsageWinAfter,
			env.custA, env.pspID, invFiat, payFiat, base.Add(8*24*time.Hour),
			invUsage, base.Add(-3*24*time.Hour), payUsage,
			base.Add(-2*24*time.Hour), base.Add(5*24*time.Hour), base.Add(6*24*time.Hour), to.Add(24*time.Hour))
		require.NoError(t, err)
		// Overpayment refund linked to payUsageRev.
		_, err = tx.Exec(ctx, `INSERT INTO `+env.schema+`.payments
			(merchant_id, id, customer_id, psp_id, invoice_id, channel, rail, transaction_id, amount, currency, occurred_at, created_at, reversal_kind, refunded_payment_id, status, refund_reason, metadata)
			VALUES ($1, $2, $3, $4, $5, 'rail', 'stripe', 'tx-over', -50, 'USD', $6, $6, 'refund', $7, 'succeeded', 'overpayment', jsonb_build_object('overpayment_of', $8::text, 'overpayment_excess', 50))`,
			env.mid.UUID(), payUsageOver, env.custA, env.pspID, invUsage, base.Add(7*24*time.Hour), payUsage, payUsageRev)
		require.NoError(t, err)

		// Wallet grant tied to payFiat + multiple wallet_transactions including same created_at.
		g1 := uuid.New()
		_, err = tx.Exec(ctx, `INSERT INTO `+env.schema+`.credit_grants
			(merchant_id, id, customer_id, currency, unit_scale, amount, remaining, priority, funding_source, paid_amount, paid_currency, payment_id, source, invoker, effective_at)
			VALUES ($1, $2, $3, 'USD', 2, 1000, 450, 1, 'purchase', 800, 'USD', $4, 'purchase', 'sys', $5)`,
			env.mid.UUID(), g1, env.custA, payFiat, base.Add(2*24*time.Hour))
		require.NoError(t, err)

		tieTime := base.Add(5 * 24 * time.Hour)
		txRows := []struct {
			typ     string
			amt     int64
			inv     *uuid.UUID
			pay     *uuid.UUID
			op      string
			src     string
			srcID   string
			occ, cr time.Time
		}{
			{"deposit", 1000, nil, &payFiat, "op0", "purchase", "s0", base.Add(2 * 24 * time.Hour), base.Add(2 * 24 * time.Hour)},
			{"spend", -150, &invUnit, nil, "op1", "order_line", lineUnit.String(), tieTime, tieTime},
			{"spend", -100, &invUnit, nil, "op2", "order_line", lineUnit.String(), tieTime.Add(time.Hour), tieTime}, // same created_at!
			{"refund", -200, nil, &payFiatRev, "op3", "refund", "s3", base.Add(8 * 24 * time.Hour), base.Add(8 * 24 * time.Hour)},
			{"spend", -100, nil, nil, "op4", "usage", "s4", base.Add(20 * 24 * time.Hour), base.Add(19 * 24 * time.Hour)}, // occurred_at == edges[2]
		}
		for _, r := range txRows {
			_, err := tx.Exec(ctx, `INSERT INTO `+env.schema+`.credit_transactions
				(merchant_id, customer_id, currency, type, grant_id, invoice_id, payment_id, amount, ending_balance, operation, source, source_id, occurred_at, created_at)
				VALUES ($1, $2, 'USD', $3, $4, $5, $6, $7, 0, $8, $9, $10, $11, $12)`,
				env.mid.UUID(), env.custA, r.typ, g1, r.inv, r.pay, r.amt, r.op, r.src, r.srcID, r.occ, r.cr)
			require.NoError(t, err)
		}
		return nil
	})
	require.NoError(t, err)

	// 1. revenueMovesSQL parity vs legacy correlated subquery.
	legacyMovesSQL := `SELECT x.type, x.currency, x.amount, x.occurred_at, COALESCE(xi.origin <> 'usage', false),
       COALESCE(xi.origin = 'usage', false), x.operation = 'usage_posting',
       ` + grantPaid + `, COALESCE(g.paid_currency, g.currency), g.amount, g.source, COALESCE('prod_' || g.product_id::text, ''),
       COALESCE((SELECT sum(y.amount) FROM billing.credit_transactions y
        WHERE y.merchant_id = x.merchant_id AND y.grant_id = x.grant_id AND (y.created_at, y.id) < (x.created_at, x.id)), 0)::bigint
FROM billing.credit_transactions x
LEFT JOIN billing.invoices xi ON xi.merchant_id = x.merchant_id AND xi.id = x.invoice_id
JOIN billing.credit_grants g ON g.merchant_id = x.merchant_id AND g.id = x.grant_id
` + grantOrigin + `
WHERE x.merchant_id = $1 AND x.occurred_at >= $2 AND x.occurred_at < $3`
	require.Equal(t,
		env.queryCanonicalRows(t, legacyMovesSQL, env.mid.UUID(), from, to),
		env.queryCanonicalRows(t, revenueMovesSQL, env.mid.UUID(), from, to),
		"revenueMovesSQL parity mismatch")

	// 2. revenueCreditSQL parity vs legacy correlated subquery.
	legacyCreditSQL := revenueScope + `SELECT g.payment_id, g.paid_amount, g.amount, x.payment_id, x.amount,
       (SELECT COALESCE(sum(y.amount), 0) FROM billing.credit_transactions y
        WHERE y.merchant_id = x.merchant_id AND y.grant_id = x.grant_id AND (y.created_at, y.id) < (x.created_at, x.id))::bigint
FROM bills b
JOIN billing.payments p ON p.merchant_id = b.merchant_id AND p.invoice_id = b.id
JOIN billing.credit_grants g ON g.merchant_id = p.merchant_id AND g.payment_id = p.id AND g.funding_source IN ('purchase', 'recurring')
LEFT JOIN LATERAL (
    SELECT x.merchant_id, x.grant_id, x.payment_id, x.amount, x.created_at, x.id FROM billing.credit_transactions x
    JOIN billing.payments r ON r.merchant_id = x.merchant_id AND r.id = x.payment_id
    WHERE x.merchant_id = g.merchant_id AND x.grant_id = g.id AND x.type = 'refund' AND r.refunded_payment_id = g.payment_id
) x ON true`
	require.Equal(t,
		env.queryCanonicalRows(t, legacyCreditSQL, env.mid.UUID(), from, from, to),
		env.queryCanonicalRows(t, revenueCreditSQL, env.mid.UUID(), []uuid.UUID{payFiat}),
		"revenueCreditSQL parity mismatch")

	// 3. revenueUnitSQL parity vs legacy correlated subquery.
	legacyUnitSQL := revenueScope + `SELECT x.invoice_id, x.source_id, x.amount, x.occurred_at, ` + grantPaid + `, COALESCE(g.paid_currency, g.currency), g.amount, g.source,
       (SELECT COALESCE(sum(y.amount), 0) FROM billing.credit_transactions y
        WHERE y.merchant_id = x.merchant_id AND y.grant_id = x.grant_id AND (y.created_at, y.id) < (x.created_at, x.id))::bigint
FROM bills b
JOIN billing.credit_transactions x ON x.merchant_id = b.merchant_id AND x.invoice_id = b.id AND x.type = 'spend' AND x.amount < 0 AND x.source = 'order_line'
JOIN billing.credit_grants g ON g.merchant_id = x.merchant_id AND g.id = x.grant_id
` + grantOrigin + `
ORDER BY x.created_at, x.id`
	require.Equal(t,
		env.queryCanonicalRows(t, legacyUnitSQL, env.mid.UUID(), from, from, to),
		env.queryCanonicalRows(t, revenueUnitSQL, env.mid.UUID(), []uuid.UUID{invUnit}),
		"revenueUnitSQL parity mismatch")

	// 4. revenueHeldSQL parity vs legacy LATERAL.
	legacyHeldSQL := `SELECT e.edge, b.currency, (b.amount - COALESCE(f.amount, 0))::bigint
FROM unnest($2::timestamptz[]) AS e(edge)
CROSS JOIN (SELECT currency, sum(balance)::bigint AS amount FROM billing.credit_balances
    WHERE merchant_id = $1 AND opened_at IS NOT NULL GROUP BY currency) b
LEFT JOIN LATERAL (SELECT sum(x.amount)::bigint AS amount
    FROM billing.credit_transactions x
    WHERE x.merchant_id = $1 AND x.occurred_at >= e.edge AND x.currency = b.currency) f ON true`
	require.Equal(t,
		env.queryCanonicalRows(t, legacyHeldSQL, env.mid.UUID(), edges),
		env.queryCanonicalRows(t, revenueHeldSQL, env.mid.UUID(), edges, edges[0]),
		"revenueHeldSQL parity mismatch")

	// 5. revenueUsageReversalsSQL parity vs legacy CASE GREATEST.
	legacyReversalsSQL := `WITH hit AS (
    SELECT DISTINCT r.refunded_payment_id AS id FROM billing.payments r
    JOIN billing.invoices i ON i.merchant_id = r.merchant_id AND i.id = r.invoice_id AND i.origin = 'usage'
    WHERE r.merchant_id = $1 AND r.refunded_payment_id IS NOT NULL AND ` + reversalAt + ` >= $2 AND ` + reversalAt + ` < $3
)
SELECT r.refunded_payment_id, r.id, r.currency, r.reversal_kind, r.amount, ` + reversalAt + `, abs(COALESCE(r.receivable_change, 0))::bigint, COALESCE(r.recovery_held, 0)::bigint,
       COALESCE(r.refund_reason, ''), COALESCE(r.metadata ->> 'overpayment_of' = sale.id::text, false), sale.amount, COALESCE(-sale.receivable_change, 0)::bigint,
       CASE WHEN r.reversal_kind = 'dispute_reversal' AND r.amount > 0 THEN
       (SELECT COALESCE(sum((o.metadata ->> 'overpayment_excess')::bigint), 0) FROM billing.payments o
        WHERE o.merchant_id = $1 AND o.refund_reason = 'overpayment'
          AND o.metadata ->> 'overpayment_of' = r.id::text AND o.status IS DISTINCT FROM 'failed' AND o.deleted_at IS NULL)
       ELSE 0 END::bigint
FROM hit JOIN billing.payments r ON r.merchant_id = $1 AND r.refunded_payment_id = hit.id
JOIN billing.payments sale ON sale.merchant_id = r.merchant_id AND sale.id = hit.id
WHERE r.reversal_kind IS NOT NULL AND r.status = 'succeeded' AND r.deleted_at IS NULL AND r.amount <> 0
  AND (r.reversal_kind = 'refund' OR r.receivable_change IS NOT NULL)
ORDER BY r.refunded_payment_id, GREATEST(r.created_at, r.occurred_at), r.reversal_kind = 'dispute_reversal', r.id`
	require.Equal(t,
		env.queryCanonicalRows(t, legacyReversalsSQL, env.mid.UUID(), from, to),
		env.queryCanonicalRows(t, revenueUsageReversalsSQL, env.mid.UUID(), from, to),
		"revenueUsageReversalsSQL parity mismatch")

	// 6. revenueReceivableSQL parity vs legacy range join.
	legacyReceivableSQL := `WITH moves AS (
    SELECT i.currency, p.amount, ` + usageLineAt + ` AS at
    FROM billing.usage_line_postings p
    JOIN billing.invoice_lines l ON l.merchant_id = p.merchant_id AND l.id = p.line_id
    JOIN billing.invoices i ON i.merchant_id = l.merchant_id AND i.id = l.invoice_id AND i.origin = 'usage'
    LEFT JOIN billing.payments src ON src.merchant_id = p.merchant_id AND src.id = p.adjustment_payment_id
    WHERE p.merchant_id = $1 AND p.posted_at >= $3 AND (l.source IS DISTINCT FROM 'chargeback' OR src.reversal_kind = 'refund')
    UNION ALL
    SELECT x.currency, x.amount, x.occurred_at FROM billing.credit_transactions x
    JOIN billing.invoices i ON i.merchant_id = x.merchant_id AND i.id = x.invoice_id AND i.origin = 'usage'
    WHERE x.merchant_id = $1 AND x.occurred_at >= $3 AND x.type = 'spend'
    UNION ALL
    SELECT r.currency, r.receivable_change, ` + reversalAt + ` FROM billing.payments r
    WHERE r.merchant_id = $1 AND ` + reversalAt + ` >= $3 AND r.receivable_change IS NOT NULL AND r.receivable_change <> 0
    UNION ALL
    SELECT i.currency, -(i.total - i.amount_paid - i.credited_amount), i.voided_at FROM billing.invoices i
    WHERE i.merchant_id = $1 AND i.voided_at >= $3 AND i.origin = 'usage' AND i.status = 'void' AND i.total > i.amount_paid + i.credited_amount
    UNION ALL
    SELECT cn.currency, -cn.applied_to_invoice_amount, cn.issued_at FROM billing.credit_notes cn
    JOIN billing.invoices i ON i.merchant_id = cn.merchant_id AND i.id = cn.invoice_id AND i.origin = 'usage'
    WHERE cn.merchant_id = $1 AND cn.issued_at >= $3 AND cn.applied_to_invoice_amount > 0
)
SELECT e.edge, b.currency, (b.due - COALESCE(sum(m.amount), 0))::bigint
FROM unnest($2::timestamptz[]) AS e(edge)
CROSS JOIN (SELECT currency, sum(amount_due)::bigint AS due FROM billing.receivables WHERE merchant_id = $1 GROUP BY currency) b
LEFT JOIN moves m ON m.currency = b.currency AND m.at >= e.edge
GROUP BY e.edge, b.currency, b.due`
	require.Equal(t,
		env.queryCanonicalRows(t, legacyReceivableSQL, env.mid.UUID(), edges, edges[0]),
		env.queryCanonicalRows(t, revenueReceivableSQL, env.mid.UUID(), edges, edges[0]),
		"revenueReceivableSQL parity mismatch")
}

func TestPerfParityCohortAndRenewalsAndCheckout(t *testing.T) {
	env := newParityEnv(t)
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	ny, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)

	// Seed MRR log entries across 4 months (with empty gap month, expansion,
	// churn, multi-currency, multi-product) + active subscription with live
	// price migration + payment attempts with valid UUID and non-UUID purchase_target.
	err = env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
		subA, subB := uuid.New(), uuid.New()
		_, err := tx.Exec(ctx, `INSERT INTO `+env.schema+`.subscriptions
			(merchant_id, id, customer_id, psp_id, product_id, price_id, status, rail, collection_policy, card_subscription, started_at, current_period_ends_at, created_at)
			VALUES ($1, $2, $4, $6, $7, $9, 'active', 'stripe', 'engine', true, $11, $12, $11),
			       ($1, $3, $5, $6, $8, $10, 'active', 'stripe', 'engine', true, $11, $13, $11)`,
			env.mid.UUID(), subA, subB, env.custA, env.custB, env.pspID, env.prodA, env.prodB, env.priceA, env.priceC,
			time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC), now.Add(10*24*time.Hour), now.Add(5*24*time.Hour))
		require.NoError(t, err)
		itemA, itemB := uuid.New(), uuid.New()
		_, err = tx.Exec(ctx, `INSERT INTO `+env.schema+`.subscription_items
			(merchant_id, id, subscription_id, customer_id, product_id, price_id, quantity, is_primary)
			VALUES ($1, $10, $2, $4, $6, $8, 2, true),
			       ($1, $11, $3, $5, $7, $9, 1, true)`,
			env.mid.UUID(), subA, subB, env.custA, env.custB, env.prodA, env.prodB, env.priceA, env.priceC, itemA, itemB)
		require.NoError(t, err)
		// Live price migration moving priceA -> priceB effective 40 days from now.
		_, err = tx.Exec(ctx, `INSERT INTO `+env.schema+`.price_migrations
			(merchant_id, from_price_id, to_price_id, unit_mrr, effective_at, notice_ends_at, acknowledged_short_notice, created_at)
			VALUES ($1, $2, $3, 3500, $4, $4, false, $5)`,
			env.mid.UUID(), env.priceA, env.priceB, now.Add(40*24*time.Hour), now.Add(-5*24*time.Hour))
		require.NoError(t, err)

		// Seed subscription changes and rebuild MRR projection for cohort & mrr_now:
		// Jan cohort: custA starts 2000 USD in Jan, no movement in Feb (gap!), expands seats 1->2 in Mar (4000 USD), stays active on priceA (for price_migrations).
		_, err = tx.Exec(ctx, `INSERT INTO `+env.schema+`.subscription_changes
			(merchant_id, id, subscription_id, kind, from_price_id, to_price_id, from_quantity, to_quantity, origin, occurred_at)
			VALUES ($1, $2, $3, 'price', $4, $4, 1, 2, 'customer', $5)`,
			env.mid.UUID(), uuid.Must(uuid.NewV7()), subA, env.priceA, time.Date(2026, 3, 20, 5, 0, 0, 0, time.UTC))
		require.NoError(t, err)
		// Feb cohort: custB starts 1500 EUR in Feb, churns in Apr.
		_, err = tx.Exec(ctx, `UPDATE `+env.schema+`.subscriptions
			SET started_at = $3, status = 'ended', end_reason = 'user', canceled_at = $4, ended_at = $4, updated_at = $4
			WHERE merchant_id = $1 AND id = $2`,
			env.mid.UUID(), subB, time.Date(2026, 2, 10, 5, 0, 0, 0, time.UTC), time.Date(2026, 4, 10, 5, 0, 0, 0, time.UTC))
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+env.schema+`.subscription_changes
			(merchant_id, id, subscription_id, kind, from_status, to_status, end_reason, cancel_action, to_canceled_at, to_ended_at, origin, occurred_at)
			VALUES ($1, $2, $3, 'status', 'active', 'ended', 'user', 'decided', $4, $4, 'customer', $4)`,
			env.mid.UUID(), uuid.Must(uuid.NewV7()), subB, time.Date(2026, 4, 10, 5, 0, 0, 0, time.UTC))
		require.NoError(t, err)
		_, err = mrrhistory.RebuildMerchantMRRInTx(ctx, env.db.NewWithPgxTx(tx).Gen(ctx), env.mid.UUID())
		require.NoError(t, err)

		// Seed payment_attempts for cardAttempts (valid UUID purchase_target,
		// non-UUID purchase_target, uppercase UUID purchase_target, subscription_id,
		// invoice_lines fallback).
		inv := uuid.New()
		_, err = tx.Exec(ctx, `INSERT INTO `+env.schema+`.invoices
			(merchant_id, id, customer_id, psp_id, origin, status, currency, subtotal, total, number, payment_status, collection_method, collection_owner, finalized_at, completed_at)
			VALUES ($1, $2, $3, $4, 'merchant', 'paid', 'USD', 2000, 2000, 50, 'succeeded', 'charge_automatically', 'provider', $5, $5)`,
			env.mid.UUID(), inv, env.custA, env.pspID, now.Add(-2*time.Hour))
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+env.schema+`.invoice_lines
			(merchant_id, id, invoice_id, customer_id, product_id, ownership, position, description, quantity, unit_amount, amount)
			VALUES ($1, $2, $3, $4, $5, 'consumable', 0, 'l0', 1, 2000, 2000)`, env.mid.UUID(), uuid.New(), inv, env.custA, env.prodB)
		require.NoError(t, err)

		insertAttempt := func(cust uuid.UUID, outcome string, declineCause *string, subID, invID *uuid.UUID, purchaseID *uuid.UUID, purchaseTarget *string, at time.Time) {
			var reason, action *string
			if declineCause != nil {
				r, a := "do_not_honor", "retry"
				reason, action = &r, &a
			}
			_, err := tx.Exec(ctx, `INSERT INTO `+env.schema+`.payment_attempts
				(merchant_id, customer_id, psp_id, rail, kind, owner, card_entry, source, observed_via, amount, currency, attempted_at, step, outcome, decline_cause, reason, action, subscription_id, invoice_id, purchase_id, purchase_target)
				VALUES ($1, $2, $3, 'stripe', 'initial', 'engine', 'new', 'openrails', 'response', 2000, 'USD', $4, 'charge', $5, $6, $7, $8, $9, $10, $11, $12)`,
				env.mid.UUID(), cust, env.pspID, at, outcome, declineCause, reason, action, subID, invID, purchaseID, purchaseTarget)
			require.NoError(t, err)
		}
		dc := "issuer"
		p1, p2, p3 := uuid.New(), uuid.New(), uuid.New()
		tValid := env.priceA.String()
		tNonUUID := "not-a-uuid-target"
		tUpperUUID := strings.ToUpper(env.priceA.String())
		insertAttempt(env.custA, "approved", nil, nil, nil, &p1, &tValid, now.Add(-3*time.Hour))
		insertAttempt(env.custA, "declined", &dc, nil, &inv, &p2, &tNonUUID, now.Add(-2*time.Hour))
		insertAttempt(env.custB, "declined", &dc, nil, &inv, &p3, &tUpperUUID, now.Add(-1*time.Hour))
		insertAttempt(env.custB, "approved", nil, &subA, nil, nil, nil, now.Add(-30*time.Minute))
		return nil
	})
	require.NoError(t, err)

	// 1. compileCohort parity vs legacy generate_series(0, 1200) + correlated subqueries.
	for _, q := range []Query{
		{Measures: []string{"cohort_retention"}, By: []string{"cohort", "months_since_start", "basis"}, Range: &QueryRange{From: "2026-01-01", To: "2026-06-01"}},
		{Measures: []string{"cohort_retention"}, By: []string{"cohort", "months_since_start", "product_id"}, Filters: map[string][]string{"months_since_start": {"0", "2"}}, Range: &QueryRange{From: "2026-01-01", To: "2026-06-01"}},
	} {
		plan, verr := ValidateIn(&q, now, ny)
		require.Nil(t, verr)
		newStmts, err := Statements(plan, env.mid.UUID())
		require.NoError(t, err)
		require.Len(t, newStmts, 1)

		// Build legacy cohort SQL with generate_series(0, 1200) + correlated scalar subqueries.
		b := &binder{}
		zoneArg := b.arg(plan.zone().String())
		mArg, fromArg, toArg, asOfArg := b.arg(env.mid.UUID()), b.arg(plan.From), b.arg(plan.To), b.arg(plan.AsOf)
		source, sc, groupF, groupA, u := "mrr_mv", productScope{}, "1, 2, 3", "1, 2", ""
		if byProducts(plan) {
			source, sc = "lm", bindProducts(plan, b)
			if sc.by != "" {
				groupF, groupA, u = "1, 2, 3, 4", "1, 2, 3", ", product"
			}
		}
		basis, bases := `'subscribers'`, `(VALUES ('subscribers'))`
		if slices.Contains(plan.Dims, "basis") || plan.Filters["basis"] != nil {
			bases, basis = `(VALUES ('subscribers'), ('mrr'))`, "b.basis"
		}
		var filters, sel []string
		for _, d := range sortedFilterDims(plan.Filters) {
			if d == "product_id" || d == "product_group" {
				continue
			}
			col := map[string]string{"currency": "g.currency", "cohort": "g.cohort_label", "months_since_start": "g.n::text", "basis": "b.basis"}[d]
			filters = append(filters, fmt.Sprintf("%s = ANY(%s)", col, b.arg(plan.Filters[d])))
		}
		for _, d := range plan.Dims {
			col := map[string]string{"currency": "g.currency", "cohort": "g.cohort_label", "months_since_start": "g.n::text", "basis": basis, "product_id": "g.product", "product_group": "g.product"}[d]
			sel = append(sel, col+" AS dim_"+d)
		}
		valFn := func(through string) string {
			return `(SELECT COALESCE(SUM(CASE WHEN ` + basis + ` = 'mrr' THEN f.amount ELSE f.logos END), 0)::bigint FROM f WHERE f.currency = g.currency AND f.cohort = g.cohort` + sc.same("f", "g") + ` AND f.month <= ` + through + `)`
		}
		sel = append(sel, valFn("g.month")+" AS m_cohort_value", "CASE WHEN "+basis+" = 'mrr' THEN "+valFn("g.cohort")+" ELSE COALESCE((SELECT a.members FROM a WHERE a.currency = g.currency AND a.cohort = g.cohort"+sc.same("a", "g")+"), 0) END AS m_cohort_size")
		with := ""
		if source == "lm" {
			with = "lm AS MATERIALIZED (\n" + lineMovements(sc, mArg, toArg, asOfArg) + "\n), "
		}
		legSQL := `WITH ` + with + `f AS (
	SELECT m.currency` + sc.unit("m") + `, date_trunc('month', m.cohort_at, ` + zoneArg + `) AS cohort, date_trunc('month', m.occurred_at, ` + zoneArg + `) AS month,
	       SUM(m.logo_delta)::bigint AS logos, SUM(m.delta)::bigint AS amount
	FROM ` + source + ` m
	WHERE m.merchant_id = ` + mArg + ` AND m.cohort_at >= ` + fromArg + ` AND m.cohort_at < ` + toArg + ` AND m.occurred_at < ` + toArg + ` AND m.occurred_at <= ` + asOfArg + `
	GROUP BY ` + groupF + `
), a AS (
	SELECT m.currency` + sc.unit("m") + `, date_trunc('month', m.cohort_at, ` + zoneArg + `) AS cohort, count(DISTINCT m.customer_id)::bigint AS members
	FROM ` + source + ` m
	WHERE m.merchant_id = ` + mArg + ` AND m.cohort_at >= ` + fromArg + ` AND m.cohort_at < ` + toArg + ` AND m.occurred_at <= ` + asOfArg + `
	GROUP BY ` + groupA + `
), g AS (
	SELECT k.currency` + sc.unit("k") + `, k.cohort, to_char(k.cohort AT TIME ZONE ` + zoneArg + `, 'YYYY-MM') AS cohort_label, mm.n,
	       ((k.cohort AT TIME ZONE ` + zoneArg + `) + make_interval(months => mm.n)) AT TIME ZONE ` + zoneArg + ` AS month
	FROM (SELECT currency` + u + `, cohort FROM f UNION SELECT currency` + u + `, cohort FROM a) k
	CROSS JOIN LATERAL generate_series(0, 1200) mm(n)
	WHERE ((k.cohort AT TIME ZONE ` + zoneArg + `) + make_interval(months => mm.n)) AT TIME ZONE ` + zoneArg + ` < ` + toArg + `
)
SELECT ` + strings.Join(sel, ",\n       ") + `
FROM g CROSS JOIN ` + bases + ` b(basis)`
		if len(filters) > 0 {
			legSQL += "\nWHERE " + strings.Join(filters, " AND ")
		}
		legStmt := withMRRProjection(stmt{sql: legSQL, args: b.args}, env.mid.UUID(), plan.AsOf)
		require.Equal(t,
			env.queryCanonicalRows(t, legStmt.sql, legStmt.args...),
			env.queryCanonicalRows(t, newStmts[0].SQL, newStmts[0].Args...),
			"cohort parity mismatch for %+v", q)
	}

	// 2. renewalsFrom parity vs legacy LATERAL MigrationMoveOfS.
	renPlan, verr := ValidateAt(&Query{
		Measures: []string{"renewals_due"},
		By:       []string{"time", "currency", "price_id"},
		Grain:    "month",
		Range:    &QueryRange{Next: "6m"},
	}, now)
	require.Nil(t, verr)
	newRen, err := Statements(renPlan, env.mid.UUID())
	require.NoError(t, err)
	require.Len(t, newRen, 1)
	require.Contains(t, newRen[0].SQL, "renewal_migration_moves AS MATERIALIZED")

	legacyRenSpec := families[FamRenewalsDue]
	legacyRenSpec.With = ""
	legacyRenSpec.From = strings.Replace(renewalsFrom,
		"LEFT JOIN renewal_migration_moves mv ON si.is_primary AND mv.subscription_id = s.id AND mv.effective_at <= d.due_at",
		"LEFT JOIN LATERAL "+mrrhistory.MigrationMoveOfS+" mv ON si.is_primary AND mv.effective_at <= d.due_at", 1)
	legRenSt, err := compileFlow(renPlan, env.mid.UUID(), FamRenewalsDue, legacyRenSpec, []*Measure{measureByName["renewals_due"]})
	require.NoError(t, err)
	legRenSt = withMRRProjection(legRenSt, env.mid.UUID(), renPlan.AsOf)
	require.Equal(t,
		env.queryCanonicalRows(t, legRenSt.sql, legRenSt.args...),
		env.queryCanonicalRows(t, newRen[0].SQL, newRen[0].Args...),
		"renewals_due parity mismatch")

	// 3. cardAttempts: verify product joins omitted when !byProducts, and exact
	// parity (including non-UUID / uppercase UUID purchase_target) when byProducts!
	noProdPlan, verr := ValidateAt(&Query{Measures: []string{"failed_first_payments"}, By: []string{"decline_cause"}, Range: &QueryRange{Last: "1d"}}, now)
	require.Nil(t, verr)
	noProdStmts, err := Statements(noProdPlan, env.mid.UUID())
	require.NoError(t, err)
	require.Len(t, noProdStmts, 1)
	require.NotContains(t, noProdStmts[0].SQL, "billing.prices")
	require.NotContains(t, noProdStmts[0].SQL, "billing.invoice_lines")
	require.NotContains(t, noProdStmts[0].SQL, "billing.checkout_session_lines")

	withProdPlan, verr := ValidateAt(&Query{Measures: []string{"failed_first_payments"}, By: []string{"product_id", "decline_cause"}, Range: &QueryRange{Last: "1d"}}, now)
	require.Nil(t, verr)
	withProdStmts, err := Statements(withProdPlan, env.mid.UUID())
	require.NoError(t, err)
	require.Len(t, withProdStmts, 1)
	require.NotContains(t, withProdStmts[0].SQL, "pr.id::text")

	legacyWithProdSQL := strings.Replace(withProdStmts[0].SQL,
		"pr.id = CASE WHEN a.purchase_target ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'\n                     THEN a.purchase_target::uuid END",
		"pr.id::text = a.purchase_target", 1)
	require.Equal(t,
		env.queryCanonicalRows(t, legacyWithProdSQL, withProdStmts[0].Args...),
		env.queryCanonicalRows(t, withProdStmts[0].SQL, withProdStmts[0].Args...),
		"cardAttempts with product parity mismatch")
}
