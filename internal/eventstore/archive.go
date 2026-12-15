package eventstore

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/merchant"
)

// A merchant archive carries its usage as the event store holds it, one
// archive table per store table: the raw events (FINAL, as long as their TTL
// keeps them) and every rollup as reads take it, its running total and the
// raw events after its mark, summed by key (a key may come twice). Nothing is
// derived again: a restore inserts each table's rows into its running total,
// and the events into usage_events dated as taken LedgerKept ago at the
// latest, before any window the rollup job still passes over, so it never
// counts them again; they expire that much sooner.

// Archive tables, in archive order.
const (
	ArchiveEvents    = "usage_events"
	ArchiveRawEvents = "raw_usage_events"
	ArchivePeriods   = "usage_periods"
	ArchiveHistory   = "usage_history"
	ArchiveLimits    = "limit_usage"
)

// ArchiveTables are the archive tables in archive order.
var ArchiveTables = []string{ArchiveEvents, ArchiveRawEvents, ArchivePeriods, ArchiveHistory, ArchiveLimits}

// ArchiveColumns are an archive table's columns after merchant_id, and
// whether each holds text: usage_events and raw_usage_events carry each event
// as one JSON value. Nil for a table the archive has none of.
func ArchiveColumns(table string) (names []string, text []bool) {
	if table == ArchiveEvents || table == ArchiveRawEvents {
		return []string{"event"}, []bool{false}
	}
	for _, r := range archivedRollups {
		if r.table == table {
			text = make([]bool, len(r.kinds))
			for i, k := range r.kinds {
				text[i] = k == kindText
			}
			return r.columns, text
		}
	}
	return nil, nil
}

// archiveTime is PostgreSQL's text form of a UTC instant, as the archive
// carries every instant.
const archiveTime = "2006-01-02 15:04:05.999999-07"

// A column's kind: how it is scanned from the store, written to the archive
// and appended back.
type kind int

const (
	kindUUID kind = iota
	kindTime
	kindNullTime
	kindText
	kindInt
	kindInt128
)

// archivedRollup is an archived rollup table: its columns after merchant_id
// and the select that reads a merchant's usage from a source of the
// rollup's rows (%[1]s), summed by key: first its running total and mark,
// then the raw events after the mark, as every read takes them.
type archivedRollup struct {
	table   string
	columns []string
	kinds   []kind
	query   string
}

var archivedRollups = []archivedRollup{
	{ArchivePeriods, []string{"customer_id", "currency", "period_starts_at", "meter", "cell", "price_id", "quantity", "stated", "requests"},
		[]kind{kindUUID, kindText, kindTime, kindText, kindText, kindUUID, kindInt128, kindInt128, kindInt},
		`SELECT merchant_id, customer_id, currency, period_starts_at, meter, cell, price_id, sum(quantity), sum(stated), sum(requests),
       ` + rollupReadMarks + `
FROM (%[1]s)
GROUP BY merchant_id, customer_id, currency, period_starts_at, meter, cell, price_id
ORDER BY customer_id, currency, period_starts_at, meter, cell, price_id`},
	{ArchiveHistory, []string{"customer_id", "bucket_at", "currency", "event_type", "meter", "cell", "price_id", "period_starts_at",
		"requests", "quantity", "stated"},
		[]kind{kindUUID, kindTime, kindText, kindText, kindText, kindText, kindUUID, kindTime, kindInt, kindInt128, kindInt128},
		`SELECT merchant_id, customer_id, bucket_at, currency, event_type, meter, cell, price_id, period_starts_at, sum(requests), sum(quantity), sum(stated),
       ` + rollupReadMarks + `
FROM (%[1]s)
GROUP BY merchant_id, customer_id, bucket_at, currency, event_type, meter, cell, price_id, period_starts_at
ORDER BY customer_id, bucket_at, currency, event_type, meter, cell, price_id, period_starts_at`},
	{ArchiveLimits, []string{"customer_id", "limit_key", "window_starts_at", "window_ends_at", "units"},
		[]kind{kindUUID, kindText, kindTime, kindNullTime, kindInt128},
		`SELECT merchant_id, customer_id, limit_key, window_starts_at, any(window_ends_at), sum(units), ` + rollupReadMarks + `
FROM (%[1]s)
GROUP BY merchant_id, customer_id, limit_key, window_starts_at
ORDER BY customer_id, limit_key, window_starts_at`},
}

