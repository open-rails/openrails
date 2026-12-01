package service

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/catalogrev"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/findings"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// Without the event store a catalog declares no meter, limit, product limit
// or metered price, and settings keep nothing only usage reads: spend windows and
// failed-usage grace and cutoffs. Clearing them is allowed; what is stored
// stays dormant.

// refuseUsageCatalog refuses a document declaring what needs the event store.
func (s *Service) refuseUsageCatalog(app catalogwire.Application) error {
	if s.rt.EventStore != nil {
		return nil
	}
	var paths []string
	for _, key := range slices.Sorted(maps.Keys(app.Meters)) {
		paths = append(paths, "meters."+key)
	}
	for _, key := range slices.Sorted(maps.Keys(app.Limits)) {
		paths = append(paths, "limits."+key)
	}
	for _, key := range slices.Sorted(maps.Keys(app.Products)) {
		p := app.Products[key]
		if p.Limits.Set && len(p.Limits.Value) > 0 {
			paths = append(paths, "products."+key+".limits")
		}
		for _, priceKey := range slices.Sorted(maps.Keys(p.Prices)) {
			if p.Prices[priceKey].Kind == catalogwire.PriceMetered {
				paths = append(paths, "products."+key+".prices."+priceKey)
			}
		}
	}
	return s.eventStoreRefusal("meters, limits and metered prices", paths)
}

// refuseUsageSettings refuses settings only usage reads.
func (s *Service) refuseUsageSettings(settings *billing.MerchantSettings) error {
	if s.rt.EventStore != nil || settings == nil {
		return nil
	}
	var paths []string
	if len(settings.DelegatedInvokerWastedSpendLimits) > 0 {
		paths = append(paths, "delegated_invoker_wasted_spend_limits")
	}
	for i, p := range settings.BillingPolicies {
		at := "billing_policies[" + strconv.Itoa(i) + "]."
		if len(p.SpendWindows) > 0 {
			paths = append(paths, at+"spend_windows")
		}
		if len(p.BadSpendWindows) > 0 {
			paths = append(paths, at+"bad_spend_windows")
		}
	}
	return s.eventStoreRefusal("spend windows and failed-usage windows", paths)
}

func (s *Service) eventStoreRefusal(what string, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	var refusal *apperr.Error
	if err := s.rt.RequireEventStore(what); !errors.As(err, &refusal) {
		return err
	}
	return refusal.WithParam(paths[0]).WithMetadata(map[string]any{"paths": paths})
}

// removeDormantUsage archives active metered prices when a catalog is applied
// without an event store. It removes unreferenced meters, limits, overrides,
// adjustments and windows.
func (s *Service) removeDormantUsage(ctx context.Context) error {
	if s.rt.EventStore != nil {
		return nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	q := s.catalogDatabase().Gen(ctx)
	id := mid.UUID()
	archived, err := q.ArchiveDormantMeteredPrices(ctx, id)
	if err != nil {
		return err
	}
	moved := make([]catalogrev.PriceKey, 0, len(archived))
	for _, price := range archived {
		moved = append(moved, catalogrev.PriceKey{ProductID: price.ProductID, Key: price.Key})
	}
	if err := catalogrev.StepPriceKeys(ctx, q, id, moved); err != nil {
		return err
	}
	for _, remove := range []func(context.Context, uuid.UUID) error{q.DeleteDormantProductLimits, q.DeleteDormantLimitOverrides,
		q.DeleteDormantLimitAdjustments, q.DeleteDormantLimitWindows, q.DeleteDormantLimits, q.DeleteDormantMeters, q.DeleteDormantUsageOwners} {
		if err := remove(ctx, id); err != nil {
			return err
		}
	}
	_, err = findings.ResolveConfig(ctx, q, id, eventstore.DormantFindingType, eventstore.DormantFindingSubject)
	return err
}
