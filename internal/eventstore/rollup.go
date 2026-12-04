package eventstore

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
)

// The rollups are derived from usage_events by RollUp, one ingest window
// (RollupWindow of ingested_at) at a time. A pass over a window reads its
// events' earliest copies, derives each rollup's rows from them and adds
// what differs from the window's own rows (its ledger) to the running total
// and the ledger, in one insert with the rollup's mark: rerun, a pass adds
// nothing; run again after a copy landed late, it adds that copy. A window
// is passed over once IngestMargin after its end, then once more
// RecheckAfter after it. Reads take the running total up to the mark and
// the raw events stored after it (reads.go).

// zeroUUID is the nil UUID: the mark row's merchant and customer.
const zeroUUID = "toUUID('00000000-0000-0000-0000-000000000000')"

// window is an ingest window's number: minutes since the epoch.
type window uint32

func windowOf(t time.Time) (window, error) {
	n := t.UTC().Unix() / int64(RollupWindow/time.Second)
	if n < 0 || n > math.MaxUint32 {
		return 0, fmt.Errorf("eventstore: %s has no ingest window", t.UTC().Format(time.RFC3339))
	}
	return window(n), nil
}

func (w window) start() time.Time {
	return time.Unix(int64(w)*int64(RollupWindow/time.Second), 0).UTC()
}

func (w window) end() time.Time { return (w + 1).start() }

// dedupedEvents are the usage events of where whose earliest copy was stored
// at or after from, and before to unless it is zero, refused ones left out:
// an event with a copy stored before from, however long before and in
// whichever partition, counts in that copy's window, not here. The earlier
// copies are looked up by the sort key of the copies in range, so the read
// stays on their keys.
func dedupedEvents(where string, from, to time.Time) string {
	in := where + ` AND ingested_at >= ` + timeLiteral(from)
	if !to.IsZero() {
		in += " AND ingested_at < " + timeLiteral(to)
	}
	return `SELECT * FROM (SELECT * FROM {database}.usage_events WHERE ` + in + `
ORDER BY merchant_id, customer_id, event_id, ingested_at LIMIT 1 BY merchant_id, customer_id, event_id)
WHERE outcome != 'refused' AND (merchant_id, customer_id, event_id) NOT IN (
    SELECT merchant_id, customer_id, event_id FROM {database}.usage_events
    WHERE ingested_at < ` + timeLiteral(from) + ` AND (merchant_id, customer_id, event_id) IN (
        SELECT merchant_id, customer_id, event_id FROM {database}.usage_events WHERE ` + in + `))`
}

// derivePeriods are events' usage_periods rows: one counting each event, one per
// meter cell.
func derivePeriods(events string) string {
	return `SELECT merchant_id, customer_id, currency, period_starts_at, tupleElement(r, 1) AS meter, tupleElement(r, 2) AS cell,
       tupleElement(r, 3) AS price_id, tupleElement(r, 4) AS quantity, tupleElement(r, 5) AS stated, toInt64(1) AS requests, tupleElement(r, 6) AS failed_requests
FROM (SELECT merchant_id, customer_id, currency, period_starts_at, arrayJoin(arrayConcat(
    [tuple('', '', ` + zeroUUID + `, toInt128(0), toInt128(ifNull(stated, 0)), toInt64(outcome = 'failed'))],
    arrayMap((m, c, p, q, s) -> tuple(toString(m), c, p, toInt128(q), toInt128(s), toInt64(0)),
        ` + "`charges.meter`, `charges.cell`, `charges.price_id`, `charges.quantity`, `charges.stated`" + `))) AS r
    FROM (` + events + `))`
}

// deriveHistory are events' usage_history rows, by UTC quarter hour of
// occurrence.
func deriveHistory(events string) string {
	return `SELECT merchant_id, customer_id, bucket_at, currency, event_type, tupleElement(r, 1) AS meter, tupleElement(r, 2) AS cell, tupleElement(r, 3) AS price_id,
       period_starts_at, tupleElement(r, 4) AS requests, tupleElement(r, 5) AS quantity, tupleElement(r, 6) AS stated, tupleElement(r, 7) AS failed_requests,
       tupleElement(r, 8) AS failed_amount, tupleElement(r, 9) AS forgiven
FROM (SELECT merchant_id, customer_id, toStartOfFifteenMinutes(toDateTime(occurred_at, 'UTC')) AS bucket_at, currency, event_type, period_starts_at,
    arrayJoin(arrayConcat(
    [tuple('', '', ` + zeroUUID + `, toInt64(1), toInt128(0), toInt128(ifNull(stated, 0)), toInt64(outcome = 'failed'), charged, forgiven)],
    arrayMap((m, c, p, q, s) -> tuple(toString(m), c, p, toInt64(1), toInt128(q), toInt128(s), toInt64(0), toInt64(0), toInt64(0)),
        ` + "`charges.meter`, `charges.cell`, `charges.price_id`, `charges.quantity`, `charges.stated`" + `))) AS r
    FROM (` + events + `))`
}

