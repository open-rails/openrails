package eventstore

import (
	"context"
	"errors"
	"fmt"
	"strconv"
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
)

// UsageEvent is one settled usage item as intake takes it in; its merchant is
// the context's. usage_events keeps what was reported, its identity, its
// pricing; Limits only feed the rollups.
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
	Source      string
	SourceID    string
	// StreamID and N number a synced item; zero for a direct capture.
	StreamID       uuid.UUID
	N              uint64
	OccurredAt     time.Time
	AdmittedAt     time.Time
	IngestedAt     time.Time
	PeriodStartsAt time.Time
	Dimensions     map[string]int64
	Metadata       string
	// Stated is a host-stated amount; Charged and Forgiven split failed usage.
	Stated   *int64
	Charged  int64
	Forgiven int64
	Charges  []UsageCharge
	Limits   []UsageLimit
}

// UsageCharge is a priced meter cell of an item under PriceID, the price
// version that priced it (prices.id): Amount is the price intake took it
// at, never below zero, and Discount what a volume tier's fall took off the
// period's price there, so Amount less Discount sums to the period's price.
type UsageCharge struct {
	Meter    string    `json:"meter"`
	Cell     string    `json:"cell"`
	PriceID  uuid.UUID `json:"price_id"`
	Quantity int64     `json:"quantity"`
	Stated   int64     `json:"stated"`
	Amount   int64     `json:"amount"`
	Discount int64     `json:"discount"`
}

// UsageLimit is a limit window that counts an item, located at admission.
type UsageLimit struct {
	Key            string
	WindowStartsAt time.Time
	WindowEndsAt   *time.Time
	Units          int64
}

const insertUsage = "INSERT INTO {database}.usage_intake (merchant_id, event_id, customer_id, currency, event_type, invoker, " +
	"invoker_type, outcome, source, source_id, stream_id, n, occurred_at, admitted_at, ingested_at, period_starts_at, " +
	"dimensions, metadata, stated, charged, forgiven, `charges.meter`, `charges.cell`, `charges.price_id`, " +
	"`charges.quantity`, `charges.stated`, `charges.amount`, `charges.discount`, `limits.key`, `limits.window_starts_at`, `limits.window_ends_at`, `limits.units`)"

// InsertUsage waits for ClickHouse to apply the raw events and their rollups.
// token names the insert: the same token again, from a resend, another
// worker or a retry after the insert failed in some of the views, adds
// nothing to a table that already took it (DedupWindow), so the first copy
// counts, once, in every table. An insert's events never change under its
// token.
func (s *Store) InsertUsage(ctx context.Context, token string, events []UsageEvent) error {
	if len(events) == 0 {
		return nil
	}
	if token == "" {
		return errors.New("eventstore: a usage insert needs its deduplication token")
	}
	if err := s.Availability(); err != nil {
		return err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	ctx = clickhouse.Context(ctx, clickhouse.WithAsync(true), clickhouse.WithSettings(clickhouse.Settings{
		"insert_deduplication_token":                         token,
		"deduplicate_insert":                                 "enable",
		"deduplicate_blocks_in_dependent_materialized_views": 1,
	}))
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
			e.InvokerType, string(e.Outcome), e.Source, e.SourceID, e.StreamID, e.N, e.OccurredAt.UTC(), e.AdmittedAt.UTC(),
			e.IngestedAt.UTC(), e.PeriodStartsAt.UTC(), dimensions, e.Metadata, e.Stated, e.Charged, e.Forgiven,
			c.meter, c.cell, c.price, c.quantity, c.stated, c.amount, c.discount, l.key, l.startsAt, l.endsAt, l.units); err != nil {
			return fmt.Errorf("eventstore: usage event %s: %w", e.EventID, err)
		}
	}
	return s.fail(ctx, "insert usage", batch.Send())
}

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
	meter, cell                        []string
	price                              []uuid.UUID
	quantity, stated, amount, discount []int64
}

func chargeColumns(in []UsageCharge) charges {
	out := charges{meter: []string{}, cell: []string{}, price: []uuid.UUID{}, quantity: []int64{}, stated: []int64{}, amount: []int64{}, discount: []int64{}}
	for _, c := range in {
		out.meter, out.cell, out.price = append(out.meter, c.Meter), append(out.cell, c.Cell), append(out.price, c.PriceID)
		out.quantity, out.stated = append(out.quantity, c.Quantity), append(out.stated, c.Stated)
		out.amount, out.discount = append(out.amount, c.Amount), append(out.discount, c.Discount)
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
