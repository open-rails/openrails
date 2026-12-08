//go:build integration

package eventstore

import (
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/merchant"
)

func openTestClickHouseStore(t *testing.T) (*Store, clickhouse.Conn, string) {
	t.Helper()
	addr := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_CLICKHOUSE_ADDR"))
	if addr == "" {
		addr = "127.0.0.1:9000"
	}
	ctx := t.Context()
	dbName := "es_parity_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	admin, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}})
	require.NoError(t, err)
	if err := admin.Ping(ctx); err != nil {
		_ = admin.Close()
		t.Skipf("ClickHouse unreachable at %s: %v", addr, err)
	}
	require.NoError(t, admin.Exec(ctx, "CREATE DATABASE IF NOT EXISTS `"+dbName+"`"))
	t.Cleanup(func() {
		_ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS `"+dbName+"`")
		_ = admin.Close()
	})

	store, err := Open(ctx, admin, dbName, Options{Logger: slog.New(slog.DiscardHandler)})
	require.NoError(t, err)
	return store, admin, dbName
}

func TestClickHouseReadRawUsageWindowParity(t *testing.T) {
	store, admin, dbName := openTestClickHouseStore(t)
	ctx := t.Context()
	mid := billing.MerchantID(uuid.New())
	mctx := merchant.WithID(ctx, mid)
	cust := billing.CustomerID(uuid.New())

	base := time.Now().UTC().Truncate(time.Second).Add(-2 * time.Hour)
	from := base
	to := base.Add(2 * time.Hour)

	// Empty window returns nil.
	empty, err := store.ReadRawUsageWindow(mctx, from, to, []string{"evt"}, nil, nil, 10)
	require.NoError(t, err)
	require.Empty(t, empty)

	insertRaw := func(id uuid.UUID, et string, occurred, ingested time.Time, erased uint8, props string) {
		t.Helper()
		u := cust.UUID()
		err := admin.Exec(ctx, fmt.Sprintf(`INSERT INTO `+"`%s`"+`.raw_usage_events
			(merchant_id, event_id, customer_id, customer_key, event_type, invoker, source, id, occurred_at, ingested_at, properties, currency, erased)
			VALUES (?, ?, ?, '', ?, 'api', 'gw', ?, ?, ?, ?, 'USD', ?)`, dbName),
			mid.UUID(), id, &u, et, id.String(), occurred, ingested, props, erased)
		require.NoError(t, err)
	}

	// Build a tricky 2-hour distribution:
	// - Dense burst of 15 events with IDENTICAL ingested_at microsecond at t+10s
	// - Sparse gap of 40 minutes
	// - 20 events spaced 1m apart
	// - Cross-page duplicate event_id (different occurred_at so FINAL keeps both!)
	// - Erased events that must be excluded
	// - Other event_type that must be filtered out
	burstAt := base.Add(10 * time.Second)
	var dupID uuid.UUID
	for i := 0; i < 15; i++ {
		id := uuid.New()
		if i == 2 {
			dupID = id
		}
		insertRaw(id, "evt", burstAt.Add(time.Duration(i)*time.Millisecond), burstAt, 0, fmt.Sprintf(`{"n":%d}`, i))
	}
	// Earlier erased copy + non-erased events after 40m gap.
	insertRaw(uuid.New(), "evt", base.Add(45*time.Minute), base.Add(45*time.Minute), 1, `{"erased":true}`)
	insertRaw(uuid.New(), "other", base.Add(46*time.Minute), base.Add(46*time.Minute), 0, `{"other":true}`)
	// Cross-page duplicate of dupID at t+50m with DIFFERENT occurred_at!
	insertRaw(dupID, "evt", base.Add(50*time.Minute), base.Add(50*time.Minute), 0, `{"dup":"later"}`)
	for i := 0; i < 20; i++ {
		ts := base.Add(45*time.Minute + time.Duration(i)*time.Minute)
		insertRaw(uuid.New(), "evt", ts, ts, 0, fmt.Sprintf(`{"m":%d}`, i))
	}

	// Reference result using the original single-pass query over [from, to).
	midLit := uuidLiteral(mid.UUID())
	refSQL := fmt.Sprintf(`SELECT event_id, customer_id, customer_key, toString(event_type), invoker, toString(source), id, occurred_at, ingested_at, properties, toString(currency), stated, erased
FROM (
  SELECT event_id, customer_id, customer_key, event_type, invoker, source, id, occurred_at, ingested_at, properties, currency, stated, erased
  FROM {database}.raw_usage_events FINAL
  WHERE merchant_id = %s AND ingested_at >= %s AND ingested_at < %s AND erased = 0 AND event_type IN ('evt')
  ORDER BY event_id, ingested_at ASC
  LIMIT 1 BY event_id
)
ORDER BY ingested_at ASC, event_id ASC`, midLit, timeLiteral(from), timeLiteral(to))
	want, err := store.scanRawUsageEvents(mctx, "ref read raw usage", refSQL)
	require.NoError(t, err)
	require.Len(t, want, 35)

	// Paginate with small limit=7 (forces splits inside identical-timestamp burst,
	// across the 40m gap, and right across the cross-page duplicate dupID!).
	const pageSize = 7
	var got []RawUsageEvent
	var afterT *time.Time
	var afterID *uuid.UUID
	pages := 0
	for {
		chunk, err := store.ReadRawUsageWindow(mctx, from, to, []string{"evt"}, afterT, afterID, pageSize)
		require.NoError(t, err)
		if len(chunk) == 0 {
			break
		}
		got = append(got, chunk...)
		pages++
		if len(chunk) < pageSize {
			break
		}
		last := chunk[len(chunk)-1]
		tCopy, idCopy := last.IngestedAt, last.EventID
		afterT, afterID = &tCopy, &idCopy
	}
	assertRawEventsEqual := func(wantEvs, gotEvs []RawUsageEvent, label string) {
		t.Helper()
		require.Len(t, gotEvs, len(wantEvs), label)
		for i := range wantEvs {
			w, g := wantEvs[i], gotEvs[i]
			require.Equal(t, w.EventID, g.EventID, label)
			require.Equal(t, w.CustomerID, g.CustomerID, label)
			require.Equal(t, w.CustomerKey, g.CustomerKey, label)
			require.Equal(t, w.EventType, g.EventType, label)
			require.Equal(t, w.Invoker, g.Invoker, label)
			require.Equal(t, w.Source, g.Source, label)
			require.Equal(t, w.ID, g.ID, label)
			require.True(t, w.OccurredAt.Equal(g.OccurredAt), "%s[%d].OccurredAt: want %v got %v", label, i, w.OccurredAt, g.OccurredAt)
			require.True(t, w.IngestedAt.Equal(g.IngestedAt), "%s[%d].IngestedAt: want %v got %v", label, i, w.IngestedAt, g.IngestedAt)
			require.Equal(t, w.Properties, g.Properties, label)
			require.Equal(t, w.Currency, g.Currency, label)
			require.Equal(t, w.Stated, g.Stated, label)
			require.Equal(t, w.Erased, g.Erased, label)
		}
	}
	assertRawEventsEqual(want, got, "paginated ReadRawUsageWindow")
	require.GreaterOrEqual(t, pages, 5)

	// Wide window where to.Sub(from) saturates math.MaxInt64 (~292 years):
	// must terminate cleanly without signed time.Duration overflow or moving backwards.
	wideCtx, cancel := context.WithTimeout(mctx, 15*time.Second)
	defer cancel()
	wideGot, err := store.ReadRawUsageWindow(wideCtx, time.Time{}, to, []string{"evt"}, nil, nil, 100)
	require.NoError(t, err)
	assertRawEventsEqual(want, wideGot, "wide-window ReadRawUsageWindow")

	emptyMid := billing.MerchantID(uuid.New())
	emptyWide, err := store.ReadRawUsageWindow(merchant.WithID(wideCtx, emptyMid), time.Time{}, to, []string{"evt"}, nil, nil, 10)
	require.NoError(t, err)
	require.Empty(t, emptyWide)
}

