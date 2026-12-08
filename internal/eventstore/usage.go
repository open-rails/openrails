package eventstore

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchant"
)

// UsageOutcome is usage_events.outcome.
type UsageOutcome string

const (
	UsageSucceeded UsageOutcome = "succeeded"
	// UsageRefused is an item a sync refused: kept with its code, counted
	// nowhere.
	UsageRefused UsageOutcome = "refused"
)

// UsageEvent is one usage event as intake takes it; its merchant is the
// context's. usage_events keeps what was reported, its identity, its meter
// cells and the limit windows that count it. PeriodEndsAt, which the store
// does not keep, dates the posting intake queues.
type UsageEvent struct {
	// EventID is the identity: EventID of (merchant, Source, ID).
	EventID    uuid.UUID
	CustomerID billing.CustomerID
	Currency   string
	EventType  string
	Invoker    string
	Outcome    UsageOutcome
	// Sign is +1 for original and replacement rows (0 defaults to +1) and -1
	// for compensating reversal rows.
	Sign int8
	// Revision is 0 for an original event and >= 1 for amend/void rows.
	Revision uint32
	// SupersedesEventID is uuid.Nil for an original event and the root
	// event_id for amend/void compensating rows.
	SupersedesEventID uuid.UUID
	// Refusal is a refused item's error code.
	Refusal billing.ErrorCode
	Source  string
	ID      string
	// StreamID is the gate's stream that sent it; zero for the endpoint's.
	StreamID       uuid.UUID
	OccurredAt     time.Time
	AdmittedAt     time.Time
	IngestedAt     time.Time
	PeriodStartsAt time.Time
	PeriodEndsAt   time.Time
	// Properties are the event's, as compact JSON.
	Properties string
	// Stated is a host-stated amount: a dynamic price's.
	Stated  *int64
	Charges []UsageCharge
	Limits  []UsageLimit
}

// UsageCharge is a meter cell of an item under PriceID, the price version in
// force (prices.id): its quantity, and what it stated under a dynamic price.
// Nothing is priced at intake: postings and reads price the totals.
type UsageCharge struct {
	Meter    string    `json:"meter"`
	Cell     string    `json:"cell"`
	PriceID  uuid.UUID `json:"price_id"`
	Quantity int64     `json:"quantity"`
	Stated   int64     `json:"stated"`
}

// UsageLimit is a limit window that counts an item, located at admission.
type UsageLimit struct {
	Key            string     `json:"key"`
	WindowStartsAt time.Time  `json:"window_starts_at"`
	WindowEndsAt   *time.Time `json:"window_ends_at,omitempty"`
	Units          int64      `json:"units"`
}

const insertUsage = "INSERT INTO {database}.usage_events (merchant_id, event_id, customer_id, currency, event_type, invoker, " +
	"outcome, sign, revision, supersedes_event_id, refusal, source, id, stream_id, occurred_at, admitted_at, period_starts_at, " +
	"properties, stated, `charges.meter`, `charges.cell`, `charges.price_id`, " +
	"`charges.quantity`, `charges.stated`, `limits.key`, `limits.window_starts_at`, `limits.window_ends_at`, `limits.units`)"

// InsertUsage has the store take a sync's events, waiting until it has. It
// stamps each copy's ingested_at as it writes it. An event taken again is a
// second copy of it: the earliest copy counts, once, wherever it is read. The
// attempt gives up after InsertTimeout, well inside IngestMargin.
func (s *Store) InsertUsage(ctx context.Context, events []UsageEvent) error {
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
	batch, err := s.conn.PrepareBatch(ctx, s.resolve(insertUsage))
	if err != nil {
		return s.fail(ctx, "prepare usage insert", err)
	}
	defer func() { _ = batch.Abort() }()
	for _, e := range events {
		sign := e.Sign
		if sign == 0 {
			sign = 1
		}
		c := chargeColumns(e.Charges)
		l := limitColumns(e.Limits)
		if err := batch.Append(uuid.UUID(mid), e.EventID, uuid.UUID(e.CustomerID), e.Currency, e.EventType, e.Invoker,
			string(e.Outcome), sign, e.Revision, e.SupersedesEventID, string(e.Refusal), e.Source, e.ID, e.StreamID, e.OccurredAt.UTC(), e.AdmittedAt.UTC(),
			e.PeriodStartsAt.UTC(), e.Properties, e.Stated,
			c.meter, c.cell, c.price, c.quantity, c.stated, l.key, l.startsAt, l.endsAt, l.units); err != nil {
			return fmt.Errorf("eventstore: usage event %s: %w", e.EventID, err)
		}
	}
	return s.fail(ctx, "insert usage", batch.Send())
}