// archivedEvent is a usage_events row as the archive carries it.
type archivedEvent struct {
	EventID           uuid.UUID     `json:"event_id"`
	CustomerID        uuid.UUID     `json:"customer_id"`
	Currency          string        `json:"currency"`
	EventType         string        `json:"event_type"`
	Invoker           string        `json:"invoker"`
	Outcome           string        `json:"outcome"`
	Sign              int8          `json:"sign,omitempty"`
	Revision          uint32        `json:"revision,omitempty"`
	SupersedesEventID uuid.UUID     `json:"supersedes_event_id,omitempty"`
	Refusal           string        `json:"refusal,omitempty"`
	Source            string        `json:"source"`
	ID                string        `json:"id"`
	StreamID          uuid.UUID     `json:"stream_id"`
	OccurredAt        time.Time     `json:"occurred_at"`
	AdmittedAt        time.Time     `json:"admitted_at"`
	IngestedAt        time.Time     `json:"ingested_at"`
	PeriodStartsAt    time.Time     `json:"period_starts_at"`
	Properties        string        `json:"properties"`
	Stated            *int64        `json:"stated"`
	Charges           []UsageCharge `json:"charges"`
	Limits            []UsageLimit  `json:"limits,omitempty"`
}

// archivedRawEvent is a raw_usage_events row as the archive carries it.
type archivedRawEvent struct {
	EventID     uuid.UUID  `json:"event_id"`
	CustomerID  *uuid.UUID `json:"customer_id,omitempty"`
	CustomerKey string     `json:"customer_key,omitempty"`
	EventType   string     `json:"event_type"`
	Invoker     string     `json:"invoker,omitempty"`
	Source      string     `json:"source,omitempty"`
	ID          string     `json:"id"`
	OccurredAt  time.Time  `json:"occurred_at"`
	IngestedAt  time.Time  `json:"ingested_at"`
	Properties  string     `json:"properties"`
	Currency    string     `json:"currency,omitempty"`
	Stated      *int64     `json:"stated,omitempty"`
	Erased      uint8      `json:"erased,omitempty"`
}

const rawEventColumns = "event_id, customer_id, customer_key, event_type, invoker, source, id, occurred_at, ingested_at, properties, currency, stated, erased"

const eventColumns = "event_id, customer_id, currency, event_type, invoker, outcome, sign, revision, supersedes_event_id, refusal, source, id, stream_id, occurred_at, admitted_at, " +
	"ingested_at, period_starts_at, properties, stated, `charges.meter`, `charges.cell`, `charges.price_id`, `charges.quantity`, `charges.stated`, " +
	"`limits.key`, `limits.window_starts_at`, `limits.window_ends_at`, `limits.units`"