func TestClickHouseUsageEventsParity(t *testing.T) {
	store, admin, dbName := openTestClickHouseStore(t)
	ctx := t.Context()
	mid := billing.MerchantID(uuid.New())
	mctx := merchant.WithID(ctx, mid)
	cust := billing.CustomerID(uuid.New())
	p1, p2 := uuid.New(), uuid.New()
	now := time.Now().UTC().Truncate(time.Hour)
	from := now.Add(-2 * time.Hour)
	to := now.Add(2 * time.Hour)

	insertEvt := func(id uuid.UUID, invoker, outcome string, sign int8, occurred time.Time, stated *int64, meters, cells []string, prices []uuid.UUID, qtys, stateds []int64) {
		t.Helper()
		err := admin.Exec(ctx, fmt.Sprintf(`INSERT INTO `+"`%s`"+`.usage_events
			(merchant_id, event_id, customer_id, currency, event_type, invoker, outcome, sign, revision, supersedes_event_id, source, id, stream_id, occurred_at, admitted_at, ingested_at, period_starts_at, properties, stated,
			 `+"`charges.meter`"+`, `+"`charges.cell`"+`, `+"`charges.price_id`"+`, `+"`charges.quantity`"+`, `+"`charges.stated`"+`)
			VALUES (?, ?, ?, 'USD', 'api_call', ?, ?, ?, 0, ?, 'gw', ?, ?, ?, ?, ?, ?, '{}', ?, ?, ?, ?, ?, ?)`, dbName),
			mid.UUID(), id, cust.UUID(), invoker, outcome, sign, uuid.Nil, id.String(), uuid.Nil, occurred, occurred, occurred, from, stated, meters, cells, prices, qtys, stateds)
		require.NoError(t, err)
	}

	s50 := int64(50)
	s20 := int64(20)
	// Event with 0 charges and non-null stated.
	insertEvt(uuid.New(), "inv-a", "succeeded", 1, now.Add(-30*time.Minute), &s50, []string{}, []string{}, []uuid.UUID{}, []int64{}, []int64{})
	// Event with 2 charges and NULL stated.
	insertEvt(uuid.New(), "inv-a", "succeeded", 1, now.Add(-29*time.Minute), nil, []string{"tokens", "requests"}, []string{"gpt4", ""}, []uuid.UUID{p1, p2}, []int64{1000, 1}, []int64{500, 10})
	// Voided event (+1 and -1 canceling out).
	insertEvt(uuid.New(), "inv-b", "succeeded", 1, now.Add(-20*time.Minute), &s20, []string{"tokens"}, []string{"gpt4"}, []uuid.UUID{p1}, []int64{250}, []int64{125})
	insertEvt(uuid.New(), "inv-b", "succeeded", -1, now.Add(-20*time.Minute), &s20, []string{"tokens"}, []string{"gpt4"}, []uuid.UUID{p1}, []int64{-250}, []int64{-125})
	// Refused event (must be excluded).
	insertEvt(uuid.New(), "inv-a", "refused", 1, now.Add(-15*time.Minute), &s50, []string{"tokens"}, []string{"gpt4"}, []uuid.UUID{p1}, []int64{999}, []int64{999})

	ny, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	for _, f := range []HistoryFilter{
		{From: from, To: to},
		{From: from, To: to, Zone: ny, Currency: "USD"},
		{From: from, To: to, CustomerID: cust},
	} {
		got, err := store.UsageEvents(mctx, f)
		require.NoError(t, err)

		// Compare against legacy double-FINAL UNION ALL query.
		midLit := uuidLiteral(mid.UUID())
		at := "toDateTime(occurred_at, 'UTC')"
		legacySQL := `SELECT customer_id, ` + f.bucket(at) + ` AS b, currency, event_type, '' AS meter, '' AS cell, toUUID('00000000-0000-0000-0000-000000000000') AS price_id,
       toDateTime64(0, 6, 'UTC') AS period, invoker, sum(toInt64(sign)), toInt128(0), sum(toInt128(ifNull(stated, 0)))
FROM {database}.usage_events FINAL WHERE ` + f.where(midLit, "occurred_at") + ` AND outcome != 'refused'
GROUP BY customer_id, b, currency, event_type, invoker
HAVING sum(toInt64(sign)) > 0
UNION ALL
SELECT customer_id, ` + f.bucket(at) + ` AS b, currency, event_type, charges.meter AS meter, charges.cell AS cell, charges.price_id AS price_id,
       period_starts_at AS period, invoker, sum(toInt64(sign)), sum(toInt128(charges.quantity)), sum(toInt128(charges.stated))
FROM {database}.usage_events FINAL ARRAY JOIN charges WHERE ` + f.where(midLit, "occurred_at") + ` AND outcome != 'refused'
GROUP BY customer_id, b, currency, event_type, meter, cell, price_id, period, invoker
HAVING sum(toInt64(sign)) > 0`
		want, err := store.buckets(mctx, "legacy usage events", f, legacySQL)
		require.NoError(t, err)

		sortBuckets := func(bs []UsageBucket) {
			slices.SortFunc(bs, func(a, b UsageBucket) int {
				ka := fmt.Sprintf("%s|%d|%s|%s|%s|%s|%s|%d|%s", a.CustomerID, a.BucketAt.UnixNano(), a.Currency, a.EventType, a.Meter, a.Cell, a.PriceID, a.PeriodStartsAt.UnixNano(), a.Invoker)
				kb := fmt.Sprintf("%s|%d|%s|%s|%s|%s|%s|%d|%s", b.CustomerID, b.BucketAt.UnixNano(), b.Currency, b.EventType, b.Meter, b.Cell, b.PriceID, b.PeriodStartsAt.UnixNano(), b.Invoker)
				return strings.Compare(ka, kb)
			})
		}
		sortBuckets(got)
		sortBuckets(want)
		require.Len(t, got, len(want))
		for i := range want {
			w, g := want[i], got[i]
			require.Equal(t, w.CustomerID, g.CustomerID)
			require.True(t, w.BucketAt.Equal(g.BucketAt), "BucketAt[%d]: want %v got %v", i, w.BucketAt, g.BucketAt)
			require.Equal(t, w.Currency, g.Currency)
			require.Equal(t, w.EventType, g.EventType)
			require.Equal(t, w.Meter, g.Meter)
			require.Equal(t, w.Cell, g.Cell)
			require.Equal(t, w.PriceID, g.PriceID)
			require.True(t, w.PeriodStartsAt.Equal(g.PeriodStartsAt), "PeriodStartsAt[%d]: want %v got %v", i, w.PeriodStartsAt, g.PeriodStartsAt)
			require.Equal(t, w.Invoker, g.Invoker)
			require.Equal(t, w.Requests, g.Requests)
			require.Equal(t, w.Quantity, g.Quantity)
			require.Equal(t, w.Stated, g.Stated)
			require.Equal(t, w.Amount, g.Amount)
			require.Equal(t, w.Discount, g.Discount)
		}
	}
}

