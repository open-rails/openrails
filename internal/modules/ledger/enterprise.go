package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/catalogrules"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
)

// CatalogRevisionWrite runs a catalog mutation and advances the merchant's
// catalog revision when rows changed.
type CatalogRevisionWrite func(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, write func(q *gen.Queries) (int64, error)) (int64, error)

// Host-owned usage meters.

// EnsureUsageMeter idempotently upserts a catalog meter. Catalog application
// validates the meter's price after writing all related Price changes.
func (s *Service) EnsureUsageMeter(ctx context.Context, meter catalogrules.Meter, checkPrice bool, writeRev CatalogRevisionWrite) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("ledger service not initialized")
	}
	if err := catalogrules.ValidateMeter("usage meter", &meter); err != nil {
		return err
	}
	dimensionsJSON, err := json.Marshal(meter.Dimensions)
	if err != nil {
		return fmt.Errorf("encode usage meter dimensions: %w", err)
	}
	tid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	return s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		queries := gen.New(tx)
		if err := queries.LockUsageMeterKey(ctx, tid.UUID().String()+":"+meter.Key); err != nil {
			return fmt.Errorf("lock usage meter: %w", err)
		}

		if err := CheckCatalogMeterAllowanceCounts(ctx, queries, tid.UUID(), meter); err != nil {
			return err
		}
		row, err := queries.GetUsageMeterForUpdate(ctx, gen.GetUsageMeterForUpdateParams{
			MerchantID: tid.UUID(), MeterKey: meter.Key,
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("load usage meter: %w", err)
		}
		operation := "insert usage meter"
		if err == nil {
			operation = "update usage meter"
			existing := catalogrules.Meter{Key: row.Key, EventType: row.EventType,
				ValueProperty: row.ValueProperty, Aggregation: catalog.Aggregation(row.Aggregation), Unit: row.Unit}
			if err := json.Unmarshal(row.Dimensions, &existing.Dimensions); err != nil {
				return fmt.Errorf("decode usage meter dimensions: %w", err)
			}
			if usageMeterSemanticsEqual(existing, meter) {
				return nil
			}
			active, err := usageMeterHasActivity(ctx, tx, tid.UUID(), existing, meter)
			if err != nil {
				return err
			}
			if active {
				return ErrMeterInUse
			}
			if checkPrice {
				if err := ValidateMeteredPriceForMeter(ctx, queries, tid.UUID(), meter); err != nil {
					return err
				}
			}
		}
		if _, err := writeRev(ctx, queries, tid.UUID(), func(q *gen.Queries) (int64, error) {
			return q.UpsertUsageMeter(ctx, gen.UpsertUsageMeterParams{
				MerchantID:    tid.UUID(),
				MeterKey:      meter.Key,
				EventType:     meter.EventType,
				ValueProperty: meter.ValueProperty,
				Aggregation:   string(meter.Aggregation),
				Unit:          meter.Unit,
				Dimensions:    dimensionsJSON,
			})
		}); err != nil {
			return fmt.Errorf("%s: %w", operation, err)
		}
		return nil
	})
}
