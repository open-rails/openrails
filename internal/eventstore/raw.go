package eventstore

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchant"
)

// RawUsageEvent is one pure decoupled usage telemetry event written to
// raw_usage_events before pricing/rating.
type RawUsageEvent struct {
	EventID     uuid.UUID
	CustomerID  *billing.CustomerID
	CustomerKey string
	EventType   string
	Invoker     string
	Source      string
	ID          string
	OccurredAt  time.Time
	IngestedAt  time.Time
	Properties  string
	Currency    string
	Stated      *int64
	Erased      uint8
}

const insertRawUsage = "INSERT INTO {database}.raw_usage_events (merchant_id, event_id, customer_id, customer_key, " +
	"event_type, invoker, source, id, occurred_at, properties, currency, stated)"

// InsertRawUsage writes pure decoupled telemetry rows directly to ClickHouse
// raw_usage_events without touching PostgreSQL. Uses ClickHouse async inserts
// (waiting for flush) for high-throughput batching with deterministic visibility.
func (s *Store) InsertRawUsage(ctx context.Context, events []RawUsageEvent) error {
	if len(events) == 0 {
		return nil
	}
	if err := s.Availability(); err != nil {
		return err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, InsertTimeout)
	defer cancel()
	ctx = clickhouse.Context(ctx, clickhouse.WithAsync(true))
	batch, err := s.conn.PrepareBatch(ctx, s.resolve(insertRawUsage))
	if err != nil {
		return s.fail(ctx, "prepare raw usage insert", err)
	}
	defer func() { _ = batch.Abort() }()
	for _, e := range events {
		var cid *uuid.UUID
		if e.CustomerID != nil && !e.CustomerID.IsZero() {
			u := uuid.UUID(*e.CustomerID)
			cid = &u
		}
		props := e.Properties
		if props == "" {
			props = "{}"
		}
		if err := batch.Append(
			uuid.UUID(mid),
			e.EventID,
			cid,
			e.CustomerKey,
			e.EventType,
			e.Invoker,
			e.Source,
			e.ID,
			e.OccurredAt.UTC(),
			props,
			e.Currency,
			e.Stated,
		); err != nil {
			return fmt.Errorf("eventstore: raw usage event %s: %w", e.EventID, err)
		}
	}
	return s.fail(ctx, "insert raw usage", batch.Send())
}

// ServerNow returns ClickHouse's UTC clock, which stamps ingested_at on
// usage_events and raw_usage_events.
func (s *Store) ServerNow(ctx context.Context) (time.Time, error) {
	if err := s.Availability(); err != nil {
		return time.Time{}, err
	}
	return s.serverNow(ctx)
}

// EarliestRawUsageIngestedAt returns the earliest ingested_at timestamp in
// raw_usage_events for the context's merchant (optionally narrowed to
// eventTypes), or nil if no matching raw events exist.
func (s *Store) EarliestRawUsageIngestedAt(ctx context.Context, eventTypes []string) (*time.Time, error) {
	if err := s.Availability(); err != nil {
		return nil, err
	}
	mid, err := s.merchant(ctx)
	if err != nil {
		return nil, err
	}
	where := "merchant_id = " + mid + " AND erased = 0"
	if len(eventTypes) > 0 {
		lits := make([]string, len(eventTypes))
		for i, et := range eventTypes {
			lits[i] = stringLiteral(et)
		}
		where += " AND event_type IN (" + strings.Join(lits, ", ") + ")"
	}
	var earliest *time.Time
	err = s.query(ctx, "read earliest raw usage",
		"SELECT minOrNull(ingested_at) FROM {database}.raw_usage_events WHERE "+where,
		func(rows interface{ Scan(...any) error }) error { return rows.Scan(&earliest) })
	if err != nil || earliest == nil {
		return nil, err
	}
	u := earliest.UTC()
	return &u, nil
}