func TestClickHouseQueryMeterErasedRawAndAntiJoinParity(t *testing.T) {
	store, admin, dbName := openTestClickHouseStore(t)
	ctx := t.Context()
	mid := billing.MerchantID(uuid.New())
	mctx := merchant.WithID(ctx, mid)
	c1 := billing.CustomerID(uuid.New())
	c2 := billing.CustomerID(uuid.New())
	now := time.Now().UTC().Truncate(time.Second)
	from := now.Add(-time.Hour)
	to := now.Add(time.Hour)

	insertRaw := func(id uuid.UUID, cust billing.CustomerID, occurred time.Time, erased uint8) {
		t.Helper()
		u := cust.UUID()
		err := admin.Exec(ctx, fmt.Sprintf(`INSERT INTO `+"`%s`"+`.raw_usage_events
			(merchant_id, event_id, customer_id, customer_key, event_type, invoker, source, id, occurred_at, ingested_at, properties, currency, erased)
			VALUES (?, ?, ?, '', 'api_call', 'api', 'gw', ?, ?, ?, '{}', 'USD', ?)`, dbName),
			mid.UUID(), id, &u, id.String(), occurred, occurred, erased)
		require.NoError(t, err)
	}
	insertRated := func(id uuid.UUID, cust billing.CustomerID, occurred time.Time) {
		t.Helper()
		err := admin.Exec(ctx, fmt.Sprintf(`INSERT INTO `+"`%s`"+`.usage_events
			(merchant_id, event_id, customer_id, currency, event_type, invoker, outcome, sign, revision, supersedes_event_id, source, id, stream_id, occurred_at, admitted_at, ingested_at, period_starts_at, properties)
			VALUES (?, ?, ?, 'USD', 'api_call', 'api', 'succeeded', 1, 0, ?, 'gw', ?, ?, ?, ?, ?, ?, '{}')`, dbName),
			mid.UUID(), id, cust.UUID(), uuid.Nil, id.String(), uuid.Nil, occurred, occurred, occurred, from)
		require.NoError(t, err)
	}

	// Unrated active event for c1 (must be counted).
	insertRaw(uuid.New(), c1, now.Add(-10*time.Minute), 0)
	// Unrated erased event for c1 (must NOT inflate AggregationCount).
	insertRaw(uuid.New(), c1, now.Add(-9*time.Minute), 1)
	// Event already rated under c2 that also appears in raw_usage_events under c1:
	// filtered and unfiltered QueryMeter must agree on excluding it from c1's raw tail.
	sharedID := uuid.New()
	insertRated(sharedID, c2, now.Add(-8*time.Minute))
	insertRaw(sharedID, c1, now.Add(-8*time.Minute), 0)

	c1Rows, err := store.QueryMeter(mctx, MeterQuerySpec{
		EventType:   "api_call",
		Aggregation: catalog.AggregationCount,
		CustomerID:  &c1,
		From:        from,
		To:          to,
		Limit:       10,
	})
	require.NoError(t, err)
	require.Len(t, c1Rows, 1)
	require.Equal(t, catalog.Decimal("1"), c1Rows[0].Value)
	require.Equal(t, int64(1), c1Rows[0].EventCount)

	allRows, err := store.QueryMeter(mctx, MeterQuerySpec{
		EventType:   "api_call",
		Aggregation: catalog.AggregationCount,
		From:        from,
		To:          to,
		GroupBy:     []MeterQueryGroup{{CustomerID: true, Dimension: "customer_id"}},
		Limit:       10,
	})
	require.NoError(t, err)
	byCust := map[billing.CustomerID]MeterQueryRow{}
	for _, r := range allRows {
		require.NotNil(t, r.CustomerID)
		byCust[*r.CustomerID] = r
	}
	require.Equal(t, catalog.Decimal("1"), byCust[c1].Value)
	require.Equal(t, int64(1), byCust[c1].EventCount)
	require.Equal(t, catalog.Decimal("1"), byCust[c2].Value)
	require.Equal(t, int64(1), byCust[c2].EventCount)
}