// deriveLimits are events' limit_usage rows, one per window that counts them.
func deriveLimits(events string) string {
	return `SELECT merchant_id, customer_id, tupleElement(r, 1) AS limit_key, tupleElement(r, 2) AS window_starts_at, tupleElement(r, 3) AS window_ends_at,
       tupleElement(r, 4) AS units
FROM (SELECT merchant_id, customer_id, arrayJoin(arrayMap((k, s, e, u) -> tuple(k, s, e, toInt128(u)),
        ` + "`limits.key`, `limits.window_starts_at`, `limits.window_ends_at`, `limits.units`" + `)) AS r
    FROM (` + events + `))`
}

// rollup is a rollup table: its key and value columns after ingest_window,
// in table order, its rows from events, and its mark row's values.
type rollup struct {
	table string
	keys  []string
	sums  []string
	// last are values a key decides, kept as the last written.
	last []string
	rows func(events string) string
	mark string
}

var rollups = []rollup{
	{table: "usage_periods", keys: []string{"merchant_id", "customer_id", "currency", "period_starts_at", "meter", "cell", "price_id"},
		sums: []string{"quantity", "stated", "requests", "failed_requests"}, rows: derivePeriods,
		mark: zeroUUID + ", " + zeroUUID + ", '', toDateTime64(0, 6, 'UTC'), '', '', " + zeroUUID + ", toInt128(0), toInt128(0), toInt64(0), toInt64(0)"},
	{table: "usage_history", keys: []string{"merchant_id", "customer_id", "bucket_at", "currency", "event_type", "meter", "cell", "price_id", "period_starts_at"},
		sums: []string{"requests", "quantity", "stated", "failed_requests", "failed_amount", "forgiven"}, rows: deriveHistory,
		mark: zeroUUID + ", " + zeroUUID + ", toDateTime(0, 'UTC'), '', '', '', '', " + zeroUUID +
			", toDateTime64(0, 6, 'UTC'), toInt64(0), toInt128(0), toInt128(0), toInt64(0), toInt64(0), toInt64(0)"},
	{table: "limit_usage", keys: []string{"merchant_id", "customer_id", "limit_key", "window_starts_at"},
		sums: []string{"units"}, last: []string{"window_ends_at"}, rows: deriveLimits,
		mark: zeroUUID + ", " + zeroUUID + ", '', toDateTime64(0, 6, 'UTC'), CAST(NULL AS Nullable(DateTime64(6, 'UTC'))), toInt128(0)"},
}

// columns are the rollup's columns after ingest_window, in table order:
// limit_usage's window_ends_at sits between its key and its units.
func (r rollup) columns() []string {
	if r.table == "limit_usage" {
		return append(append(append([]string{}, r.keys...), r.last...), r.sums...)
	}
	return append(append(append([]string{}, r.keys...), r.sums...), r.last...)
}