// ReadRawUsageWindow reads deduplicated, non-erased raw usage events for the
// context's merchant whose ingested_at falls in [from, to), narrowed to
// eventTypes when non-empty. Results are ordered stably by (ingested_at,
// event_id) with optional exclusive keyset cursor (afterIngestedAt,
// afterEventID) and bounded by limit (defaulting to 500 when <= 0).
func (s *Store) ReadRawUsageWindow(
	ctx context.Context,
	from, to time.Time,
	eventTypes []string,
	afterIngestedAt *time.Time,
	afterEventID *uuid.UUID,
	limit int,
) ([]RawUsageEvent, error) {
	if err := s.Availability(); err != nil {
		return nil, err
	}
	if !from.Before(to) {
		return nil, nil
	}
	mid, err := s.merchant(ctx)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 500
	}
	where := []string{
		"merchant_id = " + mid,
		"ingested_at >= " + timeLiteral(from),
		"ingested_at < " + timeLiteral(to),
		"erased = 0",
	}
	if len(eventTypes) > 0 {
		lits := make([]string, len(eventTypes))
		for i, et := range eventTypes {
			lits[i] = stringLiteral(et)
		}
		where = append(where, "event_type IN ("+strings.Join(lits, ", ")+")")
	}
	outerWhere := ""
	if afterIngestedAt != nil && afterEventID != nil {
		outerWhere = fmt.Sprintf(" WHERE tuple(ingested_at, event_id) > tuple(%s, %s)",
			timeLiteral(*afterIngestedAt), uuidLiteral(*afterEventID))
	}
	// Deduplicate by event_id keeping the earliest ingested copy inside the
	// window (even if the same event_id arrived with different occurred_at or
	// event_type), then order stably by (ingested_at, event_id) for paging.
	sql := fmt.Sprintf(`SELECT event_id, customer_id, customer_key, toString(event_type), invoker, toString(source), id, occurred_at, ingested_at, properties, toString(currency), stated, erased
FROM (
  SELECT event_id, customer_id, customer_key, event_type, invoker, source, id, occurred_at, ingested_at, properties, currency, stated, erased
  FROM {database}.raw_usage_events FINAL
  WHERE %s
  ORDER BY event_id, ingested_at ASC
  LIMIT 1 BY event_id
)%s
ORDER BY ingested_at ASC, event_id ASC
LIMIT %d`, strings.Join(where, " AND "), outerWhere, limit)

	var out []RawUsageEvent
	err = s.query(ctx, "read raw usage window", sql, func(rows interface{ Scan(...any) error }) error {
		var e RawUsageEvent
		var cid *uuid.UUID
		if err := rows.Scan(
			&e.EventID, &cid, &e.CustomerKey, &e.EventType, &e.Invoker, &e.Source, &e.ID,
			&e.OccurredAt, &e.IngestedAt, &e.Properties, &e.Currency, &e.Stated, &e.Erased,
		); err != nil {
			return err
		}
		if cid != nil && *cid != uuid.Nil {
			c := billing.CustomerID(*cid)
			e.CustomerID = &c
		}
		e.OccurredAt = e.OccurredAt.UTC()
		e.IngestedAt = e.IngestedAt.UTC()
		out = append(out, e)
		return nil
	})
	return out, err
}

