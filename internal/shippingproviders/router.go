package shippingproviders

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/providerkit"
	"github.com/open-rails/openrails/internal/shared/exthttp"
	"github.com/open-rails/openrails/internal/shared/httpx"
)

// ErrNoProvider signals that a merchant has neither an active Vault/document
// shipping_providers entry nor an embedded host Fallback ShippingCalculator.
// internal/modules/shipping treats this sentinel as "no router provider
// configured" so ShippingSettings.Webhook (when configured) runs cleanly.
var ErrNoProvider = errors.New("shippingproviders: no active external shipping provider configured for merchant")

// ConfigSource loads all declared shipping provider documents for a merchant.
type ConfigSource = providerkit.ConfigSource

// RouterOptions configures MerchantShippingRouter.
type RouterOptions struct {
	Registry              *Registry
	Config                ConfigSource
	Fallback              billing.ShippingCalculator
	Endpoints             map[string]string
	Transport             http.RoundTripper
	Policy                httpx.Policy
	AllowInsecureLoopback bool
	Log                   *slog.Logger
}

// MerchantShippingRouter implements billing.ShippingCalculator by routing each
// merchant's Quote calls to that merchant's active Vault-backed
// shipping_providers/<key> driver, falling back to an embedded host's
// Deps.ShippingCalculator when configured, or returning ErrNoProvider so
// internal/modules/shipping falls through cleanly to ShippingSettings.Webhook.
type MerchantShippingRouter struct {
	registry *Registry
	inner    *providerkit.Router[billing.ShippingCalculator]
}

// NewRouter constructs a MerchantShippingRouter with a single shared HTTP
// transport (when opts.Transport is nil) so FileSource lookups and Vault
// credential rotations never allocate or leak transports.
func NewRouter(opts RouterOptions) *MerchantShippingRouter {
	reg := opts.Registry
	if reg == nil {
		reg = DefaultRegistry()
	}
	return &MerchantShippingRouter{
		registry: reg,
		inner: providerkit.NewRouter(providerkit.RouterOptions[billing.ShippingCalculator]{
			PkgName:               "shippingproviders",
			Domain:                "shipping provider",
			Config:                opts.Config,
			Build:                 reg.Build,
			Fallback:              opts.Fallback,
			NoProviderErr:         ErrNoProvider,
			DefaultTimeout:        exthttp.ShippingDefaultTimeout,
			Endpoints:             opts.Endpoints,
			Transport:             opts.Transport,
			Policy:                opts.Policy,
			AllowInsecureLoopback: opts.AllowInsecureLoopback,
			Log:                   opts.Log,
		}),
	}
}

// Registry returns the driver registry backing r.
func (r *MerchantShippingRouter) Registry() *Registry {
	if r == nil {
		return nil
	}
	return r.registry
}

// Quote routes to the merchant's active non-archived shipping provider in Vault
// or merchant document, falling back to opts.Fallback (embedded host
// Deps.ShippingCalculator), or returning ErrNoProvider so callers can fall
// through cleanly to ShippingSettings.Webhook.
func (r *MerchantShippingRouter) Quote(ctx context.Context, req billing.ShippingQuoteRequest) (billing.ShippingQuoteResult, error) {
	if r == nil {
		return billing.ShippingQuoteResult{}, ErrNoProvider
	}
	calc, _, err := r.inner.ResolveActive(ctx, req.MerchantID)
	if err != nil {
		return billing.ShippingQuoteResult{}, err
	}
	return calc.Quote(ctx, req)
}
