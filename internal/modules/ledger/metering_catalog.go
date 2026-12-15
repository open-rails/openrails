package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/catalogrules"
	"github.com/open-rails/openrails/internal/catalogrules/syntax"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/ratecard"
)

var (
	ErrUsageMeterNotFound = errors.New("usage meter not found")
	ErrMeterInUse         = errors.New("usage meter is in use")
	ErrMeterPriceConflict = errors.New("usage meter change conflicts with its metered price")
)

// meterKeyPosition is the keyset position of a list ordered by one key.
type meterKeyPosition struct {
	Key string `json:"k"`
}

func afterMeterKey(cursor string) (*string, error) {
	var position meterKeyPosition
	present, err := pagination.Decode(cursor, &position)
	if err != nil || !present {
		return nil, err
	}
	if position.Key == "" {
		return nil, pagination.ErrInvalidCursor
	}
	return &position.Key, nil
}

// ListUsageMeters returns one keyset page of meters, by key.
func (s *Service) ListUsageMeters(ctx context.Context, page billing.PageRequest) (billing.ListPage[billing.Meter], error) {
	var out billing.ListPage[billing.Meter]
	if s == nil || s.db == nil {
		return out, fmt.Errorf("money service not initialized")
	}
	limit, err := pagination.Limit(page)
	if err != nil {
		return out, err
	}
	after, err := afterMeterKey(page.Cursor)
	if err != nil {
		return out, err
	}
	tenant, err := merchant.Require(ctx)
	if err != nil {
		return out, err
	}
	var meters []billing.Meter
	err = s.db.RunInMerchantConn(ctx, func(ctx context.Context) error {
		rows, err := gen.New(s.db.Qx(ctx)).ListUsageMetersWithCatalog(ctx, gen.ListUsageMetersWithCatalogParams{
			MerchantID: tenant.UUID(), AfterKey: after, FetchLimit: pagination.Fetch(limit),
		})
		if err != nil {
			return fmt.Errorf("list usage meters: %w", err)
		}
		meters = make([]billing.Meter, 0, len(rows))
		for _, row := range rows {
			meter, err := usageMeterFromListRow(row)
			if err != nil {
				return err
			}
			meters = append(meters, meter)
		}
		return nil
	})
	if err != nil {
		return out, err
	}
	out = pagination.Cut(meters, limit, func(m billing.Meter) any { return meterKeyPosition{Key: m.Key} })
	if err := s.meterActivity(ctx, out.Items); err != nil {
		return billing.ListPage[billing.Meter]{}, err
	}
	return out, nil
}

// GetUsageMeterDefinition returns one meter's catalog definition without
// querying the event store for usage activity.
func (s *Service) GetUsageMeterDefinition(ctx context.Context, meterKey string) (*billing.Meter, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("money service not initialized")
	}
	if err := syntax.ValidateApplicationKey(meterKey, "meter"); err != nil {
		return nil, err
	}
	tenant, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}

	var meter billing.Meter
	err = s.db.RunInMerchantConn(ctx, func(ctx context.Context) error {
		row, queryErr := gen.New(s.db.Qx(ctx)).GetUsageMeterWithCatalog(
			ctx,
			gen.GetUsageMeterWithCatalogParams{MerchantID: tenant.UUID(), MeterKey: meterKey},
		)
		if queryErr != nil {
			if errors.Is(queryErr, pgx.ErrNoRows) {
				return ErrUsageMeterNotFound
			}
			return queryErr
		}
		meter, queryErr = usageMeterFromGetRow(row)
		return queryErr
	})
	if err != nil {
		return nil, err
	}
	return &meter, nil
}

// GetUsageMeter returns one meter with its default and plan prices.
func (s *Service) GetUsageMeter(ctx context.Context, meterKey string) (*billing.Meter, error) {
	meter, err := s.GetUsageMeterDefinition(ctx, meterKey)
	if err != nil {
		return nil, err
	}
	one := []billing.Meter{*meter}
	if err := s.meterActivity(ctx, one); err != nil {
		return nil, err
	}
	out := one[0]
	return &out, nil
}