func TestClickHouseDedupedEventsParity(t *testing.T) {
	store, admin, dbName := openTestClickHouseStore(t)
	ctx := t.Context()
	mid := billing.MerchantID(uuid.New())
	c1 := billing.CustomerID(uuid.New())
	c2 := billing.CustomerID(uuid.New())
	now := time.Now().UTC().Truncate(time.Minute)
	from := now.Add(-5 * time.Minute)
	to := now

	insertEvt := func(id uuid.UUID, cust billing.CustomerID, ingested time.Time) {
		t.Helper()
		err := admin.Exec(ctx, fmt.Sprintf(`INSERT INTO `+"`%s`"+`.usage_events
			(merchant_id, event_id, customer_id, currency, event_type, invoker, outcome, sign, revision, supersedes_event_id, source, id, stream_id, occurred_at, admitted_at, ingested_at, period_starts_at, properties)
			VALUES (?, ?, ?, 'USD', 'api_call', 'api', 'succeeded', 1, 0, ?, 'gw', ?, ?, ?, ?, ?, ?, '{}')`, dbName),
			mid.UUID(), id, cust.UUID(), uuid.Nil, id.String(), uuid.Nil, ingested, ingested, ingested, from)
		require.NoError(t, err)
	}

	// Same customer duplicate across window boundary: must be excluded in [from, to).
	dupSameCust := uuid.New()
	insertEvt(dupSameCust, c1, from.Add(-2*time.Minute))
	insertEvt(dupSameCust, c1, from.Add(time.Minute))

	// Cross-customer sender-error duplicate across boundary: c2 copy in [from, to)
	// must NOT be excluded by c1's earlier copy.
	dupCrossCust := uuid.New()
	insertEvt(dupCrossCust, c1, from.Add(-2*time.Minute))
	insertEvt(dupCrossCust, c2, from.Add(time.Minute))

	// Fresh event in [from, to) with an intra-window retry.
	fresh := uuid.New()
	insertEvt(fresh, c1, from.Add(time.Minute))
	insertEvt(fresh, c1, from.Add(2*time.Minute))

	where := "merchant_id = " + uuidLiteral(mid.UUID())
	rows, err := admin.Query(ctx, store.resolve("SELECT customer_id, event_id FROM ("+dedupedEvents(where, from, to)+") ORDER BY customer_id, event_id"))
	require.NoError(t, err)
	defer rows.Close()
	type pair struct {
		cust  uuid.UUID
		event uuid.UUID
	}
	var got []pair
	for rows.Next() {
		var p pair
		require.NoError(t, rows.Scan(&p.cust, &p.event))
		got = append(got, p)
	}
	require.NoError(t, rows.Err())
	want := []pair{{c1.UUID(), fresh}, {c2.UUID(), dupCrossCust}}
	require.ElementsMatch(t, want, got)
}

