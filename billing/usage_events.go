package billing

import (
	"bytes"
	"encoding/json"
	"time"

	"github.com/open-rails/openrails/catalog"
)

// Bounds of one batch of usage events, sent to CreateUsageEvents or carried
// by a sync: at most MaxUsageEvents events, whose JSON takes at most
// MaxUsageEventBytes. An event's properties take at most
// MaxUsagePropertiesBytes as compact JSON (invalid_param, properties).
const (
	MaxUsageEvents          = 10_000
	MaxUsageEventBytes      = 4 << 20
	MaxUsagePropertiesBytes = 4096
)

// UsageEvent is one usage event: what the endpoint, a gate's sync, Gate.Record
// and a gate's outbox carry. Its identity is (merchant, Source, ID), and it
// names one event of one customer: a copy sent again, by either path, counts
// once per customer while the store keeps raw events, and is answered as its
// first copy was. The same id sent for two customers is a sender error and
// may count for both. An event with no ID is given a UUIDv7, so a retry of it
// counts again. An event that does not decode from JSON is refused alone
// (DecodeError).
//
// It names its customer by CustomerID or by CustomerKey, the merchant's own
// key for it (UpdateCustomerParams.Key), exactly one (invalid_param); a key no
// customer of the merchant holds refuses it customer_not_found. Timestamp
// places it in its pricing period and day: receipt when zero, up to 35 days
// back and not ahead. The events route refuses one dated longer ago than the
// store keeps raw events, less a day, with no copy found (usage_expired). Properties hold what its meters read (a meter's
// value_property, by default value, and its dimensions) and anything else
// the sender keeps with it. A meter's value is a decimal in its unit, a JSON
// number or a numeric string ("0.25"), read exactly into micro-units
// (catalog.Unit to a unit): more than six decimal places, a negative value or
// more than MaxUsageValue micro-units is refused invalid_param naming it.
//
// Currency is inferred when the merchant's metered prices price EventType in
// exactly one currency; when none prices it, several do, or a price takes any
// currency, it is required (invalid_param). Outcome is succeeded when empty;
// a failed event states its cost in Amount, which otherwise is what a
// dynamic price charges. Invoker is who acted, of InvokerType (customer when
// empty). AdmittedAt is when a gate admitted its request, placing it in the
// limit windows current then; null is Timestamp.
type UsageEvent struct {
	ID          string           `json:"id,omitempty"`
	Source      string           `json:"source,omitempty"`
	CustomerID  CustomerID       `json:"customer_id,omitzero"`
	CustomerKey string           `json:"customer_key,omitempty"`
	EventType   string           `json:"event_type"`
	Timestamp   time.Time        `json:"timestamp,omitzero"`
	Properties  UsageProperties  `json:"properties,omitempty"`
	Currency    catalog.Currency `json:"currency,omitempty"`
	Outcome     UsageOutcome     `json:"outcome,omitempty"`
	Invoker     string           `json:"invoker,omitempty"`
	InvokerType InvokerType      `json:"invoker_type,omitempty"`
	Amount      *int64           `json:"amount,omitempty,string"`
	AdmittedAt  *time.Time       `json:"admitted_at,omitempty"`

	decodeErr error
}

// UnmarshalJSON decodes an event strictly, refusing a field it does not
// declare. An event that does not decode keeps its id and source and why, so
// intake refuses it alone and never its batch.
func (e *UsageEvent) UnmarshalJSON(raw []byte) error {
	type plain UsageEvent
	var p plain
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	err := d.Decode(&p)
	if err == nil {
		*e = UsageEvent(p)
		return nil
	}
	var named struct {
		ID     string `json:"id"`
		Source string `json:"source"`
	}
	_ = json.Unmarshal(raw, &named)
	*e = UsageEvent{ID: named.ID, Source: named.Source, decodeErr: err}
	return nil
}

// DecodeError is why the event did not decode from JSON, nil for one that did
// or was built in Go.
func (e UsageEvent) DecodeError() error { return e.decodeErr }

// MaxUsageValue is the most micro-units one event, or one admission's
// estimate, adds to a meter: 9007199254.740992 of its unit. Limits count
// usage in the admission store, whose scripts count in doubles, exact to
// 2^53; rating, limits and gates refuse the same values.
const MaxUsageValue int64 = 1 << 53

// UsageProperties are a usage event's properties: strings, numbers, booleans
// and objects of them. Numbers decode exactly, as json.Number.
type UsageProperties map[string]any

// UnmarshalJSON decodes numbers as json.Number, so an integer past 2^53
// reaches a meter as it was sent.
func (p *UsageProperties) UnmarshalJSON(raw []byte) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var m map[string]any
	if err := d.Decode(&m); err != nil {
		return err
	}
	*p = m
	return nil
}

// CreateUsageEventsParams is one batch of usage events: 1 to MaxUsageEvents,
// in a body of at most MaxUsageEventBytes.
type CreateUsageEventsParams struct {
	Events []UsageEvent `json:"events"`
}

// CreateUsageEventsResult answers a batch: every event not refused is
// stored. A refused event is kept with its code, so sending it again answers
// the same refusal.
type CreateUsageEventsResult struct {
	Refused []UsageEventRefusal `json:"refused"`
}

// UsageEventRefusal is one refused event, by its index in the batch: ID is
// its id (the one it was given when it had none), Status what it alone
// answers, with Error.
type UsageEventRefusal struct {
	Index  int           `json:"index"`
	ID     string        `json:"id"`
	Status int           `json:"status"`
	Error  *ErrorDetails `json:"error"`
}

// UsageEventRef names one event of a gate's outbox.
type UsageEventRef struct {
	StreamID UsageStreamID `json:"stream_id"`
	Source   string        `json:"source"`
	ID       string        `json:"id"`
}

// OutboxItem is one usage event as a gate's outbox stores it: its id is
// minted before Put, so a resend after a crash sends the same id, on the
// stream it was first queued on.
type OutboxItem struct {
	StreamID UsageStreamID `json:"stream_id"`
	Event    UsageEvent    `json:"event"`
}

// Ref names the item's event.
func (o OutboxItem) Ref() UsageEventRef {
	return UsageEventRef{StreamID: o.StreamID, Source: o.Event.Source, ID: o.Event.ID}
}