type usageMeterRecord struct {
	key                string
	eventType          string
	effectiveEventType string
	valueProperty      string
	aggregation        string
	unit               string
	dimensions         []byte
	revision           int64
	createdAt          time.Time
	updatedAt          time.Time
	priceID            string
	planPriceIDs       []string
}

func usageMeterFromListRow(row gen.ListUsageMetersWithCatalogRow) (billing.Meter, error) {
	return usageMeterFromRecord(usageMeterRecord{
		key: row.Key, eventType: row.EventType, effectiveEventType: row.EffectiveEventType,
		valueProperty: row.ValueProperty, aggregation: row.Aggregation, unit: row.Unit,
		dimensions: row.Dimensions, revision: row.Revision, createdAt: row.CreatedAt, updatedAt: row.UpdatedAt,
		priceID: row.PriceID, planPriceIDs: row.PlanPriceIds,
	})
}

func usageMeterFromGetRow(row gen.GetUsageMeterWithCatalogRow) (billing.Meter, error) {
	return usageMeterFromRecord(usageMeterRecord{
		key: row.Key, eventType: row.EventType, effectiveEventType: row.EffectiveEventType,
		valueProperty: row.ValueProperty, aggregation: row.Aggregation, unit: row.Unit,
		dimensions: row.Dimensions, revision: row.Revision, createdAt: row.CreatedAt, updatedAt: row.UpdatedAt,
		priceID: row.PriceID, planPriceIDs: row.PlanPriceIds,
	})
}

// usageMeterFromRecord reads a meter row; its event type is the effective
// one (the key when none is declared).
func usageMeterFromRecord(row usageMeterRecord) (billing.Meter, error) {
	meter := billing.Meter{
		Key: row.key, EventType: row.effectiveEventType, ValueProperty: row.valueProperty,
		Aggregation: catalog.Aggregation(row.aggregation), Unit: row.unit,
		Revision: row.revision, CreatedAt: row.createdAt, UpdatedAt: row.updatedAt,
	}
	if err := json.Unmarshal(row.dimensions, &meter.Dimensions); err != nil {
		return meter, fmt.Errorf("decode meter %q dimensions: %w", meter.Key, err)
	}
	if meter.Dimensions == nil {
		meter.Dimensions = map[string]string{}
	}
	meter.BillingSupported = catalogrules.BillingSupported(meter.Aggregation)
	if row.priceID != "" {
		meter.PriceID = new(billing.PriceID(row.priceID))
	}
	meter.PlanPriceIDs = make([]billing.PriceID, 0, len(row.planPriceIDs))
	for _, id := range row.planPriceIDs {
		meter.PlanPriceIDs = append(meter.PlanPriceIDs, billing.PriceID(id))
	}
	return meter, nil
}

func usageMeterSemanticsEqual(left, right catalogrules.Meter) bool {
	return effectiveMeterEventType(left) == effectiveMeterEventType(right) &&
		left.ValueProperty == right.ValueProperty &&
		left.Aggregation == right.Aggregation &&
		left.Unit == right.Unit &&
		maps.Equal(left.Dimensions, right.Dimensions)
}

// meterActivity sets each meter's latest usage, by its event type, from the
// event store: the start of the UTC quarter hour it last had usage in.
func (s *Service) meterActivity(ctx context.Context, meters []billing.Meter) error {
	store := s.db.EventStore()
	if store == nil || len(meters) == 0 {
		return nil
	}
	types := make([]string, 0, len(meters))
	for _, m := range meters {
		types = append(types, m.EventType)
	}
	last, err := store.LastUsage(ctx, types)
	if err != nil {
		return err
	}
	for i := range meters {
		if at, ok := last[meters[i].EventType]; ok {
			meters[i].HasActivity, meters[i].LastEventAt = true, &at
		}
	}
	return nil
}

