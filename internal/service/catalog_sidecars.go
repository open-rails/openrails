package service

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/catalogrules"
	"github.com/open-rails/openrails/internal/db/gen"
)

func readCatalogMeters(ctx context.Context, q *gen.Queries, merchantID uuid.UUID) ([]catalogrules.Meter, error) {
	rows, err := q.ListCatalogMeters(ctx, merchantID)
	if err != nil {
		return nil, err
	}
	meters := make([]catalogrules.Meter, 0, len(rows))
	for _, row := range rows {
		meter := catalogrules.Meter{Key: row.Key, EventType: row.EventType, ValueProperty: row.ValueProperty,
			Aggregation: catalog.Aggregation(row.Aggregation), Unit: row.Unit}
		if err := json.Unmarshal(row.Dimensions, &meter.Dimensions); err != nil {
			return nil, err
		}
		meters = append(meters, meter)
	}
	return meters, nil
}
