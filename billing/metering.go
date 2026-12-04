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
