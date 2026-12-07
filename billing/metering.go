package billing

import (
	"time"

	"github.com/open-rails/openrails/catalog"
)

// Meter measures events of EventType: Aggregation over the value at
// ValueProperty (a count ignores it), by the properties Dimensions name.
// A property is a key or a JSONPath ($.usage.tokens). PlanPriceIDs are the
// metered prices of the plans (products in a tier group) that price it: each
// rates its holders' usage. PriceID, when present, is its default, on a
// product outside any tier group: it rates every other customer's usage.
type Meter struct {
	Key           string              `json:"key"`
	EventType     string              `json:"event_type"`
	ValueProperty string              `json:"value_property"`
	Aggregation   catalog.Aggregation `json:"aggregation"`
	Unit          string              `json:"unit"`
	Dimensions    map[string]string   `json:"dimensions"`
	// BillingSupported is whether usage of this aggregation can be billed
	// (sum and count).
	BillingSupported bool      `json:"billing_supported"`
	PriceID          *PriceID  `json:"price_id"`
	PlanPriceIDs     []PriceID `json:"plan_price_ids"`
	// Revision advances when the meter definition changes.
	Revision    int64      `json:"revision"`
	HasActivity bool       `json:"has_activity"`
	LastEventAt *time.Time `json:"last_event_at"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

// SetMeterParams declares a meter. EventType defaults to the meter's key and
// ValueProperty to value (a count meter names none); a meter with recorded
// usage keeps its definition.
type SetMeterParams struct {
	EventType     string              `json:"event_type,omitempty"`
	ValueProperty string              `json:"value_property,omitempty"`
	Aggregation   catalog.Aggregation `json:"aggregation"`
	Unit          string              `json:"unit,omitempty"`
	Dimensions    map[string]string   `json:"dimensions,omitempty"`
	// ExpectedRevision refuses the change with revision_mismatch unless the
	// meter is at this revision; 0 expects no meter.
	ExpectedRevision *int64 `json:"expected_revision,omitempty"`
}

// Bounds for meter dimension queries.
const (
	DefaultMeterQueryLimit    = 100
	MaxMeterQueryLimit        = 1000
	MaxMeterQueryGroupBy      = 8
	MaxMeterQueryFilterKeys   = 16
	MaxMeterQueryFilterValues = 256
)

// QueryMeterParams queries a meter's deduplicated raw usage events over
// [From, To), optionally filtered by customer and declared dimensions, grouped
// by declared dimensions (and optionally "customer_id"), and bucketed by
// Interval on Timezone's calendar.
type QueryMeterParams struct {
	CustomerID  *CustomerID         `json:"customer_id,omitempty"`
	CustomerKey string              `json:"customer_key,omitempty"`
	From        time.Time           `json:"from"`
	To          time.Time           `json:"to"`
	Interval    UsageInterval       `json:"interval,omitempty"`
	Timezone    string              `json:"timezone,omitempty"`
	GroupBy     []string            `json:"group_by,omitempty"`
	Filter      map[string][]string `json:"filter,omitempty"`
	Limit       int                 `json:"limit,omitempty"`
	Cursor      string              `json:"cursor,omitempty"`
}

// MeterQueryRow is one aggregated row of a meter query. WindowStart and
// WindowEnd are set when Interval is requested; CustomerID is set when
// "customer_id" is in GroupBy.
type MeterQueryRow struct {
	WindowStart *time.Time        `json:"window_start,omitempty"`
	WindowEnd   *time.Time        `json:"window_end,omitempty"`
	CustomerID  *CustomerID       `json:"customer_id,omitempty"`
	Dimensions  map[string]string `json:"dimensions"`
	Value       catalog.Decimal   `json:"value"`
	EventCount  int64             `json:"event_count"`
}

// MeterQueryResult is one page of a meter dimension query.
type MeterQueryResult struct {
	MeterKey    string              `json:"meter_key"`
	EventType   string              `json:"event_type"`
	Aggregation catalog.Aggregation `json:"aggregation"`
	Unit        string              `json:"unit"`
	From        time.Time           `json:"from"`
	To          time.Time           `json:"to"`
	Timezone    string              `json:"timezone"`
	Interval    UsageInterval       `json:"interval,omitempty"`
	GroupBy     []string            `json:"group_by"`
	Data        []MeterQueryRow     `json:"data"`
	HasMore     bool                `json:"has_more"`
	NextCursor  *string             `json:"next_cursor"`
}