// ExportUsage streams the context's merchant's usage to emit, table by
// table in archive order.
func (s *Store) ExportUsage(ctx context.Context, emit func(table string, values []*string) error) error {
	mid, err := s.merchant(ctx)
	if err != nil {
		return err
	}
	rows, err := s.conn.Query(ctx, s.resolve(`SELECT event_id, customer_id, currency, event_type, invoker, toString(outcome), sign, revision, supersedes_event_id, toString(refusal), source, id,
       stream_id, occurred_at, admitted_at, ingested_at, period_starts_at, properties, stated,
       charges.meter, charges.cell, charges.price_id, charges.quantity, charges.stated,
       limits.key, limits.window_starts_at, limits.window_ends_at, limits.units
FROM {database}.usage_events FINAL WHERE merchant_id = `+mid+` ORDER BY customer_id, occurred_at, event_id`))
	if err != nil {
		return fail("export usage", err)
	}
	for rows.Next() {
		var e archivedEvent
		var meter, cell []string
		var price []uuid.UUID
		var quantity, stated []int64
		var limitKeys []string
		var limitStarts []time.Time
		var limitEnds []*time.Time
		var limitUnits []int64
		if err := rows.Scan(&e.EventID, &e.CustomerID, &e.Currency, &e.EventType, &e.Invoker, &e.Outcome, &e.Sign, &e.Revision, &e.SupersedesEventID, &e.Refusal, &e.Source, &e.ID,
			&e.StreamID, &e.OccurredAt, &e.AdmittedAt, &e.IngestedAt, &e.PeriodStartsAt, &e.Properties, &e.Stated,
			&meter, &cell, &price, &quantity, &stated, &limitKeys, &limitStarts, &limitEnds, &limitUnits); err != nil {
			rows.Close()
			return fail("export usage", err)
		}
		for i := range meter {
			e.Charges = append(e.Charges, UsageCharge{Meter: meter[i], Cell: cell[i], PriceID: price[i], Quantity: quantity[i], Stated: stated[i]})
		}
		for i := range limitKeys {
			e.Limits = append(e.Limits, UsageLimit{Key: limitKeys[i], WindowStartsAt: limitStarts[i].UTC(), WindowEndsAt: limitEnds[i], Units: limitUnits[i]})
		}
		raw, err := json.Marshal(e)
		if err != nil {
			rows.Close()
			return err
		}
		text := string(raw)
		if err := emit(ArchiveEvents, []*string{&text}); err != nil {
			rows.Close()
			return err
		}
	}
	rows.Close()
	if err := fail("export usage", rows.Err()); err != nil {
		return err
	}
	rawRows, err := s.conn.Query(ctx, s.resolve(`SELECT event_id, customer_id, customer_key, toString(event_type), invoker, toString(source), id, occurred_at, ingested_at, properties, toString(currency), stated, erased
FROM {database}.raw_usage_events FINAL WHERE merchant_id = `+mid+` ORDER BY event_type, occurred_at, event_id`))
	if err != nil {
		return fail("export raw usage", err)
	}
	for rawRows.Next() {
		var e archivedRawEvent
		if err := rawRows.Scan(&e.EventID, &e.CustomerID, &e.CustomerKey, &e.EventType, &e.Invoker, &e.Source, &e.ID,
			&e.OccurredAt, &e.IngestedAt, &e.Properties, &e.Currency, &e.Stated, &e.Erased); err != nil {
			rawRows.Close()
			return fail("export raw usage", err)
		}
		e.OccurredAt, e.IngestedAt = e.OccurredAt.UTC(), e.IngestedAt.UTC()
		raw, err := json.Marshal(e)
		if err != nil {
			rawRows.Close()
			return err
		}
		text := string(raw)
		if err := emit(ArchiveRawEvents, []*string{&text}); err != nil {
			rawRows.Close()
			return err
		}
	}
	rawRows.Close()
	if err := fail("export raw usage", rawRows.Err()); err != nil {
		return err
	}
	for _, r := range archivedRollups {
		if err := s.exportRollup(ctx, mid, r, emit); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) exportRollup(ctx context.Context, mid string, r archivedRollup, emit func(table string, values []*string) error) error {
	total := "SELECT * FROM {database}." + r.table + " WHERE ingest_window = 0 AND (merchant_id = " + mid + " OR merchant_id = " + zeroUUID + ")"
	mark, marked, err := s.exportRows(ctx, r, fmt.Sprintf(r.query, total), emit)
	if err != nil {
		return err
	}
	from := time.Unix(0, 0).UTC()
	if marked {
		from = mark.end()
	}
	tail := "SELECT *, toUInt32(0) AS rolled_through, toUInt32(0) AS checked_through FROM (" + rollupOf(r.table).rows(dedupedEvents("merchant_id = "+mid, from, time.Time{})) + ")"
	_, _, err = s.exportRows(ctx, r, fmt.Sprintf(r.query, tail), emit)
	return err
}

// exportRows emits a rollup read's rows but the mark's, which it answers.
func (s *Store) exportRows(ctx context.Context, r archivedRollup, query string, emit func(table string, values []*string) error) (window, bool, error) {
	var mark window
	marked := false
	rows, err := s.conn.Query(ctx, s.resolve(query))
	if err != nil {
		return 0, false, fail("export "+r.table, err)
	}
	defer rows.Close()
	for rows.Next() {
		var merchant uuid.UUID
		var through, checked uint32
		var now time.Time
		dest := make([]any, len(r.kinds))
		for i, k := range r.kinds {
			switch k {
			case kindUUID:
				dest[i] = new(uuid.UUID)
			case kindTime:
				dest[i] = new(time.Time)
			case kindNullTime:
				dest[i] = new(*time.Time)
			case kindText:
				dest[i] = new(string)
			case kindInt:
				dest[i] = new(int64)
			case kindInt128:
				dest[i] = new(big.Int)
			}
		}
		if err := rows.Scan(append(append([]any{&merchant}, dest...), &through, &checked, &now)...); err != nil {
			return 0, false, fail("export "+r.table, err)
		}
		if merchant == uuid.Nil {
			mark, marked = window(through), true
			if err := s.rollupReadGap(rollupOf(r.table), mark, window(checked), now); err != nil {
				return 0, false, err
			}
			continue
		}
		values := make([]*string, len(dest))
		for i, d := range dest {
			var v string
			switch d := d.(type) {
			case *uuid.UUID:
				v = d.String()
			case *time.Time:
				v = d.UTC().Format(archiveTime)
			case **time.Time:
				if *d == nil {
					continue
				}
				v = (*d).UTC().Format(archiveTime)
			case *string:
				v = *d
			case *int64:
				v = strconv.FormatInt(*d, 10)
			case *big.Int:
				v = d.String()
			}
			values[i] = &v
		}
		if err := emit(r.table, values); err != nil {
			return 0, false, err
		}
	}
	return mark, marked, fail("export "+r.table, rows.Err())
}

// ImportUsage inserts one table's archived rows for the context's merchant.
func (s *Store) ImportUsage(ctx context.Context, table string, rows [][]*string) error {
	if len(rows) == 0 {
		return nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	merchant := uuid.UUID(mid)
	// A restore runs into a merchant with no usage and removes what it wrote
	// when it fails, so it takes no deduplication: the same archive restored
	// again is taken whole, not dropped as a repeat of the failed attempt.
	ctx = clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{"deduplicate_insert": "disable"}))
	if table == ArchiveEvents {
		latest, err := s.restoredBefore(ctx)
		if err != nil {
			return err
		}
		batch, err := s.conn.PrepareBatch(ctx, s.resolve("INSERT INTO {database}.usage_events (merchant_id, "+eventColumns+")"))
		if err != nil {
			return fail("restore usage", err)
		}
		defer func() { _ = batch.Abort() }()
		for _, r := range rows {
			var e archivedEvent
			if len(r) != 1 || r[0] == nil || json.Unmarshal([]byte(*r[0]), &e) != nil {
				return fmt.Errorf("eventstore: invalid archived usage event")
			}
			c, l := chargeColumns(e.Charges), limitColumns(e.Limits)
			taken := e.IngestedAt.UTC()
			if taken.After(latest) {
				taken = latest
			}
			sign := e.Sign
			if sign == 0 {
				sign = 1
			}
			if err := batch.Append(merchant, e.EventID, e.CustomerID, e.Currency, e.EventType, e.Invoker, e.Outcome, sign, e.Revision, e.SupersedesEventID, e.Refusal, e.Source, e.ID,
				e.StreamID, e.OccurredAt.UTC(), e.AdmittedAt.UTC(), taken, e.PeriodStartsAt.UTC(), e.Properties, e.Stated,
				c.meter, c.cell, c.price, c.quantity, c.stated, l.key, l.startsAt, l.endsAt, l.units); err != nil {
				return fail("restore usage", err)
			}
		}
		return fail("restore usage", batch.Send())
	}
	if table == ArchiveRawEvents {
		batch, err := s.conn.PrepareBatch(ctx, s.resolve("INSERT INTO {database}.raw_usage_events (merchant_id, "+rawEventColumns+")"))
		if err != nil {
			return fail("restore raw usage", err)
		}
		defer func() { _ = batch.Abort() }()
		for _, r := range rows {
			var e archivedRawEvent
			if len(r) != 1 || r[0] == nil || json.Unmarshal([]byte(*r[0]), &e) != nil {
				return fmt.Errorf("eventstore: invalid archived raw usage event")
			}
			props := e.Properties
			if props == "" {
				props = "{}"
			}
			if err := batch.Append(merchant, e.EventID, e.CustomerID, e.CustomerKey, e.EventType, e.Invoker, e.Source, e.ID,
				e.OccurredAt.UTC(), e.IngestedAt.UTC(), props, e.Currency, e.Stated, e.Erased); err != nil {
				return fail("restore raw usage", err)
			}
		}
		return fail("restore raw usage", batch.Send())
	}
	for _, t := range archivedRollups {
		if t.table != table {
			continue
		}
		cols := "ingest_window, merchant_id"
		for _, c := range t.columns {
			cols += ", " + c
		}
		batch, err := s.conn.PrepareBatch(ctx, s.resolve("INSERT INTO {database}."+t.table+" ("+cols+")"))
		if err != nil {
			return fail("restore "+t.table, err)
		}
		defer func() { _ = batch.Abort() }()
		for _, r := range rows {
			values, err := archived(t, r)
			if err != nil {
				return err
			}
			if err := batch.Append(append([]any{uint32(0), merchant}, values...)...); err != nil {
				return fail("restore "+t.table, err)
			}
		}
		return fail("restore "+t.table, batch.Send())
	}
	return fmt.Errorf("eventstore: no archive table %q", table)
}