// ReadRawUsageByEventIDs fetches the earliest non-erased copies of eventIDs
// ingested at or after since from raw_usage_events for the context's merchant.
// Used by asynchronous rating to retry previously dead-lettered raw events.
func (s *Store) ReadRawUsageByEventIDs(ctx context.Context, eventIDs []uuid.UUID, since time.Time) ([]RawUsageEvent, error) {
	if len(eventIDs) == 0 {
		return nil, nil
	}
	if err := s.Availability(); err != nil {
		return nil, err
	}
	mid, err := s.merchant(ctx)
	if err != nil {
		return nil, err
	}
	sinceLit := timeLiteral(since)
	var out []RawUsageEvent
	for chunk := range slices.Chunk(eventIDs, storedChunk) {
		keys := make([]string, 0, len(chunk))
		for _, id := range chunk {
			keys = append(keys, "'"+id.String()+"'")
		}
		sql := fmt.Sprintf(`SELECT event_id, customer_id, customer_key, toString(event_type), invoker, toString(source), id, occurred_at, ingested_at, properties, toString(currency), stated, erased
FROM {database}.raw_usage_events FINAL
WHERE merchant_id = %s AND event_id IN (%s) AND ingested_at >= %s AND erased = 0
ORDER BY event_id, ingested_at ASC
LIMIT 1 BY event_id`, mid, strings.Join(keys, ", "), sinceLit)
		if err := s.query(ctx, "read raw usage by ids", sql, func(rows interface{ Scan(...any) error }) error {
			var e RawUsageEvent
			var cid *uuid.UUID
			if err := rows.Scan(
				&e.EventID, &cid, &e.CustomerKey, &e.EventType, &e.Invoker, &e.Source, &e.ID,
				&e.OccurredAt, &e.IngestedAt, &e.Properties, &e.Currency, &e.Stated, &e.Erased,
			); err != nil {
				return err
			}
			if cid != nil && *cid != uuid.Nil {
				c := billing.CustomerID(*cid)
				e.CustomerID = &c
			}
			e.OccurredAt = e.OccurredAt.UTC()
			e.IngestedAt = e.IngestedAt.UTC()
			out = append(out, e)
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// StoredUsageEventIDs returns the subset of ids that already exist in
// usage_events_by_id for the context's merchant. Uses primary-key lookups so
// asynchronous rating can skip already-rated events idempotently without
// scanning usage_events.
func (s *Store) StoredUsageEventIDs(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]bool, error) {
	out := map[uuid.UUID]bool{}
	if len(ids) == 0 {
		return out, nil
	}
	if err := s.Availability(); err != nil {
		return nil, err
	}
	mid, err := s.merchant(ctx)
	if err != nil {
		return nil, err
	}
	for chunk := range slices.Chunk(ids, storedChunk) {
		keys := make([]string, 0, len(chunk))
		for _, id := range chunk {
			keys = append(keys, "'"+id.String()+"'")
		}
		sql := fmt.Sprintf(`SELECT DISTINCT event_id FROM {database}.usage_events_by_id WHERE merchant_id = %s AND event_id IN (%s)`,
			mid, strings.Join(keys, ", "))
		if err := s.query(ctx, "lookup rated event ids", sql, func(rows interface{ Scan(...any) error }) error {
			var id uuid.UUID
			if err := rows.Scan(&id); err != nil {
				return err
			}
			out[id] = true
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// EraseCustomerRawUsage scrubs invoker, properties, and customer_key (and sets
// erased = 1) on raw_usage_events matching customer (by customer_id, and by
// customerKey when non-empty). Preserves ingested_at so ReplacingMergeTree
// favors the redacted copy, then mutates existing parts synchronously.
func (s *Store) EraseCustomerRawUsage(ctx context.Context, customer billing.CustomerID, customerKey string) error {
	if err := s.Availability(); err != nil {
		return err
	}
	mid, err := s.merchant(ctx)
	if err != nil {
		return err
	}
	who := fmt.Sprintf("merchant_id = %s AND customer_id = %s", mid, uuidLiteral(uuid.UUID(customer)))
	if customerKey != "" {
		who = fmt.Sprintf("merchant_id = %s AND (customer_id = %s OR customer_key = %s)",
			mid, uuidLiteral(uuid.UUID(customer)), stringLiteral(customerKey))
	}
	personal := who + " AND (invoker != '' OR (properties != '' AND properties != '{}') OR customer_key != '' OR erased = 0)"
	stmt := "INSERT INTO {database}.raw_usage_events " +
		"(merchant_id, event_id, customer_id, customer_key, event_type, invoker, source, id, occurred_at, ingested_at, properties, currency, stated, erased) " +
		"SELECT merchant_id, event_id, customer_id, '', event_type, '', source, id, occurred_at, ingested_at, '{}', currency, stated, toUInt8(1) " +
		"FROM {database}.raw_usage_events FINAL WHERE " + personal
	if err := s.conn.Exec(ctx, s.resolve(stmt)); err != nil {
		return s.fail(ctx, "record raw usage erasure", err)
	}
	return s.mutate(ctx, "erase raw usage events",
		"ALTER TABLE {database}.raw_usage_events UPDATE invoker = '', properties = '{}', customer_key = '', erased = 1 WHERE "+personal)
}
