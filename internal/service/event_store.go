package service

import (
	"errors"
	"maps"
	"slices"

	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// Without the event store a catalog declares no metered price. Meters and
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
