package taxproviders

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/integrations/tax/taxhttp"
	"github.com/open-rails/openrails/internal/shared/httpx"
)

// ProviderDoc is one merchant's external tax provider document as loaded from
// Vault KV v2 (<prefix>/merchants/<mid>/tax_providers/<key>) or a merchant file.
type ProviderDoc struct {
	Key         string
	Kind        string
	Environment string
	Settings    map[string]any
	Secrets     map[string]string
	Active      bool
	Archived    bool
	Revision    int64
}

// ConfigSource loads all declared tax provider documents for a merchant.
type ConfigSource func(ctx context.Context, id billing.MerchantID) (map[string]ProviderDoc, error)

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

type cacheKey struct {
	merchant billing.MerchantID
	key      string
}

type cachedCalculator struct {
	revision    int64
	kind        string
	environment string
	calc        billing.TaxCalculator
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
	registry              *Registry
	config                ConfigSource
	fallback              billing.TaxCalculator
	endpoints             map[string]string
	transport             http.RoundTripper
	loopbackTransport     http.RoundTripper
	policy                httpx.Policy
	loopbackPolicy        httpx.Policy
	allowInsecureLoopback bool
	log                   *slog.Logger

	mu    sync.RWMutex
	cache map[cacheKey]cachedCalculator
}

