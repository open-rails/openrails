package eventstore

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/big"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
)

// ErrUnavailable is a read or write the event store could not serve: what
// needs it answers 503 and is retried.
var ErrUnavailable = apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "the event store is unavailable; retry")

// fail classifies a store error: anything but a ClickHouse exception (a
// refused query) is the store being out of reach.
func fail(what string, err error) error {
	if err == nil {
		return nil
	}
	var ex *clickhouse.Exception
	if errors.As(err, &ex) || errors.Is(err, context.Canceled) {
		return fmt.Errorf("eventstore: %s: %w", what, err)
	}
	return errors.Join(ErrUnavailable, fmt.Errorf("eventstore: %s: %w", what, err))
}

func (s *Store) fail(ctx context.Context, what string, err error) error {
	wrapped := fail(what, err)
	if errors.Is(wrapped, ErrUnavailable) && ctx.Err() == nil {
		s.markDown()
	}
	return wrapped
}

// query runs a read on the context's merchant, scanning each row.
func (s *Store) query(ctx context.Context, what, sql string, scan func(rows interface{ Scan(...any) error }) error) error {
	if err := s.Availability(); err != nil {
		return err
	}
	rows, err := s.conn.Query(ctx, s.resolve(sql))
	if err != nil {
		return s.fail(ctx, what, err)
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return s.fail(ctx, what, err)
		}
	}
	return s.fail(ctx, what, rows.Err())
}

func (s *Store) merchant(ctx context.Context) (string, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return "", err
	}
	return uuidLiteral(uuid.UUID(mid)), nil
}

const rollupReadMarks = "max(rolled_through), max(checked_through), now64(6)"

// readRollup reads rollup r for one merchant: the
// running total and the mark in one scan, then the raw events taken after
// the mark (those of where). read builds the read over a source of the
// rollup's rows: it selects merchant_id first, then dest's columns, then
// rollupReadMarks, and lets the mark row (merchant 0) through. add takes
// a data row, scanned into dest.
func (s *Store) readRollup(ctx context.Context, what string, r rollup, where string, read func(src string) string, dest []any, add func()) error {
	var merchant uuid.UUID
	var rolled, checked uint32
	var now time.Time
	row := append(append([]any{&merchant}, dest...), &rolled, &checked, &now)
	var mark window
	var gap error
	scan := func(rows interface{ Scan(...any) error }) error {
		if err := rows.Scan(row...); err != nil {
			return err
		}
		if merchant == uuid.Nil {
			mark = window(rolled)
			gap = s.rollupReadGap(r, mark, window(checked), now)
			return nil
		}
		add()
		return nil
	}
	if err := s.query(ctx, what, read("SELECT * FROM {database}."+r.table+" WHERE ingest_window = 0"), scan); err != nil {
		return err
	}
	if gap != nil {
		return gap
	}
	from := time.Unix(0, 0).UTC()
	if mark != 0 {
		from = mark.end()
	}
	tail := "SELECT *, toUInt32(0) AS rolled_through, toUInt32(0) AS checked_through FROM (" + r.rows(dedupedEvents(where, from, time.Time{})) + ")"
	return s.query(ctx, what, read(tail), scan)
}

func (s *Store) rollupReadGap(r rollup, rolled, checked window, now time.Time) error {
	if rolled != 0 && (rolled.end().Before(now.Add(-s.EventsKept())) ||
		checked < rolled && checked.end().Before(now.Add(-LedgerKept))) {
		return &RollupGap{Table: r.table, Start: checked.end(), Cause: "the rollup has unresolved ingest windows"}
	}
	return nil
}

// readRollupView reads rollup r from its running total (window 0, with its
// mark row) and then from tailTable for ingest windows after the mark (or all
// windows before the first rollup). Views use this to avoid scanning raw
// usage_events; exact billing reads always use readRollup.
func (s *Store) readRollupView(ctx context.Context, what string, r rollup, tailTable string, read func(src string, withMark bool) string, dest []any, add func()) error {
	var merchant uuid.UUID
	var through uint32
	row := append(append([]any{&merchant}, dest...), &through)
	var mark window
	marked := false
	scan := func(rows interface{ Scan(...any) error }) error {
		if err := rows.Scan(row...); err != nil {
			return err
		}
		if merchant == uuid.Nil {
			mark, marked = window(through), true
			return nil
		}
		add()
		return nil
	}
	if err := s.query(ctx, what, read("SELECT * FROM {database}."+r.table+" WHERE ingest_window = 0", true), scan); err != nil {
		return err
	}
	tailCond := "ingest_window >= 0"
	if marked {
		tailCond = fmt.Sprintf("ingest_window > %d", mark)
	}
	tail := "SELECT *, toUInt32(0) AS rolled_through FROM {database}." + tailTable + " WHERE " + tailCond
	return s.query(ctx, what, read(tail, false), scan)
}

// orMark lets a rollup's mark row through a read's filter.
func orMark(filter string) string { return "(" + filter + ") OR merchant_id = " + zeroUUID }

// rollupOf is the rollup of table.
func rollupOf(table string) rollup {
	for _, r := range rollups {
		if r.table == table {
			return r
		}
	}
	panic("eventstore: no rollup " + table)
}

// LimitRow is what usage took of one limit window, or of one bucket of a
// rolling or rate limit.
type LimitRow struct {
	CustomerID     billing.CustomerID
	Key            string
	WindowStartsAt time.Time
	Units          int64
}

// LimitUsage are the customers' limit rows of windows that end after since or
// never: every current window, and the buckets back to since.
func (s *Store) LimitUsage(ctx context.Context, customers []billing.CustomerID, since time.Time) ([]LimitRow, error) {
	mid, err := s.merchant(ctx)
	if err != nil {
		return nil, err
	}
	var out []LimitRow
	for chunk := range slices.Chunk(customers, customerChunk) {
		who := fmt.Sprintf("merchant_id = %s AND customer_id IN (%s)", mid, customerList(chunk))
		rows, err := s.limitRows(ctx, who, fmt.Sprintf("%s AND (window_ends_at IS NULL OR window_ends_at > %s)", who, timeLiteral(since)))
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
	}
	return out, nil
}

