package app

import (
	"github.com/open-rails/openrails/internal/custodians"
	btcust "github.com/open-rails/openrails/internal/custodians/basistheory"
	hscust "github.com/open-rails/openrails/internal/custodians/hyperswitch"
	nmicust "github.com/open-rails/openrails/internal/custodians/nmi"
	platformcust "github.com/open-rails/openrails/internal/custodians/platform"
	stripecust "github.com/open-rails/openrails/internal/custodians/stripe"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/rails"
	ccbillrail "github.com/open-rails/openrails/internal/rails/ccbill"
	nmirail "github.com/open-rails/openrails/internal/rails/nmi"
	solanarail "github.com/open-rails/openrails/internal/rails/solana"
	striperail "github.com/open-rails/openrails/internal/rails/stripe"
)

// WireRails builds the runtime's rail and custodian registries from its
// clients and attaches them to the webhook dispatcher. Call it once the
// clients it reads are set.
func (r *Runtime) WireRails() {
	merchantsFn := func() *merchants.Service { return r.Merchants }
	dispatcherFn := func() *webhooks.WebhookDispatcher { return r.WebhookDispatcher }

	r.Rails = rails.NewRegistry(
		nmirail.New(nmirail.Deps{
			DB:           r.DB,
			MerchantsFn:  merchantsFn,
			NMIClients:   r.NMIClients,
			DispatcherFn: dispatcherFn,
			Log:          r.Log,
		}),
		ccbillrail.New(ccbillrail.Deps{
			MerchantsFn:    merchantsFn,
			DataLinkURL:    r.ProviderEndpoints.CCBillDataLinkURL,
			DataLinkPacing: r.DataLinkPacing(),
			WebhookSources: r.ProviderEndpoints.CCBillWebhookSources,
			DispatcherFn:   dispatcherFn,
			Log:            r.Log,
		}),
		striperail.New(striperail.Deps{
			MerchantsFn:   merchantsFn,
			StripeClients: r.StripeClients,
			DispatcherFn:  dispatcherFn,
			Log:           r.Log,
		}),
		solanarail.New(solanarail.Deps{
			RPCResolver: r.SolanaRPCResolver,
		}),
	)

	r.Custodians = custodians.NewRegistry(
		nmicust.New(),
		stripecust.New(),
		btcust.New(btcust.Deps{
			Verifiers:    r.BasisTheoryWebhooks,
			DispatcherFn: dispatcherFn,
			Log:          r.Log,
		}),
		hscust.New(),
		platformcust.New(),
	)

	if r.WebhookDispatcher != nil {
		r.WebhookDispatcher.Rails = r.Rails
		r.WebhookDispatcher.Custodians = r.Custodians
	}
}
