package shippingproviders_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/modules/shipping"
	"github.com/open-rails/openrails/internal/shared/httpx"
	"github.com/open-rails/openrails/internal/shippingproviders"
)

func TestShippoDriverRegistrationDescriptorAndValidation(t *testing.T) {
	reg := shippingproviders.DefaultRegistry()
	desc, ok := reg.Descriptor(shippingproviders.KindShippo)
	require.True(t, ok)
	require.Equal(t, "shippo", desc.Kind)
	require.Equal(t, "Shippo", desc.DisplayName)
	require.Equal(t, []string{"live", "test"}, desc.Environments)
	require.True(t, desc.SupportsEnvironment("live"))
	require.True(t, desc.SupportsEnvironment("test"))
	require.False(t, desc.SupportsEnvironment("sandbox"))

	// Package-level schema table also has shippo registered via init().
	pkgDesc, ok := shippingproviders.GetDescriptor("shippo")
	require.True(t, ok)
	require.Equal(t, desc.Kind, pkgDesc.Kind)

	// Valid entries (empty settings, carrier_accounts, public HTTPS base_url).
	for _, settings := range []map[string]any{
		nil,
		{},
		{shippingproviders.SettingCarrierAccounts: ""},
		{shippingproviders.SettingCarrierAccounts: "ca_usps_1, ca_ups_2"},
		{shippingproviders.SettingBaseURL: ""},
		{shippingproviders.SettingBaseURL: "https://api.goshippo.com"},
		{
			shippingproviders.SettingCarrierAccounts: "ca_usps_1",
			shippingproviders.SettingBaseURL:         "https://api.goshippo.com",
		},
	} {
		err := shippingproviders.ValidateEntry(shippingproviders.Entry{
			Key:         "shippo-main",
			Kind:        shippingproviders.KindShippo,
			Environment: "live",
			Settings:    settings,
			SecretKeys:  []string{shippingproviders.SecretAPIKey},
			Active:      true,
		})
		require.NoError(t, err, "settings=%v", settings)
	}

	// Invalid carrier_accounts refused.
	for _, bad := range []string{",", "ca_1,,ca_2", "ca 1"} {
		err := shippingproviders.ValidateEntry(shippingproviders.Entry{
			Key:         "shippo-main",
			Kind:        shippingproviders.KindShippo,
			Environment: "test",
			Settings:    map[string]any{shippingproviders.SettingCarrierAccounts: bad},
			SecretKeys:  []string{shippingproviders.SecretAPIKey},
		})
		require.Error(t, err, "carrier_accounts=%q", bad)
		require.Contains(t, err.Error(), shippingproviders.SettingCarrierAccounts)
	}

	// Insecure / SSRF base_url refused in persisted settings.
	for _, badURL := range []string{
		"http://api.goshippo.com",
		"http://127.0.0.1:8080",
		"https://127.0.0.1/shipments",
		"https://169.254.169.254/latest/meta-data",
		"https://user:pass@api.goshippo.com",
	} {
		err := shippingproviders.ValidateEntry(shippingproviders.Entry{
			Key:         "shippo-main",
			Kind:        shippingproviders.KindShippo,
			Environment: "test",
			Settings:    map[string]any{shippingproviders.SettingBaseURL: badURL},
			SecretKeys:  []string{shippingproviders.SecretAPIKey},
		})
		require.Error(t, err, "base_url=%q", badURL)
		require.Contains(t, err.Error(), shippingproviders.SettingBaseURL)
	}

	// Unknown setting refused.
	err := shippingproviders.ValidateEntry(shippingproviders.Entry{
		Key:         "shippo-main",
		Kind:        shippingproviders.KindShippo,
		Environment: "live",
		Settings:    map[string]any{"unknown_knob": "x"},
		SecretKeys:  []string{shippingproviders.SecretAPIKey},
	})
	require.Error(t, err)

	// Missing required api_key secret refused.
	err = shippingproviders.ValidateEntry(shippingproviders.Entry{
		Key:         "shippo-main",
		Kind:        shippingproviders.KindShippo,
		Environment: "live",
	})
	require.Error(t, err)

	// ValidateSecrets enforces shippo_live_ vs shippo_test_ without echoing secret.
	require.NotNil(t, desc.ValidateSecrets)
	require.NoError(t, desc.ValidateSecrets("live", map[string]string{shippingproviders.SecretAPIKey: "shippo_live_valid_123"}))
	require.NoError(t, desc.ValidateSecrets("test", map[string]string{shippingproviders.SecretAPIKey: "shippo_test_valid_123"}))
	badErr := desc.ValidateSecrets("live", map[string]string{shippingproviders.SecretAPIKey: "shippo_test_wrong_env_secret"})
	require.Error(t, badErr)
	require.NotContains(t, badErr.Error(), "shippo_test_wrong_env_secret")
}