// customerChunk bounds the customers one read names, twice in its raw tail's
// query: well inside ClickHouse's max_query_size.
const customerChunk = 1000

// LimitUnits are one customer's rows of one limit whose windows start within
// [from, to].
func (s *Store) LimitUnits(ctx context.Context, customer billing.CustomerID, key string, from, to time.Time) ([]LimitRow, error) {
	mid, err := s.merchant(ctx)
	if err != nil {
		return nil, err
	}
	who := fmt.Sprintf("merchant_id = %s AND customer_id = %s", mid, uuidLiteral(uuid.UUID(customer)))
	return s.limitRows(ctx, who, fmt.Sprintf("%s AND limit_key = %s AND window_starts_at BETWEEN %s AND %s", who, stringLiteral(key), timeLiteral(from), timeLiteral(to)))
}

// Rollups sum quantities and units as Int128, exactly: an Int64 sum wraps
// silently, and a limit would read room under it. Reads saturate them to
// int64 in Go, because ClickHouse's compiled expressions (any run after the
// third) order Int128 in least/greatest as unsigned.

// saturate is n clamped to int64.
func saturate(n *big.Int) int64 {
	v, _ := clamped(n)
	return v
}

// clamped is n clamped to int64, and whether it was past it.
func clamped(n *big.Int) (int64, bool) {
	switch {
	case n.IsInt64():
		return n.Int64(), false
	case n.Sign() > 0:
		return math.MaxInt64, true
	}
	return math.MinInt64, true
}

// periodSums are a period total's quantity and stated amount, clamped, and
// whether either was past int64.
func periodSums(quantity, stated *big.Int) (int64, int64, bool) {
	q, qOver := clamped(quantity)
	s, sOver := clamped(stated)
	return q, s, qOver || sOver
}

func (s *Store) limitRows(ctx context.Context, who, filter string) ([]LimitRow, error) {
	return s.scanLimitRows(func(dest []any, add func()) error {
		return s.readRollup(ctx, "read limit usage", rollupOf("limit_usage"), who, func(src string) string {
			return `SELECT merchant_id, customer_id, limit_key, window_starts_at, sum(units), ` + rollupReadMarks + ` FROM (` + src + `)
WHERE ` + orMark(filter) + ` GROUP BY merchant_id, customer_id, limit_key, window_starts_at`
		}, dest, add)
	})
}

func (s *Store) limitRowsView(ctx context.Context, filter string) ([]LimitRow, error) {
	return s.scanLimitRows(func(dest []any, add func()) error {
		return s.readRollupView(ctx, "read limit usage for view", rollupOf("limit_usage"), "limit_usage_tail", func(src string, withMark bool) string {
			cond := filter
			if withMark {
				cond = orMark(filter)
			}
			return `SELECT merchant_id, customer_id, limit_key, window_starts_at, sum(units), max(rolled_through) FROM (` + src + `)
WHERE ` + cond + ` GROUP BY merchant_id, customer_id, limit_key, window_starts_at`
		}, dest, add)
	})
}

func (s *Store) scanLimitRows(run func(dest []any, add func()) error) ([]LimitRow, error) {
	sums := map[LimitRow]*big.Int{}
	var order []LimitRow
	var r LimitRow
	var customer uuid.UUID
	var units big.Int
	err := run([]any{&customer, &r.Key, &r.WindowStartsAt, &units}, func() {
		k := LimitRow{CustomerID: billing.CustomerID(customer), Key: r.Key, WindowStartsAt: r.WindowStartsAt.UTC()}
		if sums[k] == nil {
			sums[k] = new(big.Int)
			order = append(order, k)
		}
		sums[k].Add(sums[k], &units)
	})
	out := make([]LimitRow, 0, len(order))
	for _, k := range order {
		k.Units = saturate(sums[k])
		out = append(out, k)
	}
	slices.SortFunc(out, func(a, b LimitRow) int {
		if c := strings.Compare(a.Key, b.Key); c != 0 {
			return c
		}
		return a.WindowStartsAt.Compare(b.WindowStartsAt)
	})
	return out, err
}

// HistoryBucket is the length of a usage history bucket: a UTC quarter
// hour. Every zone's offset is a whole number of quarter hours, so its hours
// and days are whole buckets.
const HistoryBucket = 15 * time.Minute

// UsageBucket is one row of usage history: a bucket's events of one type
// (Meter "": Requests and Stated), or what
// they took of one meter cell under one price version in one pricing period
// (Requests, Quantity, Stated). The store keeps quantities only: Amount, and
// Discount where a volume tier's price fell, are what the money service
// prices a row at when it reads it.
// BucketAt is the bucket's start, or read in a zone the first instant of the
// zone's day (calendarutil.DayStart). Read from raw events by invoker
// (UsageEvents), a row is one invoker's events of one type, or what they
// took of one meter cell.
type UsageBucket struct {
	CustomerID                 billing.CustomerID
	BucketAt                   time.Time
	Currency, EventType        string
	Meter, Cell                string
	PriceID                    uuid.UUID
	PeriodStartsAt             time.Time
	Invoker                    string
	Requests, Quantity, Stated int64
	Amount, Discount           int64
}

// Cost is what a row's usage cost: its charges priced, less the volume
// discount.
func (b UsageBucket) Cost() int64 { return b.Amount - b.Discount }

// HistoryFilter selects usage: one customer (all when zero), one currency
// (all when empty), the buckets that start in [From, To). With a Zone,
// ClickHouse groups the buckets into the zone's dates as they are read, so a
// zone change regroups all history.
type HistoryFilter struct {
	CustomerID billing.CustomerID
	Currency   string
	From, To   time.Time
	Zone       *time.Location
}