// pass is the insert that brings the running total and window w's ledger
// to w's events, with the mark when rolled or checked moves it.
func (r rollup) pass(w window, rolled, checked window) string {
	var inner, outer, group, having []string
	ledger := make([]string, 0, len(r.columns()))
	for i, k := range r.keys {
		inner = append(inner, fmt.Sprintf("%s AS k_%d", k, i))
		outer = append(outer, fmt.Sprintf("k_%d", i))
		group = append(group, fmt.Sprintf("k_%d", i))
	}
	for i, l := range r.last {
		inner = append(inner, fmt.Sprintf("%s AS l_%d", l, i))
		outer = append(outer, fmt.Sprintf("anyLast(l_%d) AS x_%d", i, i))
	}
	for i, v := range r.sums {
		inner = append(inner, fmt.Sprintf("%s AS v_%d", v, i))
		outer = append(outer, fmt.Sprintf("sum(v_%d) AS s_%d", i, i))
		having = append(having, fmt.Sprintf("s_%d != 0", i))
	}
	ledger = append(ledger, r.keys...)
	ledger = append(ledger, r.last...)
	for _, v := range r.sums {
		ledger = append(ledger, "-"+v)
	}
	var out []string
	for i := range r.keys {
		out = append(out, fmt.Sprintf("k_%d AS %s", i, r.keys[i]))
	}
	tail := make([]string, 0, len(r.last)+len(r.sums))
	for i := range r.last {
		tail = append(tail, fmt.Sprintf("x_%d AS %s", i, r.last[i]))
	}
	sums := make([]string, 0, len(r.sums))
	for i := range r.sums {
		sums = append(sums, fmt.Sprintf("s_%d AS %s", i, r.sums[i]))
	}
	if r.table == "limit_usage" {
		out = append(append(out, tail...), sums...)
	} else {
		out = append(append(out, sums...), tail...)
	}
	events := dedupedEvents("1", w.start(), w.end())
	sql := fmt.Sprintf(`INSERT INTO {database}.%[1]s (ingest_window, %[2]s, rolled_through, checked_through)
SELECT iw AS ingest_window, %[3]s, toUInt32(0) AS rolled_through, toUInt32(0) AS checked_through FROM (
  SELECT %[4]s FROM (
    SELECT %[5]s FROM (%[6]s)
    UNION ALL
    SELECT %[7]s FROM {database}.%[1]s WHERE ingest_window = %[8]d AND merchant_id != %[9]s
  ) GROUP BY %[10]s HAVING %[11]s
) ARRAY JOIN [toUInt32(%[8]d), toUInt32(0)] AS iw`,
		r.table, strings.Join(r.columns(), ", "), strings.Join(out, ", "), strings.Join(outer, ", "), strings.Join(inner, ", "),
		r.rows(events), strings.Join(ledger, ", "), w, zeroUUID, strings.Join(group, ", "), strings.Join(having, " OR "))
	if rolled != 0 || checked != 0 {
		sql += fmt.Sprintf(`
UNION ALL
SELECT toUInt32(0) AS ingest_window, %s, toUInt32(%d) AS rolled_through, toUInt32(%d) AS checked_through`, r.mark, rolled, checked)
	}
	return sql
}

// digest names the state of window w's ledger: two passes from one state
// add the same rows, and the store takes them once.
func (r rollup) digest(w window) string {
	var cols []string
	cols = append(cols, r.keys...)
	for _, l := range r.last {
		cols = append(cols, "anyLast("+l+")")
	}
	for _, v := range r.sums {
		cols = append(cols, "sum("+v+")")
	}
	return fmt.Sprintf(`SELECT toUInt64(ifNull(groupBitXor(cityHash64(*)), 0)) FROM (SELECT %s FROM {database}.%s WHERE ingest_window = %d AND merchant_id != %s GROUP BY %s)`,
		strings.Join(cols, ", "), r.table, w, zeroUUID, strings.Join(r.keys, ", "))
}

// marks are a rollup's last window rolled up and last checked again; zero
// before its first.
func (s *Store) marks(ctx context.Context, r rollup) (rolled, checked window, err error) {
	err = s.query(ctx, "read rollup marks", fmt.Sprintf(`SELECT toUInt32(max(rolled_through)), toUInt32(max(checked_through)) FROM {database}.%s
WHERE ingest_window = 0 AND merchant_id = %s`, r.table, zeroUUID), func(rows interface{ Scan(...any) error }) error {
		var a, b uint32
		if err := rows.Scan(&a, &b); err != nil {
			return err
		}
		rolled, checked = window(a), window(b)
		return nil
	})
	return rolled, checked, err
}

// insertSettings make a pass one block, so one part: the running total, the
// ledger and the mark are seen together or not at all.
func insertSettings(token string) clickhouse.Settings {
	return clickhouse.Settings{
		"insert_deduplication_token":  token,
		"insert_deduplicate":          1,
		"min_insert_block_size_rows":  uint64(1) << 40,
		"min_insert_block_size_bytes": uint64(1) << 40,
		"max_insert_threads":          1,
	}
}

