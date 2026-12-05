package allowances

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/catalogrules"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// Meter is a declared meter as an allowance's counts read it.
type Meter = catalogrules.Meter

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
type Usage struct {
	EventType  string
	Properties map[string]any
	Estimate   bool
}

// MeterUnits is what usage counts on meter m, in micro-units: catalog.Unit
// for a count meter, its value property for a sum meter.
func MeterUnits(m Meter, u Usage) (int64, error) { return quantity(m, u) }

// Counts reports whether the allowance's meter reads this event type.
func Counts(def Definition, meters map[string]Meter, eventType string) bool {
	m, ok := meters[def.Meter]
	return ok && m.EventType == eventType
}

// Units measures usage against the allowance's single meter.
func Units(def Definition, meters map[string]Meter, u Usage) (int64, error) {
	if !Counts(def, meters, u.EventType) {
		return 0, nil
	}
	return quantity(meters[def.Meter], u)
}

const maxInt64 = int64(^uint64(0) >> 1)

// quantity is what u adds to a count or sum meter.
func quantity(m Meter, u Usage) (int64, error) {
	switch m.Aggregation {
	case catalog.AggregationCount, catalog.AggregationSum:
	default:
		return 0, fmt.Errorf("meter %q: aggregation %q cannot count toward an allowance", m.Key, m.Aggregation)
	}
	return m.Quantity(u.event())
}

func (u Usage) event() catalogrules.Event {
	return catalogrules.Event{Properties: u.Properties, Estimate: u.Estimate}
}

// UnderUsage names a refused value's field as a gate request holds it, under
// its usage; an event's own fields name it as the event holds it.
func UnderUsage(err error) error {
	var coded *apperr.Error
	if errors.As(err, &coded) && coded.Param != "" {
		return coded.WithParam("usage." + coded.Param)
	}
	return err
}
