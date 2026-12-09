package taxproviders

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

// ConfigSource loads all declared tax provider documents for a merchant.
type ConfigSource = providerkit.ConfigSource

// RouterOptions configures MerchantTaxRouter.
type RouterOptions struct {
	Registry              *Registry
	Config                ConfigSource
	Fallback              billing.TaxCalculator
	Endpoints             map[string]string
	Transport             http.RoundTripper
	Policy                httpx.Policy
	AllowInsecureLoopback bool
	Log                   *slog.Logger
}

// MerchantTaxRouter implements billing.TaxCalculator by routing each merchant's
// Calculate, Commit, and Reverse calls to that merchant's Vault-backed
// tax_providers/<key> driver, while falling back cleanly to an embedded host's
// Deps.TaxCalculator when the merchant has no Vault-backed tax provider.
//
// Archived provider keys are retained for Commit and Reverse calls referencing
// their key so historical invoices can always commit and reverse cleanly after
// key rotation or provider migration.
type MerchantTaxRouter struct {
	registry *Registry
	inner    *providerkit.Router[billing.TaxCalculator]
}

// NewRouter constructs a MerchantTaxRouter with a single shared HTTP transport
// (when opts.Transport is nil) so FileSource lookups and Vault credential
// rotations never allocate or leak transports.
func NewRouter(opts RouterOptions) *MerchantTaxRouter {
	reg := opts.Registry
	if reg == nil {
		reg = DefaultRegistry()
	}
	return &MerchantTaxRouter{
		registry: reg,
		inner: providerkit.NewRouter(providerkit.RouterOptions[billing.TaxCalculator]{
			PkgName:               "taxproviders",
			Domain:                "tax provider",
			Config:                opts.Config,
			Build:                 func(_ context.Context, p providerkit.BuildParams) (billing.TaxCalculator, error) { return reg.Build(p) },
			Fallback:              opts.Fallback,
			DefaultTimeout:        exthttp.DefaultTimeout,
			Endpoints:             opts.Endpoints,
			Transport:             opts.Transport,
			Policy:                opts.Policy,
			AllowInsecureLoopback: opts.AllowInsecureLoopback,
			Log:                   opts.Log,
		}),
	}
}

// Registry returns the driver registry backing r.
func (r *MerchantTaxRouter) Registry() *Registry {
	if r == nil {
		return nil
	}
	return r.registry
}

// Calculate routes to the merchant's active non-archived tax provider in Vault,
// stamping ProviderKey on the result, or falls back to the embedded host
// TaxCalculator when no Vault provider is active for the merchant.
func (r *MerchantTaxRouter) Calculate(ctx context.Context, req billing.TaxCalculationRequest) (billing.TaxCalculationResult, error) {
	if r == nil {
		return billing.TaxCalculationResult{}, errors.New("taxproviders: router is nil")
	}
	calc, key, err := r.inner.ResolveActive(ctx, req.MerchantID)
	if err != nil {
		return billing.TaxCalculationResult{}, err
	}
	res, err := calc.Calculate(ctx, req)
	if err != nil {
		return billing.TaxCalculationResult{}, err
	}
	if key != "" {
		// Unconditionally stamp the resolved Vault key so a remote provider
		// cannot spoof another key; preserve res.ProviderKey only for embedded
		// fallback calculators (where key == "").
		res.ProviderKey = key
	}
	return res, nil
}

// Commit routes to the exact provider key recorded on the invoice (even if that
// provider key has since been archived), or falls back when ProviderKey is empty.
func (r *MerchantTaxRouter) Commit(ctx context.Context, req billing.TaxCommitRequest) (billing.TaxCommitResult, error) {
	if r == nil {
		return billing.TaxCommitResult{}, errors.New("taxproviders: router is nil")
	}
	calc, err := r.inner.ResolveForKey(ctx, req.MerchantID, req.ProviderKey)
	if err != nil {
		return billing.TaxCommitResult{}, err
	}
	return calc.Commit(ctx, req)
}

// Reverse routes to the exact provider key recorded on the invoice (even if that
// provider key has since been archived), or falls back when ProviderKey is empty.
func (r *MerchantTaxRouter) Reverse(ctx context.Context, req billing.TaxReversalRequest) (billing.TaxReversalResult, error) {
	if r == nil {
		return billing.TaxReversalResult{}, errors.New("taxproviders: router is nil")
	}
	calc, err := r.inner.ResolveForKey(ctx, req.MerchantID, req.ProviderKey)
	if err != nil {
		return billing.TaxReversalResult{}, err
	}
	return calc.Reverse(ctx, req)
}