// NewRouter constructs a MerchantTaxRouter with a single shared HTTP transport
// (when opts.Transport is nil) so FileSource lookups and Vault credential
// rotations never allocate or leak transports.
func NewRouter(opts RouterOptions) *MerchantTaxRouter {
	reg := opts.Registry
	if reg == nil {
		reg = DefaultRegistry()
	}
	transport := opts.Transport
	if transport == nil {
		transport = taxhttp.NewTransport(opts.Policy, taxhttp.DefaultTimeout)
	}
	var endpoints map[string]string
	for kind, raw := range opts.Endpoints {
		k := Normalize(kind)
		v := strings.TrimSpace(raw)
		if k == "" || v == "" {
			continue
		}
		if endpoints == nil {
			endpoints = make(map[string]string, len(opts.Endpoints))
		}
		endpoints[k] = v
	}
	var loopbackPolicy httpx.Policy
	var loopbackTransport http.RoundTripper
	if len(endpoints) > 0 {
		baseAllow := opts.Policy.Allow
		loopbackPolicy = httpx.Policy{
			Allow: func(ip net.IP) bool {
				if ip != nil && ip.IsLoopback() {
					return true
				}
				return baseAllow != nil && baseAllow(ip)
			},
		}
		if opts.Transport == nil {
			loopbackTransport = taxhttp.NewTransport(loopbackPolicy, taxhttp.DefaultTimeout)
		}
	}
	return &MerchantTaxRouter{
		registry:              reg,
		config:                opts.Config,
		fallback:              opts.Fallback,
		endpoints:             endpoints,
		transport:             transport,
		loopbackTransport:     loopbackTransport,
		policy:                opts.Policy,
		loopbackPolicy:        loopbackPolicy,
		allowInsecureLoopback: opts.AllowInsecureLoopback,
		log:                   opts.Log,
		cache:                 map[cacheKey]cachedCalculator{},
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
	calc, key, err := r.resolveActive(ctx, req.MerchantID)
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
	calc, err := r.resolveForKey(ctx, req.MerchantID, req.ProviderKey)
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
	calc, err := r.resolveForKey(ctx, req.MerchantID, req.ProviderKey)
	if err != nil {
		return billing.TaxReversalResult{}, err
	}
	return calc.Reverse(ctx, req)
}

func (r *MerchantTaxRouter) resolveActive(ctx context.Context, mid billing.MerchantID) (billing.TaxCalculator, string, error) {
	docs, err := r.loadDocs(ctx, mid)
	if err != nil {
		return nil, "", err
	}
	var activeKey string
	var activeDoc ProviderDoc
	for _, key := range slices.Sorted(maps.Keys(docs)) {
		doc := docs[key]
		if doc.Archived || !doc.Active {
			continue
		}
		if activeKey != "" {
			return nil, "", fmt.Errorf("taxproviders: multiple active tax providers configured (%s, %s)", activeKey, key)
		}
		activeKey = key
		activeDoc = doc
		activeDoc.Key = key
	}
	if activeKey != "" {
		calc, err := r.calculatorFor(mid, activeDoc)
		if err != nil {
			return nil, "", err
		}
		return calc, activeKey, nil
	}
	if r.fallback != nil {
		return r.fallback, "", nil
	}
	return nil, "", errors.New("taxproviders: no active external tax provider configured for merchant")
}

func (r *MerchantTaxRouter) resolveForKey(ctx context.Context, mid billing.MerchantID, providerKey string) (billing.TaxCalculator, error) {
	key := strings.ToLower(strings.TrimSpace(providerKey))
	docs, err := r.loadDocs(ctx, mid)
	if err != nil {
		return nil, err
	}
	if key != "" {
		if doc, ok := docs[key]; ok {
			doc.Key = key
			return r.calculatorFor(mid, doc)
		}
		// Pre-Vault invoices calculated by an embedded host Deps.TaxCalculator
		// may carry a host-stamped ProviderKey even after the merchant later
		// adds Vault tax_providers; route to r.fallback when present.
		if r.fallback != nil {
			return r.fallback, nil
		}
		return nil, fmt.Errorf("taxproviders: tax provider %q is not configured for merchant", key)
	}
	// Empty ProviderKey: invoice was created via embedded Deps.TaxCalculator or
	// prior to provider_key stamping. Prefer embedded fallback if supplied, else
	// active per-merchant provider.
	if r.fallback != nil {
		return r.fallback, nil
	}
	calc, _, err := r.resolveActive(ctx, mid)
	return calc, err
}

func (r *MerchantTaxRouter) loadDocs(ctx context.Context, mid billing.MerchantID) (map[string]ProviderDoc, error) {
	if r.config == nil || mid.IsZero() {
		return nil, nil
	}
	docs, err := r.config(ctx, mid)
	if err != nil {
		return nil, err
	}
	r.pruneStaleCache(mid, docs)
	return docs, nil
}

func (r *MerchantTaxRouter) pruneStaleCache(mid billing.MerchantID, docs map[string]ProviderDoc) {
	r.mu.RLock()
	var stale []cacheKey
	for ck := range r.cache {
		if ck.merchant != mid {
			continue
		}
		if _, ok := docs[ck.key]; !ok {
			stale = append(stale, ck)
		}
	}
	r.mu.RUnlock()
	if len(stale) == 0 {
		return
	}
	r.mu.Lock()
	for _, ck := range stale {
		if _, ok := docs[ck.key]; !ok {
			delete(r.cache, ck)
		}
	}
	r.mu.Unlock()
}

func (r *MerchantTaxRouter) calculatorFor(mid billing.MerchantID, doc ProviderDoc) (billing.TaxCalculator, error) {
	kind := Normalize(doc.Kind)
	override := r.endpoints[kind]
	if override != "" {
		env := Normalize(doc.Environment)
		if env != "test" && env != "sandbox" {
			if env == "" {
				env = "live"
			}
			return nil, fmt.Errorf("taxproviders: refusing loopback endpoint override for %s %s tax provider %q (only test or sandbox environments may use loopback overrides)", env, kind, doc.Key)
		}
		if err := validateLoopbackOverrideURL(override); err != nil {
			return nil, fmt.Errorf("taxproviders: invalid loopback endpoint override for %s: %w", kind, err)
		}
	}
	ck := cacheKey{merchant: mid, key: doc.Key}
	// Only reuse cached calculators for Vault-versioned documents (Revision > 0);
	// file-based documents have Revision 0 and are cheap to build.
	if doc.Revision > 0 {
		r.mu.RLock()
		hit, ok := r.cache[ck]
		r.mu.RUnlock()
		if ok && hit.revision == doc.Revision && hit.kind == doc.Kind && hit.environment == doc.Environment {
			return hit.calc, nil
		}
	}
	creds := Credentials{
		Key:                   doc.Key,
		Kind:                  doc.Kind,
		Environment:           doc.Environment,
		Settings:              maps.Clone(doc.Settings),
		Secrets:               maps.Clone(doc.Secrets),
		Transport:             r.transport,
		Policy:                r.policy,
		AllowInsecureLoopback: r.allowInsecureLoopback,
	}
	if override != "" {
		creds.EndpointOverride = override
		creds.AllowInsecureLoopback = true
		creds.Policy = r.loopbackPolicy
		if r.loopbackTransport != nil {
			creds.Transport = r.loopbackTransport
		}
	}
	calc, err := r.registry.Build(creds)
	if err != nil {
		return nil, err
	}
	if doc.Revision > 0 {
		r.mu.Lock()
		r.cache[ck] = cachedCalculator{revision: doc.Revision, kind: doc.Kind, environment: doc.Environment, calc: calc}
		r.mu.Unlock()
	}
	return calc, nil
}

// validateLoopbackOverrideURL requires an absolute http(s) URL without
// userinfo, query, or fragment whose host is a literal loopback IP address.
func validateLoopbackOverrideURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !u.IsAbs() || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("%q is not an absolute http(s) URL", raw)
	}
	if u.User != nil {
		return fmt.Errorf("%q carries userinfo", raw)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("%q carries query parameters or fragment", raw)
	}
	ip := net.ParseIP(u.Hostname())
	if ip == nil {
		return fmt.Errorf("host %q must be a loopback IP literal, not a hostname", u.Hostname())
	}
	if !ip.IsLoopback() {
		return fmt.Errorf("host %q is not a loopback address", u.Hostname())
	}
	return nil
}
