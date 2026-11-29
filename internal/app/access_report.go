package app

import (
	"github.com/open-rails/openrails/internal/accessreport"
	"github.com/open-rails/openrails/internal/reconcile"
)

// AccessReports reads the runtime's merchants' access reports with the
// verifier's provider readers.
func (r *Runtime) AccessReports() *accessreport.Reports {
	return &accessreport.Reports{DB: r.DB, Clock: r.Clock, Log: r.Log,
		Builder: reconcile.MerchantFetcherBuilder{StripeClients: r.StripeClients, Config: r.Config, Endpoints: r.ProviderEndpoints, Merchants: r.Merchants,
			DB: r.DB, NMIClients: r.NMIClients, DataLinkPacing: r.DataLinkPacing(), Log: r.Log}}
}
