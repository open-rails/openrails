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
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// UsageOutcome is usage_events.outcome.
type UsageOutcome string

const (
	UsageSucceeded UsageOutcome = "succeeded"
	UsageFailed    UsageOutcome = "failed"
	// UsageRefused is an item a sync refused: kept with its code, counted
	// nowhere.
	UsageRefused UsageOutcome = "refused"
)

// UsageEvent is one usage item as a sync settles it; its merchant is the
// context's. usage_events keeps what was reported, its identity, its meter
// cells and the limit windows that count it. PeriodEndsAt, which the store
// does not keep, dates the posting the sync queues.
type UsageEvent struct {
	// EventID is the intake identity: StreamEventID of (merchant, stream, n), or
	// RequestEventID of the request id.
	EventID     uuid.UUID
	CustomerID  billing.CustomerID
	Currency    string
	EventType   string
	Invoker     string
	InvokerType string
	Outcome     UsageOutcome
	// Refusal is a refused item's error code.
	Refusal  billing.ErrorCode
	Source   string
	SourceID string
	// StreamID and N number a synced item; zero for a direct capture.
	StreamID       uuid.UUID
	N              uint64
	OccurredAt     time.Time
	AdmittedAt     time.Time
	PeriodStartsAt time.Time
	PeriodEndsAt   time.Time
	Dimensions     map[string]int64
	Metadata       string
	// Stated is a host-stated amount; Charged and Forgiven split failed usage.
	Stated   *int64
	Charged  int64
	Forgiven int64
	Charges  []UsageCharge
	Limits   []UsageLimit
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
	Key            string
	WindowStartsAt time.Time
	WindowEndsAt   *time.Time
	Units          int64
}

const insertUsage = "INSERT INTO {database}.usage_events (merchant_id, event_id, customer_id, currency, event_type, invoker, " +
	"invoker_type, outcome, refusal, source, source_id, stream_id, n, occurred_at, admitted_at, period_starts_at, " +
	"dimensions, metadata, stated, charged, forgiven, `charges.meter`, `charges.cell`, `charges.price_id`, " +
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
		c := chargeColumns(e.Charges)
		l := limitColumns(e.Limits)
		dimensions := e.Dimensions
		if dimensions == nil {
			dimensions = map[string]int64{}
		}
		if err := batch.Append(uuid.UUID(mid), e.EventID, uuid.UUID(e.CustomerID), e.Currency, e.EventType, e.Invoker,
			e.InvokerType, string(e.Outcome), string(e.Refusal), e.Source, e.SourceID, e.StreamID, e.N, e.OccurredAt.UTC(), e.AdmittedAt.UTC(),
			e.PeriodStartsAt.UTC(), dimensions, e.Metadata, e.Stated, e.Charged, e.Forgiven,
			c.meter, c.cell, c.price, c.quantity, c.stated, l.key, l.startsAt, l.endsAt, l.units); err != nil {
			return fmt.Errorf("eventstore: usage event %s: %w", e.EventID, err)
		}
	}
	return s.fail(ctx, "insert usage", batch.Send())
}

// StoredSince are those of the events the store took at or after since, each
// as its earliest copy holds it: a resent sync's earlier attempt that reached
// the store before its commit failed. The first copy wins: the sync settles
// such an item as stored. Each event is looked up by its key (merchant,
// customer, event id), and since, the earliest such an attempt could have
// been, keeps the read to recent partitions. The events are asked for
// storedChunk at a time, so no query outgrows ClickHouse's max_query_size.
func (s *Store) StoredSince(ctx context.Context, since time.Time, events []UsageEvent) (map[uuid.UUID]UsageEvent, error) {
	out := map[uuid.UUID]UsageEvent{}
	mid, err := s.merchant(ctx)
	if err != nil || len(events) == 0 {
		return out, err
	}
	for chunk := range slices.Chunk(events, storedChunk) {
		keys := make([]string, 0, len(chunk))
		for _, e := range chunk {
			keys = append(keys, "('"+uuid.UUID(e.CustomerID).String()+"', '"+e.EventID.String()+"')")
		}
		sql := fmt.Sprintf(`SELECT event_id, customer_id, currency, event_type, invoker, toString(outcome), toString(refusal), stream_id, n, occurred_at,
       admitted_at, period_starts_at, dimensions, metadata, charged, forgiven, charges.meter, charges.cell, charges.price_id, charges.quantity, charges.stated,
       limits.key, limits.window_starts_at, limits.window_ends_at, limits.units
FROM {database}.usage_events
WHERE merchant_id = %s AND (customer_id, event_id) IN (%s) AND ingested_at >= %s
ORDER BY event_id, ingested_at LIMIT 1 BY event_id`,
			mid, strings.Join(keys, ", "), timeLiteral(since))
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
			if err := rows.Scan(&e.EventID, &customer, &e.Currency, &e.EventType, &e.Invoker, &outcome, &refusal, &e.StreamID, &e.N, &e.OccurredAt,
				&e.AdmittedAt, &e.PeriodStartsAt, &e.Dimensions, &e.Metadata, &e.Charged, &e.Forgiven, &meter, &cell, &price, &quantity, &stated, &keys, &starts, &ends, &units); err != nil {
				return err
			}
			e.CustomerID, e.Outcome, e.Refusal = billing.CustomerID(customer), UsageOutcome(outcome), billing.ErrorCode(refusal)
			e.OccurredAt, e.AdmittedAt, e.PeriodStartsAt = e.OccurredAt.UTC(), e.AdmittedAt.UTC(), e.PeriodStartsAt.UTC()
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
	}
	return out, nil
}

// storedChunk bounds the events one StoredSince query names: each adds a
// (customer, event id) pair, about 84 bytes of query.
const storedChunk = 1500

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

// usageNamespace names usage events' intake identities.
var usageNamespace = uuid.MustParse("6f1c5a3e-2b8d-5c4e-9a71-0d3e8b2f4c19")

// StreamEventID is the identity of a usage stream's item n, timed at the
// stream. "/lease/" is the name's first spelling, kept so an item's identity
// never changes.
func StreamEventID(mid billing.MerchantID, stream uuid.UUID, n int64) uuid.UUID {
	return uuidutil.DerivedV7(uuidutil.TimeOf(stream), usageNamespace, mid.String()+"/lease/"+stream.String()+"/"+strconv.FormatInt(n, 10))
}

// RequestEventID is the identity of the capture of an admitted request, timed
// at the request id when it is a UUIDv7.
func RequestEventID(mid billing.MerchantID, requestID string) uuid.UUID {
	parent, err := uuid.Parse(requestID)
	if err != nil {
		parent = uuid.Nil
	}
	return uuidutil.DerivedV7(uuidutil.TimeOf(parent), usageNamespace, mid.String()+"/request/"+requestID)
}

// Literals of values the store formats itself: no caller text reaches a
// query.
func uuidLiteral(id uuid.UUID) string { return "toUUID('" + id.String() + "')" }

func timeLiteral(t time.Time) string {
	return "toDateTime64('" + t.UTC().Format("2006-01-02 15:04:05.000000") + "', 6, 'UTC')"
}
