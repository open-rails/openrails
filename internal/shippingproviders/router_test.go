package shippingproviders

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
)

type stubDriver struct {
	kind   string
	builds atomic.Int32
	onNew  func(ctx context.Context, opts BuildOptions) (billing.ShippingCalculator, error)
}

func (d *stubDriver) Descriptor() Descriptor {
	return Descriptor{
		Kind:         d.kind,
		DisplayName:  "Stub Shipping Driver",
		Environments: []string{"live", "test", "sandbox"},
		Settings: []SettingKey{
			{Name: "carrier_filter", Kind: ValueString, Required: false},
			{Name: "timeout_seconds", Kind: ValueInt, Required: false},
		},
		Secrets: []SecretKey{{Name: "api_key", Required: true, MerchantWritable: true}},
	}
}

func (d *stubDriver) New(ctx context.Context, opts BuildOptions) (billing.ShippingCalculator, error) {
	d.builds.Add(1)
	return d.onNew(ctx, opts)
}

type stubCalc struct {
	label string
}

func (c stubCalc) Quote(_ context.Context, _ billing.ShippingQuoteRequest) (billing.ShippingQuoteResult, error) {
	return billing.ShippingQuoteResult{
		QuoteID: "quote:" + c.label,
		Options: []billing.ShippingQuotedOption{
			{OptionID: "opt_1", Code: "standard", DisplayName: "Standard", Amount: "7.50"},
		},
	}, nil
}

func TestRegistryLookupListAndValidation(t *testing.T) {
	drvA := &stubDriver{kind: "alpha_ship_test", onNew: func(_ context.Context, _ BuildOptions) (billing.ShippingCalculator, error) {
		return stubCalc{label: "a"}, nil
	}}
	drvB := &stubDriver{kind: "beta_ship_test", onNew: func(_ context.Context, _ BuildOptions) (billing.ShippingCalculator, error) {
		return stubCalc{label: "b"}, nil
	}}
	reg := NewRegistry(drvB, drvA)

	listed := reg.List()
	require.Len(t, listed, 2)
	require.Equal(t, "alpha_ship_test", listed[0].Kind)
	require.Equal(t, "beta_ship_test", listed[1].Kind)

	got, ok := reg.Lookup("ALPHA_SHIP_TEST")
	require.True(t, ok)
	require.Equal(t, drvA, got)

	_, ok = reg.Lookup("nonexistent_ship_kind")
	require.False(t, ok)

	_, err := reg.Build(context.Background(), BuildOptions{Kind: "nonexistent_ship_kind"})
	require.Error(t, err)

	// ValidateEntry checks settings, environment, archived/active, and required secrets.
	require.NoError(t, ValidateEntry(Entry{
		Key:         "primary",
		Kind:        "alpha_ship_test",
		Environment: "live",
		Settings:    map[string]any{"carrier_filter": "USPS", "timeout_seconds": 5},
		SecretKeys:  []string{"api_key"},
		Active:      true,
	}))
	require.Error(t, ValidateEntry(Entry{
		Key:         "primary",
		Kind:        "alpha_ship_test",
		Environment: "live",
		SecretKeys:  []string{"api_key"},
		Active:      true,
		Archived:    true,
	}))
	require.Error(t, ValidateEntry(Entry{
		Key:         "primary",
		Kind:        "alpha_ship_test",
		Environment: "live",
		Settings:    map[string]any{"unknown_setting": "x"},
		SecretKeys:  []string{"api_key"},
	}))
	require.Error(t, ValidateEntry(Entry{
		Key:         "primary",
		Kind:        "alpha_ship_test",
		Environment: "live",
		SecretKeys:  nil, // missing required api_key
	}))
	require.Error(t, ValidateEntry(Entry{
		Key:         "primary",
		Kind:        "alpha_ship_test",
		Environment: "live",
		SecretKeys:  []string{"api_key", "bogus_secret"},
	}))
}

