package app

import (
	"github.com/open-rails/openrails/internal/modules/catalog/manage"
	"github.com/open-rails/openrails/internal/modules/ledger"
)

// CatalogManager returns the catalog management, document apply, allowance,
// meter, and public pricing service backed by this runtime.
func (r *Runtime) CatalogManager() *manage.Service {
	if r == nil {
		return nil
	}
	var collectible ledger.UsageCollectibility
	if r.Collector != nil {
		collectible = r.Collector.CanCollectUsage
	}
	return manage.New(r.Log, manage.Deps{
		DB:                    r.DB,
		Clock:                 r.Clock,
		ProductService:        r.ProductService,
		PriceService:          r.PriceService,
		DestructiveAdmissions: r.DestructiveAdmissions,
		EventStore:            r.EventStore,
		Idempotency:           r.Idempotency,
		Merchants:             r.Merchants,
		CanCollectUsage:       collectible,
		MerchantChanged:       r.MerchantChanged,
		ProviderCatalogs:      r.ProviderCatalogs,
		RequireEventStore:     r.RequireEventStore,
	})
}
