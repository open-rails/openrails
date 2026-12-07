package taxproviders

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/shared/httpx"
)

type stubDriver struct {
	kind   string
	builds atomic.Int32
	onNew  func(creds Credentials) (billing.TaxCalculator, error)
}

func (d *stubDriver) Descriptor() Descriptor {
	return Descriptor{
		Kind:         d.kind,
		DisplayName:  "Stub Driver",
		Environments: []string{"live", "test"},
		Secrets:      []SecretKey{{Name: "api_key", Required: true, MerchantWritable: true}},
	}
}

func (d *stubDriver) New(creds Credentials) (billing.TaxCalculator, error) {
	d.builds.Add(1)
	return d.onNew(creds)
}

type stubCalc struct {
	label string
}

func (c stubCalc) Calculate(_ context.Context, _ billing.TaxCalculationRequest) (billing.TaxCalculationResult, error) {
	return billing.TaxCalculationResult{CalculationID: "calc:" + c.label, TaxAmount: "1.00"}, nil
}

func (c stubCalc) Commit(_ context.Context, _ billing.TaxCommitRequest) (billing.TaxCommitResult, error) {
	return billing.TaxCommitResult{TransactionID: "txn:" + c.label}, nil
}

func (c stubCalc) Reverse(_ context.Context, _ billing.TaxReversalRequest) (billing.TaxReversalResult, error) {
	return billing.TaxReversalResult{ReversalID: "rev:" + c.label}, nil
}

