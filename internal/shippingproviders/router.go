package shippingproviders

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
	"github.com/open-rails/openrails/internal/integrations/shipping/shiphttp"
	"github.com/open-rails/openrails/internal/shared/httpx"
)

// ErrNoProvider signals that a merchant has neither an active Vault/document
// shipping_providers entry nor an embedded host Fallback ShippingCalculator.
// internal/modules/shipping treats this sentinel as "no router provider
// configured" so ShippingSettings.Webhook (when configured) runs cleanly.
var ErrNoProvider = errors.New("shippingproviders: no active external shipping provider configured for merchant")

// ProviderDoc is one merchant's external shipping provider document as loaded
// from Vault KV v2 (<prefix>/merchants/<mid>/shipping_providers/<key>) or a
// merchant file.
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

// ConfigSource loads all declared shipping provider documents for a merchant.
type ConfigSource func(ctx context.Context, id billing.MerchantID) (map[string]ProviderDoc, error)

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

type cacheKey struct {
	merchant billing.MerchantID
	key      string
}

type cachedCalculator struct {
	revision    int64
	kind        string
	environment string
	calc        billing.ShippingCalculator
}

// MerchantShippingRouter implements billing.ShippingCalculator by routing each
// merchant's Quote calls to that merchant's active Vault-backed
// shipping_providers/<key> driver, falling back to an embedded host's
// Deps.ShippingCalculator when configured, or returning ErrNoProvider so
// internal/modules/shipping falls through cleanly to ShippingSettings.Webhook.
type MerchantShippingRouter struct {
	registry              *Registry
	config                ConfigSource
	fallback              billing.ShippingCalculator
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

// NewRouter constructs a MerchantShippingRouter with a single shared HTTP
// transport (when opts.Transport is nil) so FileSource lookups and Vault
// credential rotations never allocate or leak transports.
func NewRouter(opts RouterOptions) *MerchantShippingRouter {
	reg := opts.Registry
	if reg == nil {
		reg = DefaultRegistry()
	}
	transport := opts.Transport
	if transport == nil {
		transport = shiphttp.NewTransport(opts.Policy, shiphttp.DefaultTimeout)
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
			loopbackTransport = shiphttp.NewTransport(loopbackPolicy, shiphttp.DefaultTimeout)
		}
	}
	return &MerchantShippingRouter{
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
	calc, err := r.resolveActive(ctx, req.MerchantID)
	if err != nil {
		return billing.ShippingQuoteResult{}, err
	}
	return calc.Quote(ctx, req)
}

func (r *MerchantShippingRouter) resolveActive(ctx context.Context, mid billing.MerchantID) (billing.ShippingCalculator, error) {
	docs, err := r.loadDocs(ctx, mid)
	if err != nil {
		return nil, err
	}
	var activeKey string
	var activeDoc ProviderDoc
	for _, key := range slices.Sorted(maps.Keys(docs)) {
		doc := docs[key]
		if doc.Archived || !doc.Active {
			continue
		}
		if activeKey != "" {
			return nil, fmt.Errorf("shippingproviders: multiple active shipping providers configured (%s, %s)", activeKey, key)
		}
		activeKey = key
		activeDoc = doc
		activeDoc.Key = key
	}
	if activeKey != "" {
		return r.calculatorFor(ctx, mid, activeDoc)
	}
	if r.fallback != nil {
		return r.fallback, nil
	}
	return nil, ErrNoProvider
}

func (r *MerchantShippingRouter) loadDocs(ctx context.Context, mid billing.MerchantID) (map[string]ProviderDoc, error) {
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

func (r *MerchantShippingRouter) pruneStaleCache(mid billing.MerchantID, docs map[string]ProviderDoc) {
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

func (r *MerchantShippingRouter) calculatorFor(ctx context.Context, mid billing.MerchantID, doc ProviderDoc) (billing.ShippingCalculator, error) {
	kind := Normalize(doc.Kind)
	override := r.endpoints[kind]
	if override != "" {
		env := Normalize(doc.Environment)
		if env != "test" && env != "sandbox" {
			if env == "" {
				env = "live"
			}
			return nil, fmt.Errorf("shippingproviders: refusing loopback endpoint override for %s %s shipping provider %q (only test or sandbox environments may use loopback overrides)", env, kind, doc.Key)
		}
		if err := validateLoopbackOverrideURL(override); err != nil {
			return nil, fmt.Errorf("shippingproviders: invalid loopback endpoint override for %s: %w", kind, err)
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
	opts := BuildOptions{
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
		opts.EndpointOverride = override
		opts.AllowInsecureLoopback = true
		opts.Policy = r.loopbackPolicy
		if r.loopbackTransport != nil {
			opts.Transport = r.loopbackTransport
		}
	}
	calc, err := r.registry.Build(ctx, opts)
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
