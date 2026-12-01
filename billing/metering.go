package billing

import (
	"time"

	"github.com/open-rails/openrails/catalog"
)

// Meter measures events of EventType using ValueProperty and GroupBy.
// PriceID, when present, names the Price that charges for its usage.
type Meter struct {
	Key           string              `json:"key"`
	EventType     string              `json:"event_type"`
	ValueProperty string              `json:"value_property"`
	Aggregation   catalog.Aggregation `json:"aggregation"`
	Unit          string              `json:"unit"`
	GroupBy       map[string]string   `json:"group_by"`
	// BillingSupported is whether usage of this aggregation can be billed
	// (sum and count).
	BillingSupported bool     `json:"billing_supported"`
	PriceID          *PriceID `json:"price_id"`
	// Revision advances when the meter definition changes.
	Revision    int64      `json:"revision"`
	HasActivity bool       `json:"has_activity"`
	LastEventAt *time.Time `json:"last_event_at"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

// SetMeterParams declares a meter. EventType defaults to the meter's key; a
// meter with recorded usage keeps its definition.
type SetMeterParams struct {
	EventType     string              `json:"event_type,omitempty"`
	ValueProperty string              `json:"value_property,omitempty"`
	Aggregation   catalog.Aggregation `json:"aggregation"`
	Unit          string              `json:"unit,omitempty"`
	GroupBy       map[string]string   `json:"group_by,omitempty"`
	// ExpectedRevision refuses the change with revision_mismatch unless the
	// meter is at this revision; 0 expects no meter.
	ExpectedRevision *int64 `json:"expected_revision,omitempty"`
}