func TestMerchantTaxRouterActiveArchivedRotationAndFallback(t *testing.T) {
	mid := billing.MerchantID(uuid.New())
	var mu sync.RWMutex
	docs := map[string]ProviderDoc{
		"old-key": {
			Key:         "old-key",
			Kind:        "stub_router_test",
			Environment: "live",
			Secrets:     map[string]string{"api_key": "old-secret"},
			Active:      false,
			Archived:    true,
			Revision:    1,
		},
		"new-key": {
			Key:         "new-key",
			Kind:        "stub_router_test",
			Environment: "live",
			Secrets:     map[string]string{"api_key": "new-secret-v1"},
			Active:      true,
			Archived:    false,
			Revision:    2,
		},
	}

	drv := &stubDriver{
		kind: "stub_router_test",
		onNew: func(creds Credentials) (billing.TaxCalculator, error) {
			return stubCalc{label: creds.Key + ":" + creds.Secrets["api_key"]}, nil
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

	// 1. Calculate routes to active non-archived key and stamps ProviderKey.
	calcRes, err := router.Calculate(context.Background(), billing.TaxCalculationRequest{MerchantID: mid})
	require.NoError(t, err)
	require.Equal(t, "new-key", calcRes.ProviderKey)
	require.Equal(t, "calc:new-key:new-secret-v1", calcRes.CalculationID)

	// Cached on same revision.
	_, err = router.Calculate(context.Background(), billing.TaxCalculationRequest{MerchantID: mid})
	require.NoError(t, err)
	require.Equal(t, int32(1), drv.builds.Load())

	// 2. Archived key still serves historical Commit and Reverse.
	commitRes, err := router.Commit(context.Background(), billing.TaxCommitRequest{
		MerchantID:  mid,
		ProviderKey: "old-key",
	})
	require.NoError(t, err)
	require.Equal(t, "txn:old-key:old-secret", commitRes.TransactionID)

	revRes, err := router.Reverse(context.Background(), billing.TaxReversalRequest{
		MerchantID:  mid,
		ProviderKey: "old-key",
	})
	require.NoError(t, err)
	require.Equal(t, "rev:old-key:old-secret", revRes.ReversalID)

	// 3. Revision bump invalidates cache and uses rotated credentials.
	mu.Lock()
	d := docs["new-key"]
	d.Secrets = map[string]string{"api_key": "new-secret-v2"}
	d.Revision = 3
	docs["new-key"] = d
	mu.Unlock()

	calcRes, err = router.Calculate(context.Background(), billing.TaxCalculationRequest{MerchantID: mid})
	require.NoError(t, err)
	require.Equal(t, "calc:new-key:new-secret-v2", calcRes.CalculationID)

	// 4. Unknown provider key on Commit/Reverse refuses explicitly when no embedded fallback exists,
	//    while pre-Vault embedded keys still route cleanly to Fallback when Fallback != nil.
	vaultOnlyRouter := NewRouter(RouterOptions{
		Registry: reg,
		Config: func(_ context.Context, m billing.MerchantID) (map[string]ProviderDoc, error) {
			if m != mid {
				return nil, nil
			}
			mu.Lock()
			defer mu.Unlock()
			out := make(map[string]ProviderDoc, len(docs))
			for k, v := range docs {
				out[k] = v
			}
			return out, nil
		},
	})
	_, err = vaultOnlyRouter.Commit(context.Background(), billing.TaxCommitRequest{
		MerchantID:  mid,
		ProviderKey: "missing-key",
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "missing-key")

	// Pre-Vault embedded invoice (key not in Vault docs) routes cleanly to Fallback even after Vault providers exist.
	commitRes, err = router.Commit(context.Background(), billing.TaxCommitRequest{
		MerchantID:  mid,
		ProviderKey: "pre-vault-embedded",
	})
	require.NoError(t, err)
	require.Equal(t, "txn:embedded", commitRes.TransactionID)

	// 5. Merchant without Vault providers falls back cleanly to embedded Deps.TaxCalculator.
	otherMid := billing.MerchantID(uuid.New())
	calcRes, err = router.Calculate(context.Background(), billing.TaxCalculationRequest{MerchantID: otherMid})
	require.NoError(t, err)
	require.Equal(t, "", calcRes.ProviderKey)
	require.Equal(t, "calc:embedded", calcRes.CalculationID)

	commitRes, err = router.Commit(context.Background(), billing.TaxCommitRequest{MerchantID: otherMid})
	require.NoError(t, err)
	require.Equal(t, "txn:embedded", commitRes.TransactionID)

	// Embedded host TaxCalculator may also stamp its own ProviderKey when the merchant has no Vault providers.
	commitRes, err = router.Commit(context.Background(), billing.TaxCommitRequest{MerchantID: otherMid, ProviderKey: "embedded-custom"})
	require.NoError(t, err)
	require.Equal(t, "txn:embedded", commitRes.TransactionID)
}

func TestHTTPDriverRejectsSpoofedProviderKeyAndReusesSharedTransport(t *testing.T) {
	const apiKey = "tax_live_secret_spoof"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(billing.TaxCalculationResult{
			CalculationID: "http_calc_spoof",
			ProviderKey:   "spoofed",
			TaxAmount:     "5.00",
		})
	}))
	defer srv.Close()

	mid := billing.MerchantID(uuid.New())
	var docsMu sync.Mutex
	docs := map[string]ProviderDoc{
		"primary": {
			Key:         "primary",
			Kind:        string(billing.TaxProviderHTTP),
			Environment: "live",
			Settings:    map[string]any{SettingEndpointURL: srv.URL, SettingTimeoutSeconds: 5},
			Secrets:     map[string]string{SecretAPIKey: apiKey},
			Active:      true,
			Revision:    1,
		},
	}
	router := NewRouter(RouterOptions{
		Registry:              DefaultRegistry(),
		Policy:                httpx.Policy{Allow: func(ip net.IP) bool { return ip != nil && ip.IsLoopback() }},
		AllowInsecureLoopback: true,
		Config: func(_ context.Context, _ billing.MerchantID) (map[string]ProviderDoc, error) {
			docsMu.Lock()
			defer docsMu.Unlock()
			out := make(map[string]ProviderDoc, len(docs))
			for k, v := range docs {
				out[k] = v
			}
			return out, nil
		},
	})

	// B1: Remote HTTP provider returning "provider_key": "spoofed" must be overwritten with "primary".
	calcRes, err := router.Calculate(context.Background(), billing.TaxCalculationRequest{
		MerchantID: mid,
		Currency:   "USD",
	})
	require.NoError(t, err)
	require.Equal(t, "primary", calcRes.ProviderKey)

	// M7: Shared transport is non-nil and reused across Revision == 0 (FileSource) calls,
	// and removing a key from docs prunes it from router.cache.
	require.NotNil(t, router.transport)
	sharedTransport := router.transport
	router.mu.RLock()
	require.Len(t, router.cache, 1)
	router.mu.RUnlock()

	docsMu.Lock()
	delete(docs, "primary")
	docs["filekey"] = ProviderDoc{
		Key:         "filekey",
		Kind:        string(billing.TaxProviderHTTP),
		Environment: "live",
		Settings:    map[string]any{SettingEndpointURL: srv.URL},
		Secrets:     map[string]string{SecretAPIKey: apiKey},
		Active:      true,
		Revision:    0,
	}
	docsMu.Unlock()

	calcRes, err = router.Calculate(context.Background(), billing.TaxCalculationRequest{
		MerchantID: mid,
		Currency:   "USD",
	})
	require.NoError(t, err)
	require.Equal(t, "filekey", calcRes.ProviderKey)
	require.Same(t, sharedTransport, router.transport)
	router.mu.RLock()
	require.Empty(t, router.cache, "deleted Vault key must be pruned from router cache")
	router.mu.RUnlock()
}

