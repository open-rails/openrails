package app

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/custodians"
	btcust "github.com/open-rails/openrails/internal/custodians/basistheory"
	hscust "github.com/open-rails/openrails/internal/custodians/hyperswitch"
	platformcust "github.com/open-rails/openrails/internal/custodians/platform"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/identity"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/merchants"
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

	r.Rails = rails.NewRegistry(
		nmirail.New(nmirail.Deps{
			DB:           r.DB,
			MerchantsFn:  merchantsFn,
			NMIClientsFn: func() *nmirail.NMIFactory { return r.NMIClients },
			ContactsFn:   func() identity.Directory { return r.Contacts },
			Log:          r.Log,
		}),
		ccbillrail.New(ccbillrail.Deps{
			DB:             r.DB,
			MerchantsFn:    merchantsFn,
			RailConfigsFn:  func() railresolve.Source { return r.RailConfigs },
			DataLinkURL:    r.ProviderEndpoints.CCBillDataLinkURL,
			DataLinkPacing: r.DataLinkPacing(),
			WebhookSources: r.ProviderEndpoints.CCBillWebhookSources,
			Log:            r.Log,
		}),
		striperail.New(striperail.Deps{
			MerchantsFn:     merchantsFn,
			RailConfigsFn:   func() railresolve.Source { return r.RailConfigs },
			StripeClientsFn: func() *stripeapi.Factory { return r.StripeClients },
			Log:             r.Log,
		}),
		solanarail.New(solanarail.Deps{
			DB:           r.DB,
			RPCResolver:  r.SolanaRPCResolver,
			SolanaRPCURL: r.ProviderEndpoints.SolanaRPCURL,
			Log:          r.Log,
		}),
	)

	hsDeps := hscust.Deps{ConfigFn: r.EffectiveConfig}
	if r.Config != nil && r.Config.HyperSwitch != (billing.HyperSwitchConfig{}) {
		if canonical, err := custodians.CanonicalDeploymentURL(r.Config.HyperSwitch.APIBaseURL); err == nil {
			hsDeps.APIBaseURL = canonical
			hsDeps.SDKURL = r.Config.HyperSwitch.SDKURL
			hsDeps.Fixture = config.HyperSwitchFixture(r.Config)
		}
	}

	r.Custodians = custodians.NewRegistry(
		custodians.StaticAdapterFor(models.CustodianNMI),
		custodians.StaticAdapterFor(models.CustodianStripe),
		btcust.New(btcust.Deps{
			Transport: r.CustodianTransports.TransportFor(models.CustodianBasisTheory),
			Log:       r.Log,
		}),
		hscust.New(hsDeps),
		platformcust.New(platformcust.Deps{
			Updater:      btcust.NewAccountUpdater,
			Transport:    btcust.NewDetokenizingTransport(r.Log),
			TokenCapture: btcust.NewTokenCapture(r.Log),
		}),
	)
	custodians.SetDefault(r.Custodians)

	if r.WebhookDispatcher != nil {
		r.WebhookDispatcher.Rails = r.Rails
		r.WebhookDispatcher.Custodians = r.Custodians
	}
}