func TestMerchantShippingRouterActiveCachingRotationPruningAndFallback(t *testing.T) {
	mid := billing.MerchantID(uuid.New())
	var mu sync.RWMutex
	docs := map[string]ProviderDoc{
		"old-key": {
			Key:         "old-key",
			Kind:        "stub_ship_router_test",
			Environment: "live",
			Secrets:     map[string]string{"api_key": "old-secret"},
			Active:      false,
			Archived:    true,
			Revision:    1,
		},
		"new-key": {
			Key:         "new-key",
			Kind:        "stub_ship_router_test",
			Environment: "live",
			Secrets:     map[string]string{"api_key": "new-secret-v1"},
			Active:      true,
			Archived:    false,
			Revision:    2,
		},
	}

	var seenTransports []http.RoundTripper
	drv := &stubDriver{
		kind: "stub_ship_router_test",
		onNew: func(_ context.Context, opts BuildOptions) (billing.ShippingCalculator, error) {
			seenTransports = append(seenTransports, opts.Transport)
			return stubCalc{label: opts.Key + ":" + opts.Secrets["api_key"]}, nil
		},
	}
	reg := NewRegistry(drv)
	fallback := stubCalc{label: "embedded"}

	router := NewRouter(RouterOptions{
		Registry: reg,
		Fallback: fallback,
		Config: func(_ context.Context, id billing.MerchantID) (map[string]ProviderDoc, error) {
			if id != mid {
				return nil, nil
			}
			mu.RLock()
			defer mu.RUnlock()
			out := make(map[string]ProviderDoc, len(docs))
			for k, v := range docs {
				out[k] = v
			}
			return out, nil
		},
	})

	// 1. Routes to active non-archived provider and skips archived key.
	res, err := router.Quote(context.Background(), billing.ShippingQuoteRequest{MerchantID: mid})
	require.NoError(t, err)
	require.Equal(t, "quote:new-key:new-secret-v1", res.QuoteID)
	require.Equal(t, int32(1), drv.builds.Load())

	// 2. Cached on same revision.
	res, err = router.Quote(context.Background(), billing.ShippingQuoteRequest{MerchantID: mid})
	require.NoError(t, err)
	require.Equal(t, "quote:new-key:new-secret-v1", res.QuoteID)
	require.Equal(t, int32(1), drv.builds.Load())

	// 3. Revision bump invalidates cache, picks up rotated credentials, and reuses the single shared transport.
	sharedTransport := router.transport
	require.NotNil(t, sharedTransport)

	mu.Lock()
	d := docs["new-key"]
	d.Secrets = map[string]string{"api_key": "new-secret-v2"}
	d.Revision = 3
	docs["new-key"] = d
	mu.Unlock()

	res, err = router.Quote(context.Background(), billing.ShippingQuoteRequest{MerchantID: mid})
	require.NoError(t, err)
	require.Equal(t, "quote:new-key:new-secret-v2", res.QuoteID)
	require.Equal(t, int32(2), drv.builds.Load())
	require.Len(t, seenTransports, 2)
	require.Same(t, sharedTransport, seenTransports[0])
	require.Same(t, sharedTransport, seenTransports[1])

	// 4. Deleting Vault key prunes cache and falls back cleanly to embedded Fallback.
	mu.Lock()
	delete(docs, "new-key")
	mu.Unlock()

	res, err = router.Quote(context.Background(), billing.ShippingQuoteRequest{MerchantID: mid})
	require.NoError(t, err)
	require.Equal(t, "quote:embedded", res.QuoteID)
	router.mu.RLock()
	require.Empty(t, router.cache, "deleted Vault key must be pruned from router cache")
	router.mu.RUnlock()

	// 5. Merchant without Vault providers falls back to embedded Fallback.
	otherMid := billing.MerchantID(uuid.New())
	res, err = router.Quote(context.Background(), billing.ShippingQuoteRequest{MerchantID: otherMid})
	require.NoError(t, err)
	require.Equal(t, "quote:embedded", res.QuoteID)

	// 6. Router with NO active Vault provider AND NO Fallback returns ErrNoProvider
	// so internal/modules/shipping falls through cleanly to ShippingSettings.Webhook.
	noFallbackRouter := NewRouter(RouterOptions{
		Registry: reg,
		Config: func(_ context.Context, _ billing.MerchantID) (map[string]ProviderDoc, error) {
			return nil, nil
		},
	})
	_, err = noFallbackRouter.Quote(context.Background(), billing.ShippingQuoteRequest{MerchantID: otherMid})
	require.Error(t, err)
	require.True(t, errors.Is(err, ErrNoProvider), "expected ErrNoProvider, got %v", err)

	// Nil router also returns ErrNoProvider.
	var nilRouter *MerchantShippingRouter
	_, err = nilRouter.Quote(context.Background(), billing.ShippingQuoteRequest{MerchantID: otherMid})
	require.ErrorIs(t, err, ErrNoProvider)
}

