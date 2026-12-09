package providerkit

import (
	"cmp"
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
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/shared/exthttp"
	"github.com/open-rails/openrails/internal/shared/httpx"
)

// ProviderDocument holds the flat fields common to an external provider
// document (tax or shipping) as stored in Vault KV v2 or a merchant file.
type ProviderDocument struct {
	Kind        string
	Environment string
	Active      bool
	Archived    bool
	Settings    map[string]any
	Secrets     map[string]string
}

// Fields renders d as a flat document field map.
func (d ProviderDocument) Fields() map[string]any {
	out := map[string]any{"kind": d.Kind}
	maps.Copy(out, d.Settings)
	if d.Environment != "" {
		out["environment"] = d.Environment
	}
	if d.Active {
		out["active"] = true
	}
	if d.Archived {
		out["archived"] = true
	}
	if len(d.Secrets) > 0 {
		out["secrets"] = d.Secrets
	}
	return out
}

// ToDoc attaches the document key and Vault revision to d, cloning its maps so
// callers cannot mutate cached document state.
func (d ProviderDocument) ToDoc(key string, revision int64) ProviderDoc {
	return ProviderDoc{
		Key:         key,
		Kind:        d.Kind,
		Environment: d.Environment,
		Settings:    maps.Clone(d.Settings),
		Secrets:     maps.Clone(d.Secrets),
		Active:      d.Active,
		Archived:    d.Archived,
		Revision:    revision,
	}
}

// ProviderDoc is one merchant's external provider document as loaded from
// Vault KV v2 or a merchant configuration file.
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

// Document strips the key and revision metadata from d.
func (d ProviderDoc) Document() ProviderDocument {
	return ProviderDocument{
		Kind:        d.Kind,
		Environment: d.Environment,
		Active:      d.Active,
		Archived:    d.Archived,
		Settings:    d.Settings,
		Secrets:     d.Secrets,
	}
}

// ConfigSource loads all declared provider documents of one domain for a merchant.
type ConfigSource func(ctx context.Context, id billing.MerchantID) (map[string]ProviderDoc, error)

// RouterOptions configures a generic per-merchant provider Router.
type RouterOptions[T any] struct {
	PkgName               string
	Domain                string
	Config                ConfigSource
	Build                 func(ctx context.Context, params BuildParams) (T, error)
	Fallback              T
	NoProviderErr         error
	DefaultTimeout        time.Duration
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

type cachedClient[T any] struct {
	revision    int64
	kind        string
	environment string
	client      T
}

// Router resolves, caches, and constructs per-merchant external provider
// clients over a single shared HTTP transport with loopback override guards.
type Router[T any] struct {
	pkgName               string
	domain                string
	config                ConfigSource
	build                 func(ctx context.Context, params BuildParams) (T, error)
	fallback              T
	hasFallback           bool
	noProviderErr         error
	endpoints             map[string]string
	transport             http.RoundTripper
	loopbackTransport     http.RoundTripper
	policy                httpx.Policy
	loopbackPolicy        httpx.Policy
	allowInsecureLoopback bool
	log                   *slog.Logger

	mu    sync.RWMutex
	cache map[cacheKey]cachedClient[T]
}

// NewRouter constructs a Router with a single shared HTTP transport (when
// opts.Transport is nil) so FileSource lookups and Vault credential rotations
// never allocate or leak transports.
func NewRouter[T any](opts RouterOptions[T]) *Router[T] {
	timeout := opts.DefaultTimeout
	if timeout <= 0 {
		timeout = exthttp.DefaultTimeout
	}
	transport := opts.Transport
	if transport == nil {
		transport = exthttp.NewTransport(opts.Policy, timeout)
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
			loopbackTransport = exthttp.NewTransport(loopbackPolicy, timeout)
		}
	}
	noProviderErr := opts.NoProviderErr
	if noProviderErr == nil {
		noProviderErr = errors.New(opts.PkgName + ": no active external " + opts.Domain + " configured for merchant")
	}
	return &Router[T]{
		pkgName:               opts.PkgName,
		domain:                opts.Domain,
		config:                opts.Config,
		build:                 opts.Build,
		fallback:              opts.Fallback,
		hasFallback:           any(opts.Fallback) != nil,
		noProviderErr:         noProviderErr,
		endpoints:             endpoints,
		transport:             transport,
		loopbackTransport:     loopbackTransport,
		policy:                opts.Policy,
		loopbackPolicy:        loopbackPolicy,
		allowInsecureLoopback: opts.AllowInsecureLoopback,
		log:                   opts.Log,
		cache:                 map[cacheKey]cachedClient[T]{},
	}
}