// StoredSince are those of the events the store took at or after since, each
// as its earliest copy holds it, by event id: an earlier attempt of a resend,
// or an earlier copy of the event by any path. The first copy wins whichever
// customer it names: intake answers such an event as stored. Lookups resolve
// (event_id, customer_id) pairs first by primary key in usage_events_by_id,
// skipping usage_events completely on misses and reading only matched
// (customer_id, event_id) tuples by primary key on hits. When a matched
// event's raw copy in usage_events has already expired past EventsKeptDays
// while usage_events_by_id still holds it (up to EventDedupKeptDays), the
// index entry itself supplies its earliest customer_id, ingested_at, outcome,
// and refusal code (leaving Currency empty and Charges nil). since, the
// earliest such a copy could have been, keeps both reads to recent partitions.
// The ids are asked for storedChunk at a time, so no query outgrows
// ClickHouse's max_query_size.
func (s *Store) StoredSince(ctx context.Context, since time.Time, ids []uuid.UUID) (map[uuid.UUID]UsageEvent, error) {
	return s.storedSince(ctx, since, ids, true)
}

func (s *Store) storedSince(ctx context.Context, since time.Time, ids []uuid.UUID, includeExpiredIndex bool) (map[uuid.UUID]UsageEvent, error) {
	out := map[uuid.UUID]UsageEvent{}
	mid, err := s.merchant(ctx)
	if err != nil || len(ids) == 0 {
		return out, err
	}
	sinceLit := timeLiteral(since)
	for chunk := range slices.Chunk(ids, storedChunk) {
		keys := make([]string, 0, len(chunk))
		for _, id := range chunk {
			keys = append(keys, "'"+id.String()+"'")
		}
		lookupSQL := fmt.Sprintf(`SELECT event_id, customer_id, ingested_at, toString(outcome), toString(refusal)
FROM {database}.usage_events_by_id
WHERE merchant_id = %s AND event_id IN (%s) AND ingested_at >= %s
ORDER BY event_id, customer_id, ingested_at ASC
LIMIT 1 BY event_id, customer_id`,
			mid, strings.Join(keys, ", "), sinceLit)
		type storedPair struct {
			event      uuid.UUID
			customer   uuid.UUID
			ingestedAt time.Time
			outcome    UsageOutcome
			refusal    billing.ErrorCode
		}
		var pairs []storedPair
		earliestByEvent := map[uuid.UUID]storedPair{}
		if err := s.query(ctx, "lookup stored usage", lookupSQL, func(rows interface{ Scan(...any) error }) error {
			var eventID, customerID uuid.UUID
			var ingestedAt time.Time
			var outcome, refusal string
			if err := rows.Scan(&eventID, &customerID, &ingestedAt, &outcome, &refusal); err != nil {
				return err
			}
			p := storedPair{
				event:      eventID,
				customer:   customerID,
				ingestedAt: ingestedAt.UTC(),
				outcome:    UsageOutcome(outcome),
				refusal:    billing.ErrorCode(refusal),
			}
			pairs = append(pairs, p)
			if prev, ok := earliestByEvent[eventID]; !ok || p.ingestedAt.Before(prev.ingestedAt) {
				earliestByEvent[eventID] = p
			}
			return nil
		}); err != nil {
			return nil, err
		}
		if len(pairs) == 0 {
			continue
		}
		slices.SortFunc(pairs, func(a, b storedPair) int {
			if c := strings.Compare(a.event.String(), b.event.String()); c != 0 {
				return c
			}
			return strings.Compare(a.customer.String(), b.customer.String())
		})
		for start := 0; start < len(pairs); {
			end := min(start+storedPairChunk, len(pairs))
			// Keep all customer copies of the same event_id in one query so
			// LIMIT 1 BY event_id always resolves the earliest copy across customers.
			for end < len(pairs) && pairs[end].event == pairs[end-1].event {
				end++
			}
			tuples := make([]string, 0, end-start)
			for _, p := range pairs[start:end] {
				tuples = append(tuples, fmt.Sprintf("('%s', '%s')", p.customer.String(), p.event.String()))
			}
			sql := fmt.Sprintf(`SELECT event_id, customer_id, currency, event_type, invoker, toString(outcome), sign, revision, supersedes_event_id, toString(refusal), source, id, stream_id, occurred_at,
       admitted_at, ingested_at, period_starts_at, properties, stated, charges.meter, charges.cell, charges.price_id, charges.quantity, charges.stated,
       limits.key, limits.window_starts_at, limits.window_ends_at, limits.units
FROM {database}.usage_events
WHERE merchant_id = %s AND (customer_id, event_id) IN (%s) AND ingested_at >= %s
ORDER BY event_id, ingested_at LIMIT 1 BY event_id`,
				mid, strings.Join(tuples, ", "), sinceLit)
			err := s.query(ctx, "read stored usage", sql, func(rows interface{ Scan(...any) error }) error {
				var e UsageEvent
				var customer uuid.UUID
				var outcome, refusal string
				var meter, cell []string
				var price []uuid.UUID
				var quantity, stated []int64
				var keys []string
				var starts []time.Time
				var ends []*time.Time
				var units []int64
				if err := rows.Scan(&e.EventID, &customer, &e.Currency, &e.EventType, &e.Invoker, &outcome, &e.Sign, &e.Revision, &e.SupersedesEventID, &refusal, &e.Source, &e.ID, &e.StreamID, &e.OccurredAt,
					&e.AdmittedAt, &e.IngestedAt, &e.PeriodStartsAt, &e.Properties, &e.Stated, &meter, &cell, &price, &quantity, &stated, &keys, &starts, &ends, &units); err != nil {
					return err
				}
				e.CustomerID, e.Outcome, e.Refusal = billing.CustomerID(customer), UsageOutcome(outcome), billing.ErrorCode(refusal)
				e.OccurredAt, e.AdmittedAt, e.IngestedAt, e.PeriodStartsAt = e.OccurredAt.UTC(), e.AdmittedAt.UTC(), e.IngestedAt.UTC(), e.PeriodStartsAt.UTC()
				for i := range meter {
					e.Charges = append(e.Charges, UsageCharge{Meter: meter[i], Cell: cell[i], PriceID: price[i], Quantity: quantity[i], Stated: stated[i]})
				}
				for i := range keys {
					e.Limits = append(e.Limits, UsageLimit{Key: keys[i], WindowStartsAt: starts[i].UTC(), WindowEndsAt: ends[i], Units: units[i]})
				}
				out[e.EventID] = e
				return nil
			})
			if err != nil {
				return nil, err
			}
			start = end
		}
		if includeExpiredIndex {
			for eventID, idx := range earliestByEvent {
				if existing, ok := out[eventID]; !ok || existing.IngestedAt.After(idx.ingestedAt) {
					out[eventID] = UsageEvent{
						EventID:    eventID,
						CustomerID: billing.CustomerID(idx.customer),
						Outcome:    idx.outcome,
						Refusal:    idx.refusal,
						IngestedAt: idx.ingestedAt,
					}
				}
			}
		}
	}
	return out, nil
}