func TestMerchantShippingRouterShippoEndToEndAndLoopbackGuard(t *testing.T) {
	const testAPIKey = "shippo_test_router_e2e_456"

	var gotAuth string
	var gotCarriers []string
	var gotAsync bool
	var gotPath string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		var body struct {
			CarrierAccounts []string `json:"carrier_accounts"`
			Async           bool     `json:"async"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		gotCarriers = body.CarrierAccounts
		gotAsync = body.Async

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"object_id": "ship_router_1",
			"status":    "SUCCESS",
			"rates": []map[string]any{
				{
					"object_id":      "rate_ups_ground_1",
					"provider":       "UPS",
					"servicelevel":   map[string]any{"name": "Ground", "token": "ups_ground"},
					"amount":         "12.40",
					"currency":       "USD",
					"estimated_days": 4,
					"duration_terms": "4 business days",
				},
				{
					"object_id":      "rate_usps_priority_1",
					"provider":       "USPS",
					"servicelevel":   map[string]any{"name": "Priority Mail", "token": "usps_priority"},
					"amount":         "8.25",
					"currency":       "USD",
					"estimated_days": 2,
					"duration_terms": "1-3 business days",
				},
			},
		})
	}))
	defer srv.Close()

	liveMid := billing.MerchantID(uuid.New())
	testMid := billing.MerchantID(uuid.New())

	router := shippingproviders.NewRouter(shippingproviders.RouterOptions{
		Registry: shippingproviders.DefaultRegistry(),
		Endpoints: map[string]string{
			shippingproviders.KindShippo: srv.URL,
		},
		Config: func(_ context.Context, mid billing.MerchantID) (map[string]shippingproviders.ProviderDoc, error) {
			switch mid {
			case liveMid:
				return map[string]shippingproviders.ProviderDoc{
					"shippo-live": {
						Key:         "shippo-live",
						Kind:        shippingproviders.KindShippo,
						Environment: "live",
						Secrets:     map[string]string{shippingproviders.SecretAPIKey: "shippo_live_prod_999"},
						Active:      true,
						Revision:    1,
					},
				}, nil
			case testMid:
				return map[string]shippingproviders.ProviderDoc{
					"shippo-test": {
						Key:         "shippo-test",
						Kind:        shippingproviders.KindShippo,
						Environment: "test",
						Settings:    map[string]any{shippingproviders.SettingCarrierAccounts: "ca_usps_1, ca_ups_2"},
						Secrets:     map[string]string{shippingproviders.SecretAPIKey: testAPIKey},
						Active:      true,
						Revision:    1,
					},
				}, nil
			default:
				return nil, nil
			}
		},
	})

	origin := &billing.ShippingAddress{
		Line1:      "215 Clayton St",
		City:       "San Francisco",
		State:      "CA",
		PostalCode: "94117",
		Country:    "US",
	}
	dest := billing.ShippingAddress{
		Line1:      "350 5th Ave",
		City:       "New York",
		State:      "NY",
		PostalCode: "10118",
		Country:    "US",
	}

	// Live merchant MUST be refused when loopback endpoint override is wired.
	_, err := router.Quote(context.Background(), billing.ShippingQuoteRequest{
		MerchantID:  liveMid,
		Currency:    "USD",
		Origin:      origin,
		Destination: dest,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "refusing loopback endpoint override")

	// Test merchant routes cleanly through loopback mock and returns sorted rates.
	res, err := router.Quote(context.Background(), billing.ShippingQuoteRequest{
		MerchantID:  testMid,
		Currency:    "USD",
		Origin:      origin,
		Destination: dest,
	})
	require.NoError(t, err)
	require.Equal(t, "/shipments/", gotPath)
	require.Equal(t, "ShippoToken "+testAPIKey, gotAuth)
	require.False(t, gotAsync)
	require.Equal(t, []string{"ca_usps_1", "ca_ups_2"}, gotCarriers)
	require.Equal(t, "ship_router_1", res.QuoteID)
	require.Len(t, res.Options, 2)
	require.Equal(t, "usps_priority", res.Options[0].Code)
	require.Equal(t, catalog.Decimal("8.25"), res.Options[0].Amount)
	require.Equal(t, "rate_usps_priority_1", res.Options[0].ProviderRef)
	require.NotNil(t, res.Options[0].DeliveryEstimate)
	require.Equal(t, 2, *res.Options[0].DeliveryEstimate.TransitDaysMin)
	require.Equal(t, "ups_ground", res.Options[1].Code)
	require.Equal(t, catalog.Decimal("12.40"), res.Options[1].Amount)

	// Direct ShippoDriver.New also honors base_url setting when loopback is explicitly allowed.
	calc, err := (shippingproviders.ShippoDriver{}).New(context.Background(), shippingproviders.BuildOptions{
		Key:                   "shippo-direct",
		Kind:                  shippingproviders.KindShippo,
		Environment:           "test",
		Settings:              map[string]any{shippingproviders.SettingBaseURL: srv.URL},
		Secrets:               map[string]string{shippingproviders.SecretAPIKey: testAPIKey},
		Policy:                httpx.Policy{Allow: func(ip net.IP) bool { return ip != nil && ip.IsLoopback() }},
		AllowInsecureLoopback: true,
	})
	require.NoError(t, err)
	directRes, err := calc.Quote(context.Background(), billing.ShippingQuoteRequest{
		MerchantID:  testMid,
		Currency:    "USD",
		Origin:      origin,
		Destination: dest,
	})
	require.NoError(t, err)
	require.Len(t, directRes.Options, 2)

	// End-to-end verification with internal/modules/shipping (PrecomputeExternalShipping -> CalculateInTx).
	weight := 600
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	shipSettings := billing.ShippingSettings{
		Mode:             billing.ShippingModeExternal,
		FallbackOnError:  billing.ShippingFallbackFailClosed,
		DefaultSelection: billing.ShippingDefaultCheapest,
		OriginAddress:    origin,
	}
	shipInput := shipping.Input{
		MerchantID:  uuid.UUID(testMid),
		Currency:    "USD",
		Destination: &dest,
		Subtotal:    50_000_000,
		Now:         time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC),
		Lines: []shipping.LineInput{
			{
				Position:        0,
				ProductID:       uuid.New(),
				ShippingProfile: "standard",
				ShippingSpec:    &catalog.ShippingSpec{WeightGrams: &weight},
				Quantity:        1,
				Amount:          50_000_000,
			},
		},
	}
	pre, err := shipping.PrecomputeExternalShipping(context.Background(), logger, shipSettings, router, shipInput)
	require.NoError(t, err)
	require.NotNil(t, pre)
	require.NotNil(t, pre.Calculation)
	require.Equal(t, billing.ShippingProviderExternal, pre.Calculation.Provider)
	require.Len(t, pre.Calculation.Options, 2)

	calcRes, err := shipping.CalculateInTx(shipping.WithPrecomputed(context.Background(), pre), nil, logger, shipSettings, shipInput)
	require.NoError(t, err)
	require.NotNil(t, calcRes.Selected)
	require.Equal(t, "usps_priority", calcRes.Selected.Code)
	require.Equal(t, int64(8_250_000), calcRes.ShippingAmount)
}