func TestClickHouseMigration0002UpgradeParity(t *testing.T) {
	_, admin, _ := openTestClickHouseStore(t)
	ctx := t.Context()
	upgraded := "es_upg_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	unmarked := "es_unm_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	fresh := "es_frsh_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	t.Cleanup(func() {
		for _, db := range []string{upgraded, unmarked, fresh} {
			_ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS `"+db+"` SYNC")
		}
	})

	baseBody, err := fs.ReadFile(Chain(), "0001_usage.sql")
	require.NoError(t, err)
	baseline := fstest.MapFS{"0001_usage.sql": {Data: baseBody}}

	require.NoError(t, Migrate(ctx, admin, upgraded, Options{Chain: baseline, Logger: slog.New(slog.DiscardHandler)}))
	require.NoError(t, Migrate(ctx, admin, unmarked, Options{Chain: baseline, Logger: slog.New(slog.DiscardHandler)}))

	mid := billing.MerchantID(uuid.New())
	mctx := merchant.WithID(ctx, mid)
	cust := billing.CustomerID(uuid.New())
	priceID := uuid.New()
	now := time.Now().UTC().Truncate(time.Minute)
	rolledAt := now.Add(-5 * time.Minute)
	unrolledAt := now.Add(-1 * time.Minute)
	markWin, err := windowOf(rolledAt)
	require.NoError(t, err)
	periodStart := now.Truncate(24 * time.Hour)

	insertUsageEvt := func(db string, at time.Time, qty, units int64, key string) {
		t.Helper()
		require.NoError(t, admin.Exec(ctx, fmt.Sprintf(`INSERT INTO `+"`%s`"+`.usage_events
			(merchant_id, event_id, customer_id, currency, event_type, invoker, outcome, sign, revision, supersedes_event_id, source, id, stream_id, occurred_at, admitted_at, ingested_at, period_starts_at, properties,
			 `+"`charges.meter`"+`, `+"`charges.cell`"+`, `+"`charges.price_id`"+`, `+"`charges.quantity`"+`, `+"`charges.stated`"+`,
			 `+"`limits.key`"+`, `+"`limits.window_starts_at`"+`, `+"`limits.window_ends_at`"+`, `+"`limits.units`"+`)
			VALUES (?, ?, ?, 'USD', 'chat', 'host', 'succeeded', 1, 0, ?, 'gw', ?, ?, ?, ?, ?, ?, '{}',
			        ['tokens'], ['gpt'], [?], [?], [0], ['allowance:daily'], [?], [NULL], [?])`, db),
			mid.UUID(), uuid.New(), cust.UUID(), uuid.Nil, key, uuid.Nil, at, at, at, periodStart, priceID, qty, periodStart, units))
	}

	// Seed upgraded with:
	// - an already-rolled event (qty=100, units=10) represented in window 0 + mark row at markWin;
	// - an unrolled event (qty=42, units=5) at unrolledAt (> markWin) that must survive 0002 backfill.
	insertUsageEvt(upgraded, rolledAt, 100, 10, "rolled")
	require.NoError(t, admin.Exec(ctx, fmt.Sprintf(`INSERT INTO `+"`%s`"+`.usage_periods
		(ingest_window, merchant_id, customer_id, currency, period_starts_at, meter, cell, price_id, quantity, stated, requests, rolled_through, checked_through)
		VALUES (0, ?, ?, 'USD', ?, 'tokens', 'gpt', ?, 100, 0, 1, 0, 0),
		       (0, ?, ?, '', toDateTime64(0, 6, 'UTC'), '', '', ?, 0, 0, 0, ?, ?)`, upgraded),
		mid.UUID(), cust.UUID(), periodStart, priceID,
		uuid.Nil, uuid.Nil, uuid.Nil, uint32(markWin), uint32(markWin)))
	require.NoError(t, admin.Exec(ctx, fmt.Sprintf(`INSERT INTO `+"`%s`"+`.limit_usage
		(ingest_window, merchant_id, customer_id, limit_key, window_starts_at, window_ends_at, units, rolled_through, checked_through)
		VALUES (0, ?, ?, 'allowance:daily', ?, NULL, 10, 0, 0),
		       (0, ?, ?, '', toDateTime64(0, 6, 'UTC'), NULL, 0, ?, ?)`, upgraded),
		mid.UUID(), cust.UUID(), periodStart,
		uuid.Nil, uuid.Nil, uint32(markWin), uint32(markWin)))
	insertUsageEvt(upgraded, unrolledAt, 42, 5, "unrolled")

	// Seed unmarked (no rollup mark row yet) with one unrolled event (qty=17, units=3).
	insertUsageEvt(unmarked, unrolledAt, 17, 3, "unmarked-unrolled")

	// Upgrade both in place and build fresh for schema comparison.
	upgStore, err := Open(ctx, admin, upgraded, Options{Logger: slog.New(slog.DiscardHandler)})
	require.NoError(t, err)
	unmStore, err := Open(ctx, admin, unmarked, Options{Logger: slog.New(slog.DiscardHandler)})
	require.NoError(t, err)
	require.NoError(t, Migrate(ctx, admin, fresh, Options{Logger: slog.New(slog.DiscardHandler)}))

	schemaOf := func(db string) []string {
		t.Helper()
		rows, err := admin.Query(ctx, "SELECT create_table_query FROM system.tables WHERE database = ? AND name != 'store' ORDER BY name", db)
		require.NoError(t, err)
		defer rows.Close()
		var out []string
		for rows.Next() {
			var q string
			require.NoError(t, rows.Scan(&q))
			out = append(out, strings.ReplaceAll(q, db, "{database}"))
		}
		require.NoError(t, rows.Err())
		return out
	}
	require.Equal(t, schemaOf(fresh), schemaOf(upgraded))
	require.Equal(t, schemaOf(fresh), schemaOf(unmarked))

	// Immediately after 0002 (before RollUp runs), view reads must preserve
	// both rolled-up totals and pre-migration unrolled events without double-counting.
	assertViews := func(s *Store, wantQty, wantUnits int64, label string) {
		t.Helper()
		periods, err := s.UsagePeriodsForView(mctx, []billing.CustomerID{cust}, "USD", periodStart)
		require.NoError(t, err, label)
		require.Len(t, periods, 1, label)
		require.Equal(t, wantQty, periods[0].Quantity, label)

		limits, err := s.AllowanceUsageForView(mctx, map[billing.CustomerID]time.Time{cust: periodStart})
		require.NoError(t, err, label)
		require.Len(t, limits, 1, label)
		require.Equal(t, wantUnits, limits[0].Units, label)
	}
	assertViews(upgStore, 142, 15, "marked upgraded before second run")
	assertViews(unmStore, 17, 3, "unmarked upgraded")

	// Verify double-run idempotency of migration 0002 (simulating a retry after
	// crash before schema_migrations insert): totals and schema must stay identical.
	allMigs, err := Migrations()
	require.NoError(t, err)
	for _, stmt := range allMigs[1].Statements {
		require.NoError(t, upgStore.exec(ctx, stmt))
	}
	require.Equal(t, schemaOf(fresh), schemaOf(upgraded))
	assertViews(upgStore, 142, 15, "marked upgraded after idempotent rerun")

	// Verify post-upgrade inserts populate UTC daily-partitioned view-tail
	// tables via the recreated materialized views.
	insertUsageEvt(upgraded, now, 8, 2, "post-upgrade")
	assertViews(upgStore, 150, 17, "marked upgraded after post-upgrade insert")
	for _, tbl := range []string{"usage_periods_tail", "limit_usage_tail"} {
		var partition string
		require.NoError(t, admin.QueryRow(ctx, "SELECT partition FROM system.parts WHERE database = ? AND table = ? AND active LIMIT 1", upgraded, tbl).Scan(&partition))
		require.Equal(t, now.Format("2006-01-02"), partition, tbl)
	}
}