// storedChunk bounds the ids one StoredSince lookup query names: each adds
// about 40 bytes of query. storedPairChunk bounds the (customer_id, event_id)
// tuples per follow-up read (~80 bytes each).
const (
	storedChunk     = 1500
	storedPairChunk = 750
)

// Ping checks the connection for a caller without changing shared health.
func (s *Store) Ping(ctx context.Context) error {
	return fail("ping", s.conn.Ping(ctx))
}

// ProbeAvailability records the health monitor's probe and verifies the
// identity of a recovering store before usage can resume.
func (s *Store) ProbeAvailability(ctx context.Context) error {
	err := s.conn.Ping(ctx)
	if err == nil && s.down.Load() {
		var id uuid.UUID
		id, err = s.identity(ctx)
		if err == nil && id != s.id {
			err = fmt.Errorf("connected to event store %s, expected %s", id, s.id)
		}
	}
	if ctx.Err() != context.Canceled {
		s.down.Store(err != nil)
	}
	return fail("ping", err)
}

type charges struct {
	meter, cell      []string
	price            []uuid.UUID
	quantity, stated []int64
}

func chargeColumns(in []UsageCharge) charges {
	out := charges{meter: []string{}, cell: []string{}, price: []uuid.UUID{}, quantity: []int64{}, stated: []int64{}}
	for _, c := range in {
		out.meter, out.cell, out.price = append(out.meter, c.Meter), append(out.cell, c.Cell), append(out.price, c.PriceID)
		out.quantity, out.stated = append(out.quantity, c.Quantity), append(out.stated, c.Stated)
	}
	return out
}