// Transport returns the shared HTTP RoundTripper used by r.
func (r *Router[T]) Transport() http.RoundTripper {
	if r == nil {
		return nil
	}
	return r.transport
}

// CacheLen returns the number of cached versioned provider clients currently held.
func (r *Router[T]) CacheLen() int {
	if r == nil {
		return 0
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.cache)
}

// ResolveActive resolves the merchant's single active non-archived provider
// document, returning its client and document key, or the configured Fallback
// with an empty key when no active provider is declared.
func (r *Router[T]) ResolveActive(ctx context.Context, mid billing.MerchantID) (T, string, error) {
	var zero T
	docs, err := r.loadDocs(ctx, mid)
	if err != nil {
		return zero, "", err
	}
	return r.resolveActiveFromDocs(ctx, mid, docs)
}

func (r *Router[T]) resolveActiveFromDocs(ctx context.Context, mid billing.MerchantID, docs map[string]ProviderDoc) (T, string, error) {
	var zero T
	var activeKey string
	var activeDoc ProviderDoc
	for _, key := range slices.Sorted(maps.Keys(docs)) {
		doc := docs[key]
		if doc.Archived || !doc.Active {
			continue
		}
		if activeKey != "" {
			return zero, "", fmt.Errorf("%s: multiple active %ss configured (%s, %s)", r.pkgName, r.domain, activeKey, key)
		}
		activeKey = key
		activeDoc = doc
		activeDoc.Key = key
	}
	if activeKey != "" {
		client, err := r.clientFor(ctx, mid, activeDoc)
		if err != nil {
			return zero, "", err
		}
		return client, activeKey, nil
	}
	if r.hasFallback {
		return r.fallback, "", nil
	}
	return zero, "", r.noProviderErr
}

// ResolveForKey resolves the exact provider key recorded on an existing object
// (including archived keys), falling back to the embedded fallback when present.
func (r *Router[T]) ResolveForKey(ctx context.Context, mid billing.MerchantID, providerKey string) (T, error) {
	var zero T
	key := Normalize(providerKey)
	docs, err := r.loadDocs(ctx, mid)
	if err != nil {
		return zero, err
	}
	if key != "" {
		if doc, ok := docs[key]; ok {
			doc.Key = key
			return r.clientFor(ctx, mid, doc)
		}
		if r.hasFallback {
			return r.fallback, nil
		}
		return zero, fmt.Errorf("%s: %s %q is not configured for merchant", r.pkgName, r.domain, key)
	}
	if r.hasFallback {
		return r.fallback, nil
	}
	client, _, err := r.resolveActiveFromDocs(ctx, mid, docs)
	return client, err
}

func (r *Router[T]) loadDocs(ctx context.Context, mid billing.MerchantID) (map[string]ProviderDoc, error) {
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

func (r *Router[T]) pruneStaleCache(mid billing.MerchantID, docs map[string]ProviderDoc) {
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

func (r *Router[T]) clientFor(ctx context.Context, mid billing.MerchantID, doc ProviderDoc) (T, error) {
	var zero T
	kind := Normalize(doc.Kind)
	override := r.endpoints[kind]
	if override != "" {
		env := cmp.Or(Normalize(doc.Environment), "live")
		if env != "test" && env != "sandbox" {
			return zero, fmt.Errorf("%s: refusing loopback endpoint override for %s %s %s %q (only test or sandbox environments may use loopback overrides)", r.pkgName, env, kind, r.domain, doc.Key)
		}
		if err := validateLoopbackOverrideURL(override); err != nil {
			return zero, fmt.Errorf("%s: invalid loopback endpoint override for %s: %w", r.pkgName, kind, err)
		}
	}
	ck := cacheKey{merchant: mid, key: doc.Key}
	// Only reuse cached clients for Vault-versioned documents (Revision > 0);
	// file-based documents have Revision 0 and are cheap to build.
	if doc.Revision > 0 {
		r.mu.RLock()
		hit, ok := r.cache[ck]
		r.mu.RUnlock()
		if ok && hit.revision == doc.Revision && hit.kind == doc.Kind && hit.environment == doc.Environment {
			return hit.client, nil
		}
	}
	params := BuildParams{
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
		params.EndpointOverride = override
		params.AllowInsecureLoopback = true
		params.Policy = r.loopbackPolicy
		if r.loopbackTransport != nil {
			params.Transport = r.loopbackTransport
		}
	}
	client, err := r.build(ctx, params)
	if err != nil {
		return zero, err
	}
	if doc.Revision > 0 {
		r.mu.Lock()
		r.cache[ck] = cachedClient[T]{revision: doc.Revision, kind: doc.Kind, environment: doc.Environment, client: client}
		r.mu.Unlock()
	}
	return client, nil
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
