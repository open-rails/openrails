package merchants

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/providerkit"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shippingproviders"
)

type fakeShippingProviderSource struct {
	merchantdocs.FileSource
	mu   sync.Mutex
	docs map[string]merchantdocs.Doc[merchantdocs.ShippingProvider]
}

func (f *fakeShippingProviderSource) Load(_ context.Context, _ billing.MerchantID) (merchantdocs.Set, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := merchantdocs.Set{
		HasMerchant:       true,
		Merchant:          merchantdocs.Doc[merchantdocs.Merchant]{Revision: 1},
		ShippingProviders: make(map[string]merchantdocs.Doc[merchantdocs.ShippingProvider], len(f.docs)),
	}
	for k, v := range f.docs {
		out.ShippingProviders[k] = v
	}
	return out, nil
}

func (f *fakeShippingProviderSource) Writable() bool { return true }

func (f *fakeShippingProviderSource) PutMerchant(context.Context, billing.MerchantID, merchantdocs.Merchant, int64) (merchantdocs.Doc[merchantdocs.Merchant], error) {
	return merchantdocs.Doc[merchantdocs.Merchant]{}, nil
}
func (f *fakeShippingProviderSource) PutPSP(context.Context, billing.MerchantID, string, merchantdocs.PSP, int64) (merchantdocs.Doc[merchantdocs.PSP], error) {
	return merchantdocs.Doc[merchantdocs.PSP]{}, nil
}
func (f *fakeShippingProviderSource) DeletePSP(context.Context, billing.MerchantID, string) error {
	return nil
}
func (f *fakeShippingProviderSource) PutCustodian(context.Context, billing.MerchantID, string, merchantdocs.Custodian, int64) (merchantdocs.Doc[merchantdocs.Custodian], error) {
	return merchantdocs.Doc[merchantdocs.Custodian]{}, nil
}
func (f *fakeShippingProviderSource) PutTaxProvider(context.Context, billing.MerchantID, string, merchantdocs.TaxProvider, int64) (merchantdocs.Doc[merchantdocs.TaxProvider], error) {
	return merchantdocs.Doc[merchantdocs.TaxProvider]{}, nil
}
func (f *fakeShippingProviderSource) PutShippingProvider(_ context.Context, _ billing.MerchantID, key string, doc merchantdocs.ShippingProvider, cas int64) (merchantdocs.Doc[merchantdocs.ShippingProvider], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.docs == nil {
		f.docs = map[string]merchantdocs.Doc[merchantdocs.ShippingProvider]{}
	}
	cur := f.docs[key]
	if cur.Revision != cas {
		return merchantdocs.Doc[merchantdocs.ShippingProvider]{}, merchantdocs.ErrRevisionMismatch
	}
	next := merchantdocs.Doc[merchantdocs.ShippingProvider]{
		Value: merchantdocs.ShippingProvider{
			Kind:        doc.Kind,
			Environment: doc.Environment,
			Active:      doc.Active,
			Archived:    doc.Archived,
			Settings:    maps.Clone(doc.Settings),
			Secrets:     maps.Clone(doc.Secrets),
		},
		Revision: cur.Revision + 1,
	}
	f.docs[key] = next
	return next, nil
}
func (f *fakeShippingProviderSource) Delete(context.Context, billing.MerchantID) error { return nil }

func registerTestShippingDescriptor() {
	shippingproviders.RegisterDescriptor(shippingproviders.Descriptor{
		Kind:         "stub_merchant_shipping",
		DisplayName:  "Stub Merchant Shipping",
		Environments: []string{"live", "sandbox"},
		Settings: []shippingproviders.SettingKey{
			{Name: "carrier_filter", Kind: shippingproviders.ValueString, Required: false},
		},
		Secrets: []shippingproviders.SecretKey{
			{Name: "api_key", Required: true, MerchantWritable: true},
		},
		ValidateSecrets: func(environment string, secrets map[string]string) error {
			key := strings.TrimSpace(secrets["api_key"])
			if environment == "live" && strings.HasPrefix(key, "test_") {
				return fmt.Errorf("api_key must not use a test prefix in live environment")
			}
			return nil
		},
	})
}

func TestDocumentNamesIncludesShippingProviders(t *testing.T) {
	set := merchantdocs.Set{
		HasMerchant: true,
		ShippingProviders: map[string]merchantdocs.Doc[merchantdocs.ShippingProvider]{
			"primary": {Revision: 1},
			"backup":  {Revision: 2},
		},
	}
	names := documentNames(set)
	require.Equal(t, []string{"merchant", "shipping_providers/backup", "shipping_providers/primary"}, names)
}