// restoredBefore is the instant restored raw events are dated no later than:
// before any window the rollup job passes over again (LedgerKept) and before
// every rollup's mark, so neither the job nor a read's raw tail counts them on
// top of the restored totals. A rollup with no mark is marked there.
func (s *Store) restoredBefore(ctx context.Context) (time.Time, error) {
	now, err := s.serverNow(ctx)
	if err != nil {
		return time.Time{}, err
	}
	latest := now.Add(-LedgerKept - RollupWindow)
	var unmarked []rollup
	for _, r := range rollups {
		rolled, _, err := s.marks(ctx, r)
		if err != nil {
			return time.Time{}, err
		}
		if rolled == 0 {
			unmarked = append(unmarked, r)
		} else if at := rolled.start().Add(-RollupWindow); at.Before(latest) {
			latest = at
		}
	}
	w, err := windowOf(latest)
	if err != nil {
		return time.Time{}, err
	}
	for _, r := range unmarked {
		mark := fmt.Sprintf("INSERT INTO {database}.%s (ingest_window, %s, rolled_through, checked_through) SELECT toUInt32(0), %s, toUInt32(%d), toUInt32(%d)",
			r.table, strings.Join(r.columns(), ", "), r.mark, w, w)
		if err := s.conn.Exec(ctx, s.resolve(mark)); err != nil {
			return time.Time{}, fail("mark "+r.table, err)
		}
	}
	return w.start().Add(-time.Microsecond), nil
}

