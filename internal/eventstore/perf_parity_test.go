//go:build integration

package eventstore

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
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