func TestSetShippingProviderValidationProjectionAndDocs(t *testing.T) {
	registerTestShippingDescriptor()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	src := &fakeShippingProviderSource{}
	cache := merchantdocs.NewCache(logger, src)
	t.Cleanup(cache.Close)
	svc := &Service{Log: logger, config: cache}
	mid := billing.MerchantID(uuid.New())
	activeTrue := true

	// Non-canonical keys are refused directly.
	for _, badKey := range []string{"Primary", " primary ", "BAD_KEY"} {
		_, err := svc.SetShippingProviderConfiguration(t.Context(), mid, badKey, billing.SetShippingProviderParams{
			Kind:        billing.ShippingProviderKind("stub_merchant_shipping"),
			Environment: billing.EnvironmentSandbox,
			Credentials: map[string]string{"api_key": "test_123"},
			Active:      &activeTrue,
		})
		require.Error(t, err, badKey)
		var ae *apperr.Error
		require.ErrorAs(t, err, &ae)
		require.Equal(t, http.StatusBadRequest, ae.Status)
		require.Equal(t, "key", ae.Param)
	}

	// Unsupported environment reports allowed environments.
	_, err := svc.SetShippingProviderConfiguration(t.Context(), mid, "primary", billing.SetShippingProviderParams{
		Kind:        billing.ShippingProviderKind("stub_merchant_shipping"),
		Environment: billing.EnvironmentTest,
		Credentials: map[string]string{"api_key": "test_123"},
		Active:      &activeTrue,
	})
	require.Error(t, err)
	var ae *apperr.Error
	require.ErrorAs(t, err, &ae)
	require.Equal(t, "environment", ae.Param)
	require.Contains(t, ae.Message, "sandbox")

	// Secret validation refuses test_ prefix in live environment without leaking secret.
	const leaked = "test_super_secret_do_not_leak_99"
	_, err = svc.SetShippingProviderConfiguration(t.Context(), mid, "primary", billing.SetShippingProviderParams{
		Kind:        billing.ShippingProviderKind("stub_merchant_shipping"),
		Environment: billing.EnvironmentLive,
		Credentials: map[string]string{"api_key": leaked},
		Active:      &activeTrue,
	})
	require.Error(t, err)
	require.ErrorAs(t, err, &ae)
	require.Equal(t, "credentials", ae.Param)
	require.NotContains(t, err.Error(), leaked)

	// Document sync validation matches API validation.
	validDoc := merchantdocs.ShippingProvider{
		Kind:        "stub_merchant_shipping",
		Environment: "sandbox",
		Active:      true,
		Settings:    map[string]any{"carrier_filter": "USPS"},
		Secrets:     map[string]string{"api_key": "test_valid_1"},
	}
	require.NoError(t, validateShippingProviderDocument("primary", validDoc))
	require.Error(t, validateShippingProviderDocument("primary", merchantdocs.ShippingProvider{
		Kind:        "stub_merchant_shipping",
		Environment: "live",
		Active:      true,
		Secrets:     map[string]string{"api_key": leaked},
	}))

	// Projection exposes credential presence only (never raw secret values).
	proj := projectProviderDoc("primary", providerkit.ProviderDocument(validDoc).ToDoc("primary", 1), svc.shippingProviderOps(), "")
	require.Equal(t, "primary", proj.Key)
	require.Equal(t, billing.ShippingProviderKind("stub_merchant_shipping"), proj.Kind)
	require.Equal(t, billing.EnvironmentSandbox, proj.Environment)
	require.Equal(t, "USPS", proj.Settings["carrier_filter"])
	require.True(t, proj.Credentials["api_key"].Configured)
	require.True(t, proj.Credentials["api_key"].Required)
	require.True(t, proj.Active)

	// ShippingProviderDocs returns full docs including secrets for MerchantShippingRouter.
	src.mu.Lock()
	src.docs = map[string]merchantdocs.Doc[merchantdocs.ShippingProvider]{
		"primary": {Value: validDoc, Revision: 2},
	}
	src.mu.Unlock()
	_, err = cache.Reload(t.Context(), mid)
	require.NoError(t, err)

	docs, err := svc.ShippingProviderDocs(t.Context(), mid)
	require.NoError(t, err)
	require.Contains(t, docs, "primary")
	require.Equal(t, "test_valid_1", docs["primary"].Secrets["api_key"])
	require.Equal(t, int64(2), docs["primary"].Revision)

	configs, err := svc.ShippingProviderConfigurations(t.Context(), mid)
	require.NoError(t, err)
	require.Len(t, configs, 1)
	require.Equal(t, "primary", configs[0].Key)
	require.True(t, configs[0].Credentials["api_key"].Configured)
}