func (f HistoryFilter) where(mid, at string) string {
	w := []string{"merchant_id = " + mid, at + " >= " + timeLiteral(f.From), at + " < " + timeLiteral(f.To)}
	if !f.CustomerID.IsZero() {
		w = append(w, "customer_id = "+uuidLiteral(uuid.UUID(f.CustomerID)))
	}
	if f.Currency != "" {
		w = append(w, "currency = "+stringLiteral(f.Currency))
	}
	return strings.Join(w, " AND ")
}

// bucket is the expression a filter groups an instant column by: its quarter
// hour, or with a zone its date there at UTC midnight (placed at its DayStart
// as read, as PostgreSQL resolves a midnight a clock change skips or
// repeats).
func (f HistoryFilter) bucket(at string) string {
	if f.Zone == nil {
		return "toStartOfFifteenMinutes(" + at + ")"
	}
	return "toDateTime(toDate(" + at + ", " + stringLiteral(f.Zone.String()) + "), 'UTC')"
}

// dayStart places a row read by zone at its day's first instant.
func (f HistoryFilter) dayStart(at time.Time) time.Time {
	at = at.UTC()
	if f.Zone == nil {
		return at
	}
	return calendarutil.DayStart(at.Year(), at.Month(), at.Day(), f.Zone).UTC()
}

// UsageHistory are the history rows a filter selects, summed by key: by
// bucket, or by the filter's zone's days; a meter cell's rows by price
// version and pricing period too.
func (s *Store) UsageHistory(ctx context.Context, f HistoryFilter) ([]UsageBucket, error) {
	mid, err := s.merchant(ctx)
	if err != nil {
		return nil, err
	}
	who := "merchant_id = " + mid
	if !f.CustomerID.IsZero() {
		who += " AND customer_id = " + uuidLiteral(uuid.UUID(f.CustomerID))
	}
	return s.historyBuckets(ctx, f, who, func(src string) string {
		return `SELECT merchant_id, customer_id, ` + f.bucket("bucket_at") + ` AS b, currency, event_type, meter, cell, price_id, period_starts_at, '',
       sum(requests), sum(quantity), sum(stated), ` + rollupReadMarks + `
FROM (` + src + `) WHERE ` + orMark(f.where(mid, "bucket_at")) + `
GROUP BY merchant_id, customer_id, b, currency, event_type, meter, cell, price_id, period_starts_at`
	})
}

// historyBuckets reads history through read, summing the running total's
// rows and the tail's by key.
func (s *Store) historyBuckets(ctx context.Context, f HistoryFilter, who string, read func(src string) string) ([]UsageBucket, error) {
	type sums struct {
		requests         int64
		quantity, stated big.Int
	}
	totals := map[UsageBucket]*sums{}
	var order []UsageBucket
	var b UsageBucket
	var customer uuid.UUID
	var quantity, stated big.Int
	var requests int64
	err := s.readRollup(ctx, "read usage history", rollupOf("usage_history"), who, read,
		[]any{&customer, &b.BucketAt, &b.Currency, &b.EventType, &b.Meter, &b.Cell, &b.PriceID, &b.PeriodStartsAt, &b.Invoker,
			&requests, &quantity, &stated}, func() {
			k := b
			k.CustomerID, k.BucketAt, k.PeriodStartsAt = billing.CustomerID(customer), b.BucketAt.UTC(), b.PeriodStartsAt.UTC()
			t := totals[k]
			if t == nil {
				t = &sums{}
				totals[k] = t
				order = append(order, k)
			}
			t.requests = satAdd(t.requests, requests)
			t.quantity.Add(&t.quantity, &quantity)
			t.stated.Add(&t.stated, &stated)
		})
	out := make([]UsageBucket, 0, len(order))
	for _, k := range order {
		t := totals[k]
		if t.requests == 0 && t.quantity.Sign() == 0 && t.stated.Sign() == 0 {
			continue
		}
		k.BucketAt = f.dayStart(k.BucketAt)
		k.Requests = t.requests
		k.Quantity, k.Stated = saturate(&t.quantity), saturate(&t.stated)
		out = append(out, k)
	}
	return out, err
}

// satAdd is a + b clamped to int64.
func satAdd(a, b int64) int64 {
	switch {
	case b > 0 && a > math.MaxInt64-b:
		return math.MaxInt64
	case b < 0 && a < math.MinInt64-b:
		return math.MinInt64
	}
	return a + b
}

// UsageEvents are the raw usage events a filter selects (by occurred_at),
// deduplicated, summed by invoker and event type in history's buckets or the
// zone's days, beside what they took of each meter cell: what reads by
// invoker use, back EventsKept (RequireEventsKept). Emits both the event-level
// summary row and per-charge rows in a single usage_events FINAL scan.
func (s *Store) UsageEvents(ctx context.Context, f HistoryFilter) ([]UsageBucket, error) {
	mid, err := s.merchant(ctx)
	if err != nil {
		return nil, err
	}
	at := "toDateTime(occurred_at, 'UTC')"
	sql := `SELECT customer_id, ` + f.bucket(at) + ` AS b, currency, event_type,
       meter, cell, price_id, period, invoker,
       sum(toInt64(sign)), sum(toInt128(qty)), sum(toInt128(st))
FROM {database}.usage_events FINAL
ARRAY JOIN
       arrayConcat([toUInt8(0)], arrayMap(_ -> toUInt8(1), charges.meter)) AS is_charge,
       arrayConcat([toLowCardinality('')], charges.meter) AS meter,
       arrayConcat([''], charges.cell) AS cell,
       arrayConcat([toUUID('00000000-0000-0000-0000-000000000000')], charges.price_id) AS price_id,
       arrayConcat([toDateTime64(0, 6, 'UTC')], arrayMap(_ -> period_starts_at, charges.meter)) AS period,
       arrayConcat([toInt64(0)], charges.quantity) AS qty,
       arrayConcat([ifNull(stated, toInt64(0))], charges.stated) AS st
WHERE ` + f.where(mid, "occurred_at") + ` AND outcome != 'refused'
GROUP BY customer_id, b, currency, event_type, is_charge, meter, cell, price_id, period, invoker
HAVING sum(toInt64(sign)) > 0`
	return s.buckets(ctx, "read usage events", f, sql)
}