// archived parses an archived rollup row into the values its insert takes.
func archived(t archivedRollup, r []*string) ([]any, error) {
	if len(r) != len(t.kinds) {
		return nil, fmt.Errorf("eventstore: archived %s row has %d values, want %d", t.table, len(r), len(t.kinds))
	}
	out := make([]any, len(r))
	for i, k := range t.kinds {
		if r[i] == nil {
			if k != kindNullTime {
				return nil, fmt.Errorf("eventstore: archived %s row lacks %s", t.table, t.columns[i])
			}
			out[i] = (*time.Time)(nil)
			continue
		}
		v := *r[i]
		var err error
		switch k {
		case kindUUID:
			out[i], err = uuid.Parse(v)
		case kindTime, kindNullTime:
			var at time.Time
			at, err = time.Parse(archiveTime, v)
			at = at.UTC()
			if k == kindNullTime {
				out[i] = &at
			} else {
				out[i] = at
			}
		case kindText:
			out[i] = v
		case kindInt:
			out[i], err = strconv.ParseInt(v, 10, 64)
		case kindInt128:
			n, ok := new(big.Int).SetString(v, 10)
			if !ok {
				err = fmt.Errorf("%q is not an integer", v)
			}
			out[i] = n
		}
		if err != nil {
			return nil, fmt.Errorf("eventstore: archived %s.%s: %w", t.table, t.columns[i], err)
		}
	}
	return out, nil
}