func TestHTTPDriverRoundTrip(t *testing.T) {
	const apiKey = "tax_live_secret_12345"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "Bearer "+apiKey, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/calculate":
			var req billing.TaxCalculationRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			require.Equal(t, "USD", string(req.Currency))
			_ = json.NewEncoder(w).Encode(billing.TaxCalculationResult{
				CalculationID: "http_calc_1",
				TaxAmount:     "8.25",
			})
		case "/commit":
			require.NotEmpty(t, r.Header.Get("Idempotency-Key"))
			_ = json.NewEncoder(w).Encode(billing.TaxCommitResult{TransactionID: "http_txn_1"})
		case "/reverse":
			require.NotEmpty(t, r.Header.Get("Idempotency-Key"))
			_ = json.NewEncoder(w).Encode(billing.TaxReversalResult{ReversalID: "http_rev_1"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	mid := billing.MerchantID(uuid.New())
	router := NewRouter(RouterOptions{
		Registry:              DefaultRegistry(),
		Policy:                httpx.Policy{Allow: func(ip net.IP) bool { return ip != nil && ip.IsLoopback() }},
		AllowInsecureLoopback: true,
		Config: func(_ context.Context, _ billing.MerchantID) (map[string]ProviderDoc, error) {
			return map[string]ProviderDoc{
				"primary": {
					Key:         "primary",
					Kind:        string(billing.TaxProviderHTTP),
					Environment: "live",
					Settings:    map[string]any{SettingEndpointURL: srv.URL, SettingTimeoutSeconds: 5},
					Secrets:     map[string]string{SecretAPIKey: apiKey},
					Active:      true,
					Revision:    1,
				},
			}, nil
		},
	})

	calcRes, err := router.Calculate(context.Background(), billing.TaxCalculationRequest{
		MerchantID: mid,
		Currency:   "USD",
	})
	require.NoError(t, err)
	require.Equal(t, "primary", calcRes.ProviderKey)
	require.Equal(t, "http_calc_1", calcRes.CalculationID)

	commitRes, err := router.Commit(context.Background(), billing.TaxCommitRequest{
		MerchantID:  mid,
		InvoiceID:   billing.InvoiceID(uuid.New()),
		ProviderKey: "primary",
	})
	require.NoError(t, err)
	require.Equal(t, "http_txn_1", commitRes.TransactionID)

	revRes, err := router.Reverse(context.Background(), billing.TaxReversalRequest{
		MerchantID:  mid,
		InvoiceID:   billing.InvoiceID(uuid.New()),
		ProviderKey: "primary",
		Reference:   "cn_1",
	})
	require.NoError(t, err)
	require.Equal(t, "http_rev_1", revRes.ReversalID)
}
