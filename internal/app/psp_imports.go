package app

import (
	"time"

	"github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/modules/catalog/providercatalog"
	"github.com/open-rails/openrails/internal/pspimport"
)

// ProviderCatalogs reads the merchants' PSP catalogs with the runtime's
// current merchants and clients.
func (r *Runtime) ProviderCatalogs() *providercatalog.Catalogs {
	if r == nil || r.DB == nil {
		return nil
	}
	return &providercatalog.Catalogs{DB: r.DB, Merchants: r.Merchants, NMI: r.NMIClients, Stripe: r.StripeClients, Clock: r.Clock, Log: r.Log,
		Changed: r.MerchantChanged}
}

// PSPImporter runs PSP imports over the runtime's current merchants, NMI
// clients and directory.
func (r *Runtime) PSPImporter() *pspimport.Importer {
	if r == nil || r.DB == nil {
		return nil
	}
	im := &pspimport.Importer{DB: r.DB, Merchants: r.Merchants, NMI: r.NMIClients, Stripe: r.StripeClients, Catalogs: r.ProviderCatalogs(),
		CCBillDataLinkURL: r.ProviderEndpoints.CCBillDataLinkURL, DataLinkPacing: r.DataLinkPacing(), Directory: r.Contacts,
		Clock: r.Clock, Log: r.Log}
	if r.Disputes != nil {
		im.Disputes = r.Disputes
	}
	return im
}

// DataLinkPacing keeps live CCBill accounts' DataLink slots in the abuse
// state, which every instance shares through Redis, on the runtime's clock.
// A slot lost with Redis costs one request CCBill refuses, which waits like
// any other.
func (r *Runtime) DataLinkPacing() ccbill.Pacing {
	var pacing ccbill.Pacing
	if r == nil {
		return pacing
	}
	if r.AbuseState != nil {
		pacing.Slots = r.AbuseState
	}
	if r.Clock != nil {
		pacing.Now = r.Clock.Now
	} else {
		pacing.Now = time.Now
	}
	return pacing
}