type limits struct {
	key      []string
	startsAt []time.Time
	endsAt   []*time.Time
	units    []int64
}

func limitColumns(in []UsageLimit) limits {
	out := limits{key: []string{}, startsAt: []time.Time{}, endsAt: []*time.Time{}, units: []int64{}}
	for _, l := range in {
		ends := l.WindowEndsAt
		if ends != nil {
			utc := ends.UTC()
			ends = &utc
		}
		out.key, out.startsAt = append(out.key, l.Key), append(out.startsAt, l.WindowStartsAt.UTC())
		out.endsAt, out.units = append(out.endsAt, ends), append(out.units, l.Units)
	}
	return out
}

// usageNamespace names usage events' identities.
var usageNamespace = uuid.MustParse("6f1c5a3e-2b8d-5c4e-9a71-0d3e8b2f4c19")

// EventID is the identity of the merchant's event id from source: a
// name-based UUID with no time in it, so every path that sends the event
// names the same one. source's length prefixes it, so no pair of source and
// id spells another's.
func EventID(mid billing.MerchantID, source, id string) uuid.UUID {
	return uuid.NewSHA1(usageNamespace, []byte(mid.String()+"/"+strconv.Itoa(len(source))+":"+source+"/"+id))
}

// CorrectionEventID is the deterministic identity of a compensating (-1) or
// replacement (+1) row for revision r of rootEventID.
func CorrectionEventID(mid billing.MerchantID, rootEventID uuid.UUID, revision uint32, positive bool) uuid.UUID {
	suffix := "neg"
	if positive {
		suffix = "pos"
	}
	return EventID(mid, "corr:"+rootEventID.String(), fmt.Sprintf("%d:%s", revision, suffix))
}

// LookupUsageEvents finds the earliest stored copies of ids across all kept
// raw usage_events partitions of the context's merchant. Unlike StoredSince,
// it ignores expired events that exist only in usage_events_by_id because
// callers (such as usage corrections) require the full stamped raw row.
func (s *Store) LookupUsageEvents(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]UsageEvent, error) {
	return s.storedSince(ctx, time.Unix(0, 0).UTC(), ids, false)
}

// LookupUsageEvent finds the earliest stored copy of id across all kept raw
// partitions of the context's merchant.
func (s *Store) LookupUsageEvent(ctx context.Context, id uuid.UUID) (UsageEvent, bool, error) {
	found, err := s.LookupUsageEvents(ctx, []uuid.UUID{id})
	if err != nil {
		return UsageEvent{}, false, err
	}
	ev, ok := found[id]
	return ev, ok, nil
}

// Literals of values the store formats itself: no caller text reaches a
// query.
func uuidLiteral(id uuid.UUID) string { return "toUUID('" + id.String() + "')" }

func timeLiteral(t time.Time) string {
	return "toDateTime64('" + t.UTC().Format("2006-01-02 15:04:05.000000") + "', 6, 'UTC')"
}