func usageMeterHasActivity(
	ctx context.Context,
	tx pgx.Tx,
	merchantID uuid.UUID,
	existing catalogrules.Meter,
	replacement catalogrules.Meter,
) (bool, error) {
	eventTypes := []string{effectiveMeterEventType(existing)}
	replacementEventType := effectiveMeterEventType(replacement)
	if replacementEventType != eventTypes[0] {
		eventTypes = append(eventTypes, replacementEventType)
	}
	// Hold the merchant's settlements of these event types while the activity
	// predicate is checked, so a concurrent report cannot slip between the
	// check and the semantic update and then be reinterpreted. A sync inserts
	// its events just after it commits: one that committed a moment before
	// the check may not be in the store yet.
	queries := gen.New(tx)
	if err := queries.LockUsageEventTypes(ctx, gen.LockUsageEventTypesParams{MerchantID: merchantID, EventTypes: eventTypes}); err != nil {
		return false, fmt.Errorf("lock usage activity: %w", err)
	}
	if err := failpoint.Hit(ctx, failpoint.Site{Point: failpoint.AfterFence, Kind: MeterCorrectionFailpointKind}); err != nil {
		return false, err
	}
	store := db.EventStoreOf(queries)
	if store == nil {
		return false, nil
	}
	hasActivity, err := store.UsageExists(ctx, eventTypes)
	if err != nil {
		return false, fmt.Errorf("check usage meter activity: %w", err)
	}
	return hasActivity, nil
}

// MeterCorrectionFailpointKind names a meter correction holding its usage
// fence (failpoint.AfterFence).
const MeterCorrectionFailpointKind = "usage_meter_correction"

func effectiveMeterEventType(meter catalogrules.Meter) string {
	if meter.EventType != "" {
		return meter.EventType
	}
	return meter.Key
}

// ValidateMeteredPriceForMeter checks each live metered price and active
// customer price override of the meter against its definition.
func ValidateMeteredPriceForMeter(ctx context.Context, q *gen.Queries, mid uuid.UUID, replacement catalogrules.Meter) error {
	prices, err := q.ListActivePricesForMeter(ctx, gen.ListActivePricesForMeterParams{MerchantID: mid, MeterKey: replacement.Key})
	if err != nil {
		return err
	}
	for _, price := range prices {
		var terms ratecard.MeteredTerms
		if err := json.Unmarshal(price.MeteredTerms, &terms); err != nil {
			return fmt.Errorf("decode metered price: %w", err)
		}
		if err := catalogrules.ValidateMeterPrice("metered price", replacement.Aggregation, terms.Pricing); err != nil {
			return fmt.Errorf("%w: %v", ErrMeterPriceConflict, err)
		}
		if err := catalogrules.ValidateDimensions("metered price", replacement.Dimensions, terms.Filter, &terms.Pricing); err != nil {
			return fmt.Errorf("%w: %v", ErrMeterPriceConflict, err)
		}
	}
	overrides, err := q.ListActiveCustomerPriceOverridesByMeter(ctx, gen.ListActiveCustomerPriceOverridesByMeterParams{
		MerchantID: mid,
		MeterKey:   replacement.Key,
	})
	if err != nil {
		return err
	}
	for _, ov := range overrides {
		var pricing ratecard.RatePrice
		if err := json.Unmarshal(ov.Pricing, &pricing); err != nil {
			return fmt.Errorf("decode customer price override pricing: %w", err)
		}
		var filter map[string][]string
		if len(ov.DimensionFilter) > 0 {
			if err := json.Unmarshal(ov.DimensionFilter, &filter); err != nil {
				return fmt.Errorf("decode customer price override filter: %w", err)
			}
		}
		if err := catalogrules.ValidateMeterPrice("customer price override", replacement.Aggregation, pricing); err != nil {
			return fmt.Errorf("%w: %v", ErrMeterPriceConflict, err)
		}
		if err := catalogrules.ValidateDimensions("customer price override", replacement.Dimensions, filter, &pricing); err != nil {
			return fmt.Errorf("%w: %v", ErrMeterPriceConflict, err)
		}
	}
	return nil
}