func TestClickHouseMigration0003UpgradeAndDedupPastRawTTL(t *testing.T) {
	_, admin, _ := openTestClickHouseStore(t)
	ctx := t.Context()
	upgraded := "es_upg3_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	fresh := "es_frsh3_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	t.Cleanup(func() {
		for _, db := range []string{upgraded, fresh} {
			_ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS `"+db+"` SYNC")
		}
	})

	baseBody, err := fs.ReadFile(Chain(), "0001_usage.sql")
	require.NoError(t, err)
	m2Body, err := fs.ReadFile(Chain(), "0002_usage_indexes_and_ttl.sql")
	require.NoError(t, err)
	pre0003 := fstest.MapFS{
		"0001_usage.sql":                 {Data: baseBody},
		"0002_usage_indexes_and_ttl.sql": {Data: m2Body},
	}

	require.NoError(t, Migrate(ctx, admin, upgraded, Options{Chain: pre0003, Logger: slog.New(slog.DiscardHandler)}))

	mid := billing.MerchantID(uuid.New())
	cust := billing.CustomerID(uuid.New())
	mctx := merchant.WithID(ctx, mid)
	now := time.Now().UTC().Truncate(time.Minute)
	periodStart := now.Truncate(24 * time.Hour)

	// Seed pre-0003 succeeded and refused events, plus an older (>7d) index-only
	// entry in usage_events_by_id to confirm in-place upgrade preserves it.
	okID := uuid.New()
	refusedID := uuid.New()
	oldIndexID := uuid.New()
	for _, row := range []struct {
		id      uuid.UUID
		outcome string
		refusal string
	}{
		{okID, "succeeded", ""},
		{refusedID, "refused", string(billing.CodeInvalidParam)},
	} {
		require.NoError(t, admin.Exec(ctx, fmt.Sprintf(`INSERT INTO `+"`%s`"+`.usage_events
			(merchant_id, event_id, customer_id, currency, event_type, invoker, outcome, sign, revision, supersedes_event_id, refusal, source, id, stream_id, occurred_at, admitted_at, ingested_at, period_starts_at, properties)
			VALUES (?, ?, ?, 'USD', 'api_call', 'api', ?, 1, 0, ?, ?, 'gw', ?, ?, ?, ?, ?, ?, '{}')`, upgraded),
			mid.UUID(), row.id, cust.UUID(), row.outcome, uuid.Nil, row.refusal, row.id.String(), uuid.Nil, now, now, now, periodStart))
	}
	oldIngested := now.Add(-20 * 24 * time.Hour)
	require.NoError(t, admin.Exec(ctx, fmt.Sprintf(`INSERT INTO `+"`%s`"+`.usage_events_by_id
		(merchant_id, event_id, customer_id, ingested_at) VALUES (?, ?, ?, ?)`, upgraded),
		mid.UUID(), oldIndexID, cust.UUID(), oldIngested))

	// Upgrade in place to 0003 and compare schema against fresh.
	upgStore, err := Open(ctx, admin, upgraded, Options{Logger: slog.New(slog.DiscardHandler)})
	require.NoError(t, err)
	require.NoError(t, Migrate(ctx, admin, fresh, Options{Logger: slog.New(slog.DiscardHandler)}))

	schemaOf := func(db string) []string {
		t.Helper()
		rows, err := admin.Query(ctx, "SELECT create_table_query FROM system.tables WHERE database = ? AND name != 'store' ORDER BY name", db)
		require.NoError(t, err)
		defer rows.Close()
		var out []string
		for rows.Next() {
			var q string
			require.NoError(t, rows.Scan(&q))
			out = append(out, strings.ReplaceAll(q, db, "{database}"))
		}
		require.NoError(t, rows.Err())
		return out
	}
	require.Equal(t, schemaOf(fresh), schemaOf(upgraded))

	// Verify idempotent re-run of 0003 statements.
	allMigs, err := Migrations()
	require.NoError(t, err)
	for _, stmt := range allMigs[2].Statements {
		require.NoError(t, upgStore.exec(ctx, stmt))
	}
	require.Equal(t, schemaOf(fresh), schemaOf(upgraded))

	// Pre-migration >7d index row stays intact and resolves via StoredSince.
	gotOld, err := upgStore.StoredSince(mctx, now.Add(-upgStore.EventDedupKept()), []uuid.UUID{oldIndexID})
	require.NoError(t, err)
	require.Contains(t, gotOld, oldIndexID)
	require.Equal(t, UsageSucceeded, gotOld[oldIndexID].Outcome)

	// Pre-migration refused row backfilled its outcome and refusal into usage_events_by_id.
	var idxOutcome, idxRefusal string
	require.NoError(t, admin.QueryRow(ctx, fmt.Sprintf(
		"SELECT toString(outcome), toString(refusal) FROM `%s`.usage_events_by_id WHERE merchant_id = ? AND event_id = ?", upgraded),
		mid.UUID(), refusedID).Scan(&idxOutcome, &idxRefusal))
	require.Equal(t, "refused", idxOutcome)
	require.Equal(t, string(billing.CodeInvalidParam), idxRefusal)

	// Prove dedup past raw 7d retention and past old 30d retention (day 34, inside 35d window / 40d TTL).
	day34 := now.Add(-34 * 24 * time.Hour)
	agedOK := uuid.New()
	agedRefused := uuid.New()
	for _, row := range []struct {
		id      uuid.UUID
		outcome string
		refusal string
	}{
		{agedOK, "succeeded", ""},
		{agedRefused, "refused", string(billing.CodeUsageNotPriced)},
	} {
		require.NoError(t, admin.Exec(ctx, fmt.Sprintf(`INSERT INTO `+"`%s`"+`.usage_events
			(merchant_id, event_id, customer_id, currency, event_type, invoker, outcome, sign, revision, supersedes_event_id, refusal, source, id, stream_id, occurred_at, admitted_at, ingested_at, period_starts_at, properties)
			VALUES (?, ?, ?, 'USD', 'api_call', 'api', ?, 1, 0, ?, ?, 'gw', ?, ?, ?, ?, ?, ?, '{}')`, upgraded),
			mid.UUID(), row.id, cust.UUID(), row.outcome, uuid.Nil, row.refusal, row.id.String(), uuid.Nil, day34, day34, day34, periodStart))
	}
	// Expire usage_events' 7d TTL while usage_events_by_id keeps its 40d TTL.
	require.NoError(t, admin.Exec(ctx, fmt.Sprintf("ALTER TABLE `%s`.usage_events MATERIALIZE TTL SETTINGS mutations_sync = 2", upgraded)))
	require.NoError(t, admin.Exec(ctx, fmt.Sprintf("ALTER TABLE `%s`.usage_events_by_id MATERIALIZE TTL SETTINGS mutations_sync = 2", upgraded)))

	var rawCount uint64
	require.NoError(t, admin.QueryRow(ctx, fmt.Sprintf(
		"SELECT count() FROM `%s`.usage_events WHERE merchant_id = ? AND event_id IN (?, ?)", upgraded),
		mid.UUID(), agedOK, agedRefused).Scan(&rawCount))
	require.Zero(t, rawCount, "34-day-old raw copies expired from usage_events")

	// StoredSince resolves both expired events from usage_events_by_id with exact outcome and refusal.
	stored, err := upgStore.StoredSince(mctx, now.Add(-upgStore.EventDedupKept()), []uuid.UUID{agedOK, agedRefused})
	require.NoError(t, err)
	require.Len(t, stored, 2)
	require.Equal(t, UsageSucceeded, stored[agedOK].Outcome)
	require.Empty(t, stored[agedOK].Refusal)
	require.Equal(t, UsageRefused, stored[agedRefused].Outcome)
	require.Equal(t, billing.CodeUsageNotPriced, stored[agedRefused].Refusal)

	// LookupUsageEvents ignores index-only expired events.
	lookup, err := upgStore.LookupUsageEvents(mctx, []uuid.UUID{agedOK, agedRefused})
	require.NoError(t, err)
	require.Empty(t, lookup)

	// Re-inserting agedOK on day 34 is excluded by dedupedEvents' anti-join against usage_events_by_id.
	require.NoError(t, admin.Exec(ctx, fmt.Sprintf(`INSERT INTO `+"`%s`"+`.usage_events
		(merchant_id, event_id, customer_id, currency, event_type, invoker, outcome, sign, revision, supersedes_event_id, refusal, source, id, stream_id, occurred_at, admitted_at, ingested_at, period_starts_at, properties)
		VALUES (?, ?, ?, 'USD', 'api_call', 'api', 'succeeded', 1, 0, ?, '', 'gw', ?, ?, ?, ?, ?, ?, '{}')`, upgraded),
		mid.UUID(), agedOK, cust.UUID(), uuid.Nil, agedOK.String(), uuid.Nil, day34, day34, now, periodStart))
	var dupKept uint64
	where := "merchant_id = " + uuidLiteral(mid.UUID())
	require.NoError(t, admin.QueryRow(ctx, upgStore.resolve(
		"SELECT count() FROM ("+dedupedEvents(where, now.Add(-time.Minute), now.Add(time.Minute))+") WHERE event_id = "+uuidLiteral(agedOK))).Scan(&dupKept))
	require.Zero(t, dupKept, "day-34 duplicate must be excluded by 40-day usage_events_by_id anti-join")
}
