package allowances

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/metering"
)

// Meter is a declared meter as an allowance's counts read it.
type Meter = metering.Meter

// Meters are the merchant's declared meters, by key.
func Meters(ctx context.Context, q *gen.Queries, merchantID uuid.UUID) (map[string]Meter, error) {
	rows, err := q.ListCatalogMeters(ctx, merchantID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]Meter, len(rows))
	for _, r := range rows {
		m := Meter{Key: r.Key, EventType: r.EventType, ValueProperty: r.ValueProperty, Aggregation: catalog.Aggregation(r.Aggregation), Unit: r.Unit}
		if m.EventType == "" {
			m.EventType = r.Key
		}
		if m.Aggregation == "" {
			m.Aggregation = catalog.AggregationSum
		}
		if err := json.Unmarshal(r.Dimensions, &m.Dimensions); err != nil {
			return nil, fmt.Errorf("decode meter %q dimensions: %w", r.Key, err)
		}
		out[r.Key] = m
	}
	return out, nil
}

// Usage is what an allowance's counts read of one request or event. An
// Estimate is an admission's: a value it leaves out counts as none.
type Usage = metering.Usage

// MeterUnits is what usage counts on meter m, in micro-units: catalog.Unit
// for a count meter, its value property for a sum meter.
func MeterUnits(m Meter, u Usage) (int64, error) { return metering.MeterUnits(m, u) }

// Counts reports whether the allowance's meter reads this event type.
func Counts(def Definition, meters map[string]Meter, eventType string) bool {
	return metering.Counts(def, meters, eventType)
}

// Units measures usage against the allowance's single meter.
func Units(def Definition, meters map[string]Meter, u Usage) (int64, error) {
	return metering.Units(def, meters, u)
}

const maxInt64 = int64(^uint64(0) >> 1)

// UnderUsage names a refused value's field as a gate request holds it, under
// its usage; an event's own fields name it as the event holds it.
func UnderUsage(err error) error {
	return metering.UnderUsage(err)
}