func TestMerchantShippingRouterMultipleActiveRefusedAndLoopbackOverrideGuard(t *testing.T) {
	mid := billing.MerchantID(uuid.New())
	drv := &stubDriver{
		kind: "stub_ship_guard_test",
		onNew: func(_ context.Context, opts BuildOptions) (billing.ShippingCalculator, error) {
			return stubCalc{label: opts.EndpointOverride}, nil
		},
	}
	reg := NewRegistry(drv)

	// Multiple active providers -> explicit error (NOT ErrNoProvider, so webhook cannot silently mask misconfiguration).
	multiRouter := NewRouter(RouterOptions{
		Registry: reg,
		Config: func(_ context.Context, _ billing.MerchantID) (map[string]ProviderDoc, error) {
			return map[string]ProviderDoc{
				"a": {Key: "a", Kind: "stub_ship_guard_test", Environment: "live", Active: true, Revision: 1},
				"b": {Key: "b", Kind: "stub_ship_guard_test", Environment: "live", Active: true, Revision: 1},
			}, nil
		},
	})
	_, err := multiRouter.Quote(context.Background(), billing.ShippingQuoteRequest{MerchantID: mid})
	require.Error(t, err)
	require.False(t, errors.Is(err, ErrNoProvider))
	require.Contains(t, err.Error(), "multiple active")

	// Loopback endpoint override refused for live environment.
	liveOverrideRouter := NewRouter(RouterOptions{
		Registry:  reg,
		Endpoints: map[string]string{"stub_ship_guard_test": "http://127.0.0.1:18080"},
		Config: func(_ context.Context, _ billing.MerchantID) (map[string]ProviderDoc, error) {
			return map[string]ProviderDoc{
				"live-key": {Key: "live-key", Kind: "stub_ship_guard_test", Environment: "live", Active: true, Revision: 1},
			}, nil
		},
	})
	_, err = liveOverrideRouter.Quote(context.Background(), billing.ShippingQuoteRequest{MerchantID: mid})
	require.Error(t, err)
	require.Contains(t, err.Error(), "refusing loopback endpoint override")

	// Loopback endpoint override allowed for test/sandbox with literal loopback IP.
	testOverrideRouter := NewRouter(RouterOptions{
		Registry:  reg,
		Endpoints: map[string]string{"stub_ship_guard_test": "http://127.0.0.1:18080"},
		Config: func(_ context.Context, _ billing.MerchantID) (map[string]ProviderDoc, error) {
			return map[string]ProviderDoc{
				"test-key": {Key: "test-key", Kind: "stub_ship_guard_test", Environment: "test", Active: true, Revision: 1},
			}, nil
		},
	})
	res, err := testOverrideRouter.Quote(context.Background(), billing.ShippingQuoteRequest{MerchantID: mid})
	require.NoError(t, err)
	require.Equal(t, "quote:http://127.0.0.1:18080", res.QuoteID)

	// Non-loopback endpoint override refused even for test environment.
	badOverrideRouter := NewRouter(RouterOptions{
		Registry:  reg,
		Endpoints: map[string]string{"stub_ship_guard_test": "https://evil.example.com"},
		Config: func(_ context.Context, _ billing.MerchantID) (map[string]ProviderDoc, error) {
			return map[string]ProviderDoc{
				"test-key": {Key: "test-key", Kind: "stub_ship_guard_test", Environment: "test", Active: true, Revision: 1},
			}, nil
		},
	})
	_, err = badOverrideRouter.Quote(context.Background(), billing.ShippingQuoteRequest{MerchantID: mid})
	require.Error(t, err)
	require.Contains(t, err.Error(), "loopback IP literal")
}
