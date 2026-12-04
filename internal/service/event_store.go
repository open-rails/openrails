package service

import (
	"errors"
	"maps"
	"slices"
	"strconv"

	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// Without the event store a catalog declares no metered price, and settings
// keep nothing only usage reads: spend windows and failed-usage grace and
// cutoffs. Clearing them is allowed; what is stored stays dormant. Meters and
// limits need no store: consumptions count in PostgreSQL.

// refuseUsageCatalog refuses a document declaring what needs the event store.
func (s *Service) refuseUsageCatalog(app catalogwire.Application) error {
	if s.rt.EventStore != nil {
		return nil
	}
	var paths []string
	for _, key := range slices.Sorted(maps.Keys(app.Products)) {
		p := app.Products[key]
		for _, priceKey := range slices.Sorted(maps.Keys(p.Prices)) {
			if p.Prices[priceKey].Kind == catalogwire.PriceMetered {
				paths = append(paths, "products."+key+".prices."+priceKey)
			}
		}
	}
	return s.eventStoreRefusal("metered prices", paths)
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
	if p := settings.BillingPolicy; p != nil {
		if p.BadSpendWindows != nil && len(*p.BadSpendWindows) > 0 {
			paths = append(paths, "billing_policy.bad_spend_windows")
		}
		for i, level := range p.Levels {
			if level.BadSpendWindows != nil && len(*level.BadSpendWindows) > 0 {
				paths = append(paths, "billing_policy.levels["+strconv.Itoa(i)+"].bad_spend_windows")
			}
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