// buckets reads sql's rows as UsageBuckets: customer_id, bucket, currency,
// event_type, meter, cell, price_id, period_starts_at, invoker, requests,
// quantity and stated, in that order.
func (s *Store) buckets(ctx context.Context, what string, f HistoryFilter, sql string) ([]UsageBucket, error) {
	var out []UsageBucket
	err := s.query(ctx, what, sql, func(rows interface{ Scan(...any) error }) error {
		var b UsageBucket
		var customer uuid.UUID
		var quantity, stated big.Int
		if err := rows.Scan(&customer, &b.BucketAt, &b.Currency, &b.EventType, &b.Meter, &b.Cell, &b.PriceID, &b.PeriodStartsAt, &b.Invoker,
			&b.Requests, &quantity, &stated); err != nil {
			return err
		}
		b.CustomerID, b.BucketAt, b.PeriodStartsAt = billing.CustomerID(customer), f.dayStart(b.BucketAt), b.PeriodStartsAt.UTC()
		b.Quantity, b.Stated = saturate(&quantity), saturate(&stated)
		out = append(out, b)
		return nil
	})
	return out, err
}

// ListPeriodUsageEvents reads the active raw usage events stored in
// usage_events for one customer, currency, and pricing period. Compensating
// (-1) and replacement (+1) revision rows are collapsed per root event so
// voided events are omitted and amended events return their latest active
// revision. Returns an empty slice when raw events for the period have aged
// out past EventsKeptDays.
func (s *Store) ListPeriodUsageEvents(ctx context.Context, customer billing.CustomerID, currency string, periodStartsAt time.Time) ([]UsageEvent, error) {
	mid, err := s.merchant(ctx)
	if err != nil {
		return nil, err
	}
	sql := fmt.Sprintf(`SELECT event_id, customer_id, currency, event_type, invoker, toString(outcome), sign, revision, supersedes_event_id, toString(refusal), source, id, stream_id, occurred_at,
       admitted_at, ingested_at, period_starts_at, properties, stated, charges.meter, charges.cell, charges.price_id, charges.quantity, charges.stated
FROM {database}.usage_events FINAL
WHERE merchant_id = %s
  AND customer_id = %s
  AND currency = %s
  AND period_starts_at = %s
  AND outcome != 'refused'
  AND erased = 0
ORDER BY occurred_at, event_id`,
		mid, uuidLiteral(uuid.UUID(customer)), stringLiteral(currency), timeLiteral(periodStartsAt))

	type rootState struct {
		netSign int
		rev     uint32
		latest  UsageEvent
		hasPos  bool
	}
	byRoot := map[uuid.UUID]*rootState{}
	var order []uuid.UUID
	err = s.query(ctx, "list period usage events", sql, func(rows interface{ Scan(...any) error }) error {
		var e UsageEvent
		var cust uuid.UUID
		var outcome, refusal string
		var meter, cell []string
		var price []uuid.UUID
		var quantity, stated []int64
		if err := rows.Scan(&e.EventID, &cust, &e.Currency, &e.EventType, &e.Invoker, &outcome, &e.Sign, &e.Revision, &e.SupersedesEventID, &refusal, &e.Source, &e.ID, &e.StreamID, &e.OccurredAt,
			&e.AdmittedAt, &e.IngestedAt, &e.PeriodStartsAt, &e.Properties, &e.Stated, &meter, &cell, &price, &quantity, &stated); err != nil {
			return err
		}
		e.CustomerID, e.Outcome, e.Refusal = billing.CustomerID(cust), UsageOutcome(outcome), billing.ErrorCode(refusal)
		e.OccurredAt, e.AdmittedAt, e.IngestedAt, e.PeriodStartsAt = e.OccurredAt.UTC(), e.AdmittedAt.UTC(), e.IngestedAt.UTC(), e.PeriodStartsAt.UTC()
		for i := range meter {
			e.Charges = append(e.Charges, UsageCharge{Meter: meter[i], Cell: cell[i], PriceID: price[i], Quantity: quantity[i], Stated: stated[i]})
		}
		sign := int(e.Sign)
		if sign == 0 {
			sign = 1
		}
		rootID := e.EventID
		if e.SupersedesEventID != uuid.Nil {
			rootID = e.SupersedesEventID
		}
		st := byRoot[rootID]
		if st == nil {
			st = &rootState{}
			byRoot[rootID] = st
			order = append(order, rootID)
		}
		st.netSign += sign
		if sign > 0 && (!st.hasPos || e.Revision >= st.rev) {
			st.rev = e.Revision
			st.latest = e
			st.hasPos = true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := make([]UsageEvent, 0, len(order))
	for _, rootID := range order {
		st := byRoot[rootID]
		if st.netSign > 0 && st.hasPos {
			out = append(out, st.latest)
		}
	}
	return out, nil
}

// PeriodUsage is a customer's usage of one meter cell under one price
// version in a pricing period, named by its start: a running total of
// usage_periods, or what of it occurred before an instant. Overflow is a
// total past int64 (9.2 trillion units of micro-units): Quantity and Stated
// are then clamped and price nothing true.
type PeriodUsage struct {
	CustomerID       billing.CustomerID
	Currency         string
	PeriodStartsAt   time.Time
	Meter, Cell      string
	PriceID          uuid.UUID
	Quantity, Stated int64
	Overflow         bool
}

// UsagePeriods are the customers' running totals in a currency of the
// pricing periods that start at or after startedFrom, by meter cell and
// price version: what postings price, less what they took.
func (s *Store) UsagePeriods(ctx context.Context, customers []billing.CustomerID, currency string, startedFrom time.Time) ([]PeriodUsage, error) {
	mid, err := s.merchant(ctx)
	if err != nil {
		return nil, err
	}
	var out []PeriodUsage
	for chunk := range slices.Chunk(customers, customerChunk) {
		who := fmt.Sprintf("merchant_id = %s AND customer_id IN (%s)", mid, customerList(chunk))
		filter := fmt.Sprintf("%s AND currency = %s AND meter != '' AND period_starts_at >= %s", who, stringLiteral(currency), timeLiteral(startedFrom))
		rows, err := s.periodTotals(ctx, "read usage periods", rollupOf("usage_periods"), who, func(src string) string {
			return `SELECT merchant_id, customer_id, currency, period_starts_at, meter, cell, price_id, sum(quantity), sum(stated), ` + rollupReadMarks + `
FROM (` + src + `) WHERE ` + orMark(filter) + ` GROUP BY merchant_id, customer_id, currency, period_starts_at, meter, cell, price_id`
		})
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
	}
	return out, nil
}

// UsagePeriodsForView reads per-period running totals for admission views from
// usage_periods (rolled up) plus the pre-aggregated usage_periods_tail for
// unrolled windows. When customers is empty, it issues one merchant-wide read
// for the currency. Exact billing reads (postings, invoices, PendingUsage) use
// UsagePeriods instead.
func (s *Store) UsagePeriodsForView(ctx context.Context, customers []billing.CustomerID, currency string, startedFrom time.Time) ([]PeriodUsage, error) {
	mid, err := s.merchant(ctx)
	if err != nil {
		return nil, err
	}
	query := func(who string) ([]PeriodUsage, error) {
		filter := fmt.Sprintf("%s AND currency = %s AND meter != '' AND period_starts_at >= %s", who, stringLiteral(currency), timeLiteral(startedFrom))
		return s.periodTotalsView(ctx, "read usage periods for view", rollupOf("usage_periods"), "usage_periods_tail", func(src string, withMark bool) string {
			cond := filter
			if withMark {
				cond = orMark(filter)
			}
			return `SELECT merchant_id, customer_id, currency, period_starts_at, meter, cell, price_id, sum(quantity), sum(stated), max(rolled_through)
FROM (` + src + `) WHERE ` + cond + ` GROUP BY merchant_id, customer_id, currency, period_starts_at, meter, cell, price_id`
		})
	}
	if len(customers) == 0 {
		return query("merchant_id = " + mid)
	}
	var out []PeriodUsage
	for chunk := range slices.Chunk(customers, customerChunk) {
		who := fmt.Sprintf("merchant_id = %s AND customer_id IN (%s)", mid, customerList(chunk))
		rows, err := query(who)
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
	}
	return out, nil
}

// periodTotals reads per-period quantities from rollup r through read,
// summing the running total's rows and the tail's by key.
func (s *Store) periodTotals(ctx context.Context, what string, r rollup, who string, read func(src string) string) ([]PeriodUsage, error) {
	return s.scanPeriodTotals(func(dest []any, add func()) error {
		return s.readRollup(ctx, what, r, who, read, dest, add)
	})
}

func (s *Store) periodTotalsView(ctx context.Context, what string, r rollup, tailTable string, read func(src string, withMark bool) string) ([]PeriodUsage, error) {
	return s.scanPeriodTotals(func(dest []any, add func()) error {
		return s.readRollupView(ctx, what, r, tailTable, read, dest, add)
	})
}

func (s *Store) scanPeriodTotals(run func(dest []any, add func()) error) ([]PeriodUsage, error) {
	type sums struct{ quantity, stated big.Int }
	totals := map[PeriodUsage]*sums{}
	var order []PeriodUsage
	var p PeriodUsage
	var customer uuid.UUID
	var quantity, stated big.Int
	err := run([]any{&customer, &p.Currency, &p.PeriodStartsAt, &p.Meter, &p.Cell, &p.PriceID, &quantity, &stated}, func() {
		k := PeriodUsage{CustomerID: billing.CustomerID(customer), Currency: p.Currency, PeriodStartsAt: p.PeriodStartsAt.UTC(), Meter: p.Meter, Cell: p.Cell, PriceID: p.PriceID}
		t := totals[k]
		if t == nil {
			t = &sums{}
			totals[k] = t
			order = append(order, k)
		}
		t.quantity.Add(&t.quantity, &quantity)
		t.stated.Add(&t.stated, &stated)
	})
	out := make([]PeriodUsage, 0, len(order))
	for _, k := range order {
		k.Quantity, k.Stated, k.Overflow = periodSums(&totals[k].quantity, &totals[k].stated)
		out = append(out, k)
	}
	return out, err
}

// ChargeSpans are one customer's charges in the raw usage events of the
// quarter hours starting at quarters, deduplicated, summed by quarter hour,
// span between edges (sorted) and meter cell, price version and pricing
// period: what a read prices within a quarter hour, back EventsKept. A row's
// BucketAt is the later of its quarter hour's start and its span's first
// edge.
func (s *Store) ChargeSpans(ctx context.Context, customer billing.CustomerID, quarters, edges []time.Time) ([]UsageBucket, error) {
	if len(quarters) == 0 || len(edges) == 0 {
		return nil, nil
	}
	mid, err := s.merchant(ctx)
	if err != nil {
		return nil, err
	}
	list := func(ts []time.Time) string {
		out := make([]string, len(ts))
		for i, t := range ts {
			out[i] = timeLiteral(t)
		}
		return strings.Join(out, ", ")
	}
	quarter, e := "toDateTime64(toStartOfFifteenMinutes(occurred_at), 6, 'UTC')", "["+list(edges)+"]"
	sql := fmt.Sprintf(`SELECT customer_id, greatest(%[1]s, arrayElement(%[2]s, arrayCount(x -> x <= occurred_at, %[2]s))) AS b, currency, '',
       charges.meter AS meter, charges.cell AS cell, charges.price_id AS price_id, period_starts_at, '', sum(toInt64(sign)),
       sum(toInt128(charges.quantity)), sum(toInt128(charges.stated))
FROM {database}.usage_events FINAL ARRAY JOIN charges
WHERE merchant_id = %[3]s AND customer_id = %[4]s AND occurred_at >= %[5]s AND occurred_at < %[6]s AND %[1]s IN (%[7]s) AND outcome != 'refused'
GROUP BY customer_id, b, currency, meter, cell, price_id, period_starts_at
HAVING sum(toInt64(sign)) > 0`,
		quarter, e, mid, uuidLiteral(uuid.UUID(customer)), timeLiteral(quarters[0]), timeLiteral(quarters[len(quarters)-1].Add(HistoryBucket)), list(quarters))
	return s.buckets(ctx, "read usage charges", HistoryFilter{}, sql)
}

// UsageBefore is what of one customer's usage in a currency, in the pricing
// periods that start at or after periodsFrom, occurred before at: history's
// quarter hours before at's, and raw events of the quarter hour at falls in,
// which must still be kept (EventsKept): a caller cuts an older at to its
// quarter hour.
func (s *Store) UsageBefore(ctx context.Context, customer billing.CustomerID, currency string, periodsFrom, at time.Time) ([]PeriodUsage, error) {
	out, err := s.UsageBeforeEach(ctx, map[billing.CustomerID][]time.Time{customer: {at}}, currency, periodsFrom)
	if err != nil {
		return nil, err
	}
	return out[customer][0], nil
}

// UsageBeforeEach is UsageBefore for several customers, each before each of
// its own instants: out[c][i] is what occurred before cuts[c][i]. History and
// the raw events are each read once for up to instantChunk instants, every
// row tagged with the span between the read's instants it falls in; what
// occurred before an instant sums the spans before it.
func (s *Store) UsageBeforeEach(ctx context.Context, cuts map[billing.CustomerID][]time.Time, currency string, periodsFrom time.Time) (map[billing.CustomerID][][]PeriodUsage, error) {
	mid, err := s.merchant(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[billing.CustomerID][][]PeriodUsage, len(cuts))
	var customers []billing.CustomerID
	for c, at := range cuts {
		out[c] = make([][]PeriodUsage, len(at))
		if len(at) > 0 {
			customers = append(customers, c)
		}
	}
	slices.SortFunc(customers, func(a, b billing.CustomerID) int { return strings.Compare(a.String(), b.String()) })
	for len(customers) > 0 {
		n, instants := 1, len(cuts[customers[0]])
		for n < len(customers) && instants+len(cuts[customers[n]]) <= instantChunk {
			instants += len(cuts[customers[n]])
			n++
		}
		if err := s.usageBeforeChunk(ctx, mid, customers[:n], cuts, currency, periodsFrom, out); err != nil {
			return nil, err
		}
		customers = customers[n:]
	}
	return out, nil
}

// instantChunk bounds the instants one UsageBeforeEach read names: each adds
// an edge and a condition naming its customer, well inside ClickHouse's
// max_query_size.
const instantChunk = 500

// usageBeforeChunk is UsageBeforeEach of customers, into out.
func (s *Store) usageBeforeChunk(ctx context.Context, mid string, customers []billing.CustomerID, cuts map[billing.CustomerID][]time.Time, currency string,
	periodsFrom time.Time, out map[billing.CustomerID][][]PeriodUsage) error {
	// History's quarter hours before each instant's, up to each customer's
	// last; the raw events of an instant's quarter hour before it.
	tails := map[[2]time.Time][]billing.CustomerID{}
	customerIDs := make([]string, 0, len(customers))
	lastBuckets := make([]string, 0, len(customers))
	var buckets, edges []time.Time
	for _, c := range customers {
		var latest time.Time
		for _, at := range cuts[c] {
			at = at.UTC()
			bucket := at.Truncate(HistoryBucket)
			buckets = append(buckets, bucket)
			if bucket.After(latest) {
				latest = bucket
			}
			if span := [2]time.Time{bucket, at}; at.After(bucket) && !slices.Contains(tails[span], c) {
				tails[span] = append(tails[span], c)
				edges = append(edges, bucket, at)
			}
		}
		customerIDs = append(customerIDs, stringLiteral(c.String()))
		lastBuckets = append(lastBuckets, strconv.FormatInt(latest.Unix(), 10))
	}
	buckets, edges = sortedInstants(buckets), sortedInstants(edges)
	// One time bound for the history index, then each customer's bound
	// by lookup. The query planner need not expand a disjunction of
	// customer sets and time bounds for every distinct cutoff.
	before := fmt.Sprintf("bucket_at < %s AND toUnixTimestamp(bucket_at) < transform(toString(customer_id), [%s], [%s], toUInt32(0))",
		timeLiteral(buckets[len(buckets)-1]), strings.Join(customerIDs, ", "), strings.Join(lastBuckets, ", "))
	who := fmt.Sprintf("merchant_id = %s AND customer_id IN (%s)", mid, customerList(customers))
	history, err := s.historySpans(ctx, who, currency, periodsFrom, before, buckets)
	if err != nil {
		return err
	}
	raw := map[billing.CustomerID][]spanRow{}
	if len(tails) > 0 {
		var during []string
		for _, span := range slices.SortedFunc(maps.Keys(tails), func(a, b [2]time.Time) int { return cmp.Or(a[0].Compare(b[0]), a[1].Compare(b[1])) }) {
			during = append(during, fmt.Sprintf("customer_id IN (%s) AND occurred_at >= %s AND occurred_at < %s", customerList(tails[span]), timeLiteral(span[0]), timeLiteral(span[1])))
		}
		sql := fmt.Sprintf(`SELECT customer_id, toUInt32(arrayCount(x -> x <= occurred_at, %s)) AS edge, currency, period_starts_at, charges.meter AS meter,
       charges.cell AS cell, charges.price_id AS price_id, sum(toInt128(charges.quantity)), sum(toInt128(charges.stated))
FROM {database}.usage_events FINAL ARRAY JOIN charges
WHERE %s AND currency = %s AND period_starts_at >= %s AND (%s) AND outcome != 'refused'
GROUP BY customer_id, edge, currency, period_starts_at, meter, cell, price_id`, timeArray(edges), who, stringLiteral(currency), timeLiteral(periodsFrom), anyOf(during))
		if raw, err = s.rawSpans(ctx, sql); err != nil {
			return err
		}
	}
	// A row's edge counts the read's instants at or before it: history's
	// before bucket k are edges 0 to k, raw events in [bucket, at) those
	// after bucket's through at's.
	index := func(ts []time.Time, at time.Time) int {
		i, _ := slices.BinarySearchFunc(ts, at, time.Time.Compare)
		return i
	}
	for _, c := range customers {
		for i, at := range cuts[c] {
			at = at.UTC()
			bucket := at.Truncate(HistoryBucket)
			rows := spanSums(history[c], 0, index(buckets, bucket))
			if at.After(bucket) {
				rows = append(rows, spanSums(raw[c], index(edges, bucket)+1, index(edges, at))...)
			}
			out[c][i] = rows
		}
	}
	return nil
}

// spanRow is what of one line's usage fell in one span of a read's
// instants: edge counts those at or before it.
type spanRow struct {
	edge             int
	line             PeriodUsage
	quantity, stated *big.Int
}

// spanSums are rows' lines summed over edges from through to, in the order
// read.
func spanSums(rows []spanRow, from, to int) []PeriodUsage {
	type sums struct{ quantity, stated big.Int }
	totals := map[PeriodUsage]*sums{}
	var order []PeriodUsage
	for _, r := range rows {
		if r.edge < from || r.edge > to {
			continue
		}
		t := totals[r.line]
		if t == nil {
			t = &sums{}
			totals[r.line] = t
			order = append(order, r.line)
		}
		t.quantity.Add(&t.quantity, r.quantity)
		t.stated.Add(&t.stated, r.stated)
	}
	out := make([]PeriodUsage, 0, len(order))
	for _, k := range order {
		k.Quantity, k.Stated, k.Overflow = periodSums(&totals[k].quantity, &totals[k].stated)
		out = append(out, k)
	}
	return out
}

// historySpans are usagePositions' rows by customer, each tagged with the
// edges at or before its quarter hour.
func (s *Store) historySpans(ctx context.Context, who, currency string, periodsFrom time.Time, before string, edges []time.Time) (map[billing.CustomerID][]spanRow, error) {
	out := map[billing.CustomerID][]spanRow{}
	var customer uuid.UUID
	var edge uint32
	var p PeriodUsage
	var quantity, stated big.Int
	err := s.readRollup(ctx, "read usage history", rollupOf("usage_history"), who, func(src string) string {
		return `SELECT merchant_id, customer_id, toUInt32(arrayCount(x -> x <= bucket_at, ` + timeArray(edges) + `)) AS edge, currency, period_starts_at, meter, cell, price_id,
       sum(quantity), sum(stated), ` + rollupReadMarks + `
FROM (` + src + `) WHERE ` + orMark(positionsFilter(who, currency, periodsFrom, before)) + ` GROUP BY merchant_id, customer_id, edge, currency, period_starts_at, meter, cell, price_id`
	}, []any{&customer, &edge, &p.Currency, &p.PeriodStartsAt, &p.Meter, &p.Cell, &p.PriceID, &quantity, &stated}, func() {
		c := billing.CustomerID(customer)
		line := PeriodUsage{CustomerID: c, Currency: p.Currency, PeriodStartsAt: p.PeriodStartsAt.UTC(), Meter: p.Meter, Cell: p.Cell, PriceID: p.PriceID}
		out[c] = append(out[c], spanRow{edge: int(edge), line: line, quantity: new(big.Int).Set(&quantity), stated: new(big.Int).Set(&stated)})
	})
	return out, err
}

// rawSpans are a raw events read's rows by customer: customer, edge, then a
// line and its sums.
func (s *Store) rawSpans(ctx context.Context, sql string) (map[billing.CustomerID][]spanRow, error) {
	out := map[billing.CustomerID][]spanRow{}
	err := s.query(ctx, "read usage events", sql, func(rows interface{ Scan(...any) error }) error {
		var customer uuid.UUID
		var edge uint32
		var p PeriodUsage
		quantity, stated := new(big.Int), new(big.Int)
		if err := rows.Scan(&customer, &edge, &p.Currency, &p.PeriodStartsAt, &p.Meter, &p.Cell, &p.PriceID, quantity, stated); err != nil {
			return err
		}
		c := billing.CustomerID(customer)
		line := PeriodUsage{CustomerID: c, Currency: p.Currency, PeriodStartsAt: p.PeriodStartsAt.UTC(), Meter: p.Meter, Cell: p.Cell, PriceID: p.PriceID}
		out[c] = append(out[c], spanRow{edge: int(edge), line: line, quantity: quantity, stated: stated})
		return nil
	})
	return out, err
}

// sortedInstants are ts in order, once each.
func sortedInstants(ts []time.Time) []time.Time {
	slices.SortFunc(ts, time.Time.Compare)
	return slices.CompactFunc(ts, time.Time.Equal)
}

// timeArray is a ClickHouse array of instants.
func timeArray(ts []time.Time) string {
	out := make([]string, len(ts))
	for i, t := range ts {
		out[i] = timeLiteral(t)
	}
	return "[" + strings.Join(out, ", ") + "]"
}

// anyOf is the disjunction of conditions.
func anyOf(conditions []string) string { return "(" + strings.Join(conditions, ") OR (") + ")" }

// UsagePositions are what of the selected usage occurred before at, which
// starts a quarter hour, in the pricing periods that start at or after
// periodsFrom: where reads price buckets from. All customers when customer is
// zero, all currencies when currency is empty.
func (s *Store) UsagePositions(ctx context.Context, customer billing.CustomerID, currency string, periodsFrom, at time.Time) ([]PeriodUsage, error) {
	mid, err := s.merchant(ctx)
	if err != nil {
		return nil, err
	}
	who := "merchant_id = " + mid
	if !customer.IsZero() {
		who += " AND customer_id = " + uuidLiteral(uuid.UUID(customer))
	}
	return s.usagePositions(ctx, who, currency, periodsFrom, "bucket_at < "+timeLiteral(at))
}

// usagePositions are UsagePositions of the customers who selects, of the
// quarter hours before selects.
func (s *Store) usagePositions(ctx context.Context, who, currency string, periodsFrom time.Time, before string) ([]PeriodUsage, error) {
	return s.periodTotals(ctx, "read usage history", rollupOf("usage_history"), who, func(src string) string {
		return `SELECT merchant_id, customer_id, currency, period_starts_at, meter, cell, price_id, sum(quantity), sum(stated), ` + rollupReadMarks + `
FROM (` + src + `) WHERE ` + orMark(positionsFilter(who, currency, periodsFrom, before)) + ` GROUP BY merchant_id, customer_id, currency, period_starts_at, meter, cell, price_id`
	})
}

// positionsFilter selects usagePositions' rows: who's priced usage of
// currency (any when empty) in the periods from periodsFrom, of the quarter
// hours before selects.
func positionsFilter(who, currency string, periodsFrom time.Time, before string) string {
	w := []string{who, "meter != ''", "period_starts_at >= " + timeLiteral(periodsFrom),
		"bucket_at >= " + timeLiteral(periodsFrom.Truncate(HistoryBucket)), before}
	if currency != "" {
		w = append(w, "currency = "+stringLiteral(currency))
	}
	return strings.Join(w, " AND ")
}

func customerList(customers []billing.CustomerID) string {
	who := make([]string, 0, len(customers))
	for _, c := range customers {
		who = append(who, uuidLiteral(uuid.UUID(c)))
	}
	slices.Sort(who)
	return strings.Join(slices.Compact(who), ", ")
}

// UsageExists reports whether the merchant has usage of any of eventTypes:
// a meter that read it may not change what it means. Raw events hold what
// the rollups do not yet.
func (s *Store) UsageExists(ctx context.Context, eventTypes []string) (bool, error) {
	mid, err := s.merchant(ctx)
	if err != nil {
		return false, err
	}
	types := make([]string, 0, len(eventTypes))
	for _, t := range eventTypes {
		types = append(types, stringLiteral(t))
	}
	if len(types) == 0 {
		return false, nil
	}
	in := strings.Join(types, ", ")
	sql := fmt.Sprintf(`SELECT count() > 0 FROM (
SELECT 1 FROM {database}.usage_history WHERE ingest_window = 0 AND merchant_id = %[1]s AND event_type IN (%[2]s) LIMIT 1
UNION ALL
SELECT 1 FROM {database}.usage_events WHERE merchant_id = %[1]s AND event_type IN (%[2]s) AND outcome != 'refused' LIMIT 1)`, mid, in)
	var found bool
	err = s.query(ctx, "read usage activity", sql, func(rows interface{ Scan(...any) error }) error { return rows.Scan(&found) })
	return found, err
}

// UsageExistsBetween checks recent intake at exact event times.
func (s *Store) UsageExistsBetween(ctx context.Context, eventType string, from, until time.Time) (bool, error) {
	mid, err := s.merchant(ctx)
	if err != nil {
		return false, err
	}
	sql := fmt.Sprintf(`SELECT count() > 0 FROM (
SELECT 1 FROM {database}.usage_events
WHERE merchant_id = %s AND event_type = %s AND occurred_at >= %s AND occurred_at < %s LIMIT 1)`,
		mid, stringLiteral(eventType), timeLiteral(from), timeLiteral(until))
	var found bool
	err = s.query(ctx, "read recent usage activity", sql, func(rows interface{ Scan(...any) error }) error { return rows.Scan(&found) })
	return found, err
}

// stringLiteral quotes text for a query.
func stringLiteral(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`, "\x00", `\0`, "\n", `\n`, "\r", `\r`).Replace(s) + "'"
}

// LastUsage is the start of the bucket of each event type's latest usage.
func (s *Store) LastUsage(ctx context.Context, eventTypes []string) (map[string]time.Time, error) {
	out := map[string]time.Time{}
	if len(eventTypes) == 0 {
		return out, nil
	}
	mid, err := s.merchant(ctx)
	if err != nil {
		return nil, err
	}
	types := make([]string, 0, len(eventTypes))
	for _, t := range eventTypes {
		types = append(types, stringLiteral(t))
	}
	in := strings.Join(types, ", ")
	sql := fmt.Sprintf(`SELECT event_type, max(at) FROM (
SELECT toString(event_type) AS event_type, max(bucket_at) AS at FROM {database}.usage_history WHERE ingest_window = 0 AND merchant_id = %[1]s AND event_type IN (%[2]s) GROUP BY event_type
UNION ALL
SELECT toString(event_type), max(toStartOfFifteenMinutes(toDateTime(occurred_at, 'UTC'))) FROM {database}.usage_events
WHERE merchant_id = %[1]s AND event_type IN (%[2]s) AND outcome != 'refused' GROUP BY event_type) GROUP BY event_type`, mid, in)
	err = s.query(ctx, "read usage activity", sql, func(rows interface{ Scan(...any) error }) error {
		var t string
		var at time.Time
		if err := rows.Scan(&t, &at); err != nil {
			return err
		}
		out[t] = at.UTC()
		return nil
	})
	return out, err
}