// passOver brings rollup r to window w's events; rolled and checked, when
// set, move its mark.
func (s *Store) passOver(ctx context.Context, r rollup, w, rolled, checked window) error {
	var digest uint64
	if err := s.query(ctx, "read rollup ledger", r.digest(w), func(rows interface{ Scan(...any) error }) error { return rows.Scan(&digest) }); err != nil {
		return err
	}
	token := fmt.Sprintf("%s/%d/%x/%d/%d", r.table, w, digest, rolled, checked)
	ctx = clickhouse.Context(ctx, clickhouse.WithSettings(insertSettings(token)))
	return s.fail(ctx, "roll up "+r.table, s.conn.Exec(ctx, s.resolve(r.pass(w, rolled, checked))))
}

// rollupBatch bounds the windows one RollUp passes over per rollup: a store
// far behind catches up over several runs.
const rollupBatch = 240

// RollUp passes over every ingest window due: each window not rolled up
// whose end is IngestMargin past, then each not checked again whose end is
// RecheckAfter past. It runs alone (a periodic job); two at once add each
// window's rows once.
func (s *Store) RollUp(ctx context.Context) error {
	if err := s.Availability(); err != nil {
		return err
	}
	now, err := s.serverNow(ctx)
	if err != nil {
		return err
	}
	for _, r := range rollups {
		rolled, checked, err := s.marks(ctx, r)
		if err != nil {
			return err
		}
		if rolled == 0 {
			first, err := s.firstWindow(ctx, now)
			if err != nil {
				return err
			}
			rolled, checked = first-1, first-1
		}
		// A first pass records how far rechecks stand too: on a new store,
		// before its first window.
		for i, w := 0, rolled+1; i < rollupBatch && !w.end().Add(IngestMargin).After(now); i, w = i+1, w+1 {
			if !w.end().Add(RecheckAfter).After(now) && checked == w-1 {
				checked = w
			}
			if err := s.passOver(ctx, r, w, w, checked); err != nil {
				return err
			}
			rolled = w
		}
		for i, w := 0, checked+1; i < rollupBatch && w <= rolled && !w.end().Add(RecheckAfter).After(now); i, w = i+1, w+1 {
			if err := s.passOver(ctx, r, w, 0, w); err != nil {
				return err
			}
		}
	}
	return nil
}

// Rebuild passes over the ingest windows from from to to again, as a recheck
// does: raw events are the record, and a window's rollups are brought to
// them while its ledger is kept (LedgerKept). It refuses older windows.
func (s *Store) Rebuild(ctx context.Context, from, to time.Time) error {
	now, err := s.serverNow(ctx)
	if err != nil {
		return err
	}
	if from.Before(now.Add(-LedgerKept + RollupWindow)) {
		return fmt.Errorf("eventstore: usage is rolled up again only for the last %s", LedgerKept)
	}
	for _, r := range rollups {
		rolled, _, err := s.marks(ctx, r)
		if err != nil {
			return err
		}
		first, err := windowOf(from)
		if err != nil {
			return err
		}
		last, err := windowOf(to)
		if err != nil {
			return err
		}
		for w := first; w <= last && w <= rolled; w++ {
			if err := s.passOver(ctx, r, w, 0, 0); err != nil {
				return err
			}
		}
	}
	return nil
}

// serverNow is ClickHouse's clock, which stamps ingested_at.
func (s *Store) serverNow(ctx context.Context) (time.Time, error) {
	var now time.Time
	err := s.query(ctx, "read the store's clock", "SELECT now64(6)", func(rows interface{ Scan(...any) error }) error { return rows.Scan(&now) })
	return now.UTC(), err
}

// firstWindow is where a store's first roll-up starts: the window of its
// earliest event still kept and LedgerKept old at most, or the current one.
func (s *Store) firstWindow(ctx context.Context, now time.Time) (window, error) {
	var earliest *time.Time
	err := s.query(ctx, "read the earliest usage", "SELECT minOrNull(ingested_at) FROM {database}.usage_events",
		func(rows interface{ Scan(...any) error }) error { return rows.Scan(&earliest) })
	if err != nil {
		return 0, err
	}
	floor, err := windowOf(now.Add(-LedgerKept + RollupWindow))
	if err != nil {
		return 0, err
	}
	if earliest == nil {
		return windowOf(now.Add(-IngestMargin - RollupWindow))
	}
	first, err := windowOf(*earliest)
	return max(first, floor), err
}
