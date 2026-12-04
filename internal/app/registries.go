package app

import (
	"github.com/open-rails/openrails/internal/custodians"
	btcust "github.com/open-rails/openrails/internal/custodians/basistheory"
	hscust "github.com/open-rails/openrails/internal/custodians/hyperswitch"
	nmicust "github.com/open-rails/openrails/internal/custodians/nmi"
	platformcust "github.com/open-rails/openrails/internal/custodians/platform"
	stripecust "github.com/open-rails/openrails/internal/custodians/stripe"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/railresolve"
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
			NMIClientsFn: func() *railresolve.NMIFactory { return r.NMIClients },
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
			MerchantsFn:     merchantsFn,
			RailConfigsFn:   func() railresolve.Source { return r.RailConfigs },
			StripeClientsFn: func() *stripeapi.Factory { return r.StripeClients },
			DispatcherFn:    dispatcherFn,
			Log:             r.Log,
		}),
		solanarail.New(solanarail.Deps{
			DB:           r.DB,
			MerchantsFn:  merchantsFn,
			RPCResolver:  r.SolanaRPCResolver,
			SolanaRPCURL: r.ProviderEndpoints.SolanaRPCURL,
			Log:          r.Log,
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
		platformcust.New(btcust.NewAccountUpdater),
	)

	if r.WebhookDispatcher != nil {
		r.WebhookDispatcher.Rails = r.Rails
		r.WebhookDispatcher.Custodians = r.Custodians
	}
}
