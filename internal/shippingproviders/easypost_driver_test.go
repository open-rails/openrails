package shippingproviders_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/modules/shipping"
	"github.com/open-rails/openrails/internal/shippingproviders"
)

func TestEasyPostDriverRegistrationAndDescriptorValidation(t *testing.T) {
	reg := shippingproviders.DefaultRegistry()
	drv, ok := reg.Lookup(string(billing.ShippingProviderEasyPost))
	require.True(t, ok)
	require.NotNil(t, drv)

	desc, ok := shippingproviders.GetDescriptor(string(billing.ShippingProviderEasyPost))
	require.True(t, ok)
	require.Equal(t, "easypost", desc.Kind)
	require.Equal(t, "EasyPost", desc.DisplayName)
	require.Equal(t, []string{"live", "test"}, desc.Environments)

	valid := shippingproviders.Entry{
		Key:         "easypost-prod",
		Kind:        string(billing.ShippingProviderEasyPost),
		Environment: "live",
		Settings: map[string]any{
			shippingproviders.SettingCarrierAccounts: "ca_usps_1,ca_ups_2",
			shippingproviders.SettingBaseURL:         "https://api.easypost.com",
		},
		SecretKeys: []string{shippingproviders.SecretAPIKey},
		Active:     true,
	}
	require.NoError(t, shippingproviders.ValidateEntry(valid))

	// Empty optional settings are accepted (e.g. merchant.example.yaml defaults).
	emptyOpts := valid
	emptyOpts.Settings = map[string]any{
		shippingproviders.SettingCarrierAccounts: "",
		shippingproviders.SettingBaseURL:         "",
	}
	require.NoError(t, shippingproviders.ValidateEntry(emptyOpts))

	// Refuses unsupported environment ("sandbox").
	badEnv := valid
	badEnv.Environment = "sandbox"
	require.Error(t, shippingproviders.ValidateEntry(badEnv))

	// Refuses missing required api_key secret.
	noKey := valid
	noKey.SecretKeys = nil
	require.Error(t, shippingproviders.ValidateEntry(noKey))

	// Refuses unknown setting and unknown secret.
	unknownSetting := valid
	unknownSetting.Settings = map[string]any{"bogus": "x"}
	require.Error(t, shippingproviders.ValidateEntry(unknownSetting))

	unknownSecret := valid
	unknownSecret.SecretKeys = []string{shippingproviders.SecretAPIKey, "extra_secret"}
	require.Error(t, shippingproviders.ValidateEntry(unknownSecret))

	// Refuses invalid carrier_accounts.
	for _, badAccounts := range []any{"USPS", "ca_1,,ca_2", "ca_bad\x00id", 123} {
		bad := valid
		bad.Settings = map[string]any{shippingproviders.SettingCarrierAccounts: badAccounts}
		require.Error(t, shippingproviders.ValidateEntry(bad), "carrier_accounts=%v", badAccounts)
	}

	// Refuses plain HTTP or SSRF/loopback base_url in persisted settings.
	for _, badURL := range []any{
		"http://api.easypost.com",
		"http://127.0.0.1:18080",
		"https://127.0.0.1/v2",
		"https://169.254.169.254/latest",
		"https://10.0.0.1/v2",
		"https://user:pass@api.easypost.com",
		"https://api.easypost.com\x00",
		42,
	} {
		bad := valid
		bad.Settings = map[string]any{shippingproviders.SettingBaseURL: badURL}
		require.Error(t, shippingproviders.ValidateEntry(bad), "base_url=%v", badURL)
	}

	// Secret prefix validation enforces EZAK for live and EZTK for test without leaking secrets.
	require.NotNil(t, desc.ValidateSecrets)
	require.NoError(t, desc.ValidateSecrets("live", map[string]string{shippingproviders.SecretAPIKey: "EZAK_valid_live_key"}))
	require.NoError(t, desc.ValidateSecrets("test", map[string]string{shippingproviders.SecretAPIKey: "EZTK_valid_test_key"}))

	const leakedTest = "EZTK_secret_test_key_never_leak"
	err := desc.ValidateSecrets("live", map[string]string{shippingproviders.SecretAPIKey: leakedTest})
	require.Error(t, err)
	require.NotContains(t, err.Error(), leakedTest)

	const leakedLive = "EZAK_secret_live_key_never_leak"
	err = desc.ValidateSecrets("test", map[string]string{shippingproviders.SecretAPIKey: leakedLive})
	require.Error(t, err)
	require.NotContains(t, err.Error(), leakedLive)

	// Flat merchant document decoder recognizes easypost settings and rejects unknown keys.
	decoded, err := config.DecodeShippingProviderDocument(map[string]any{
		"kind":             "easypost",
		"environment":      "test",
		"active":           true,
		"carrier_accounts": "ca_usps_1",
		"base_url":         "",
		"secrets":          map[string]any{"api_key": "EZTK_test_doc_1"},
	})
	require.NoError(t, err)
	require.Equal(t, "easypost", decoded.Kind)
	require.Equal(t, "test", decoded.Environment)
	require.True(t, decoded.Active)
	require.Equal(t, "ca_usps_1", decoded.Settings["carrier_accounts"])
	require.Equal(t, "EZTK_test_doc_1", decoded.Secrets["api_key"])

	_, err = config.DecodeShippingProviderDocument(map[string]any{
		"kind":         "easypost",
		"unknown_knob": "nope",
	})
	require.Error(t, err)
}

func TestProviderEndpointsEasyPostLoopbackValidation(t *testing.T) {
	ep := billing.ProviderEndpoints{EasyPostAPIURL: "http://127.0.0.1:18080"}
	require.NoError(t, config.ValidateProviderEndpoints(ep))
	require.Equal(t, []string{"Deps.ProviderEndpoints.EasyPostAPIURL"}, config.ProviderEndpointFakes(ep))

	badHost := billing.ProviderEndpoints{EasyPostAPIURL: "http://localhost:18080"}
	require.ErrorIs(t, config.ValidateProviderEndpoints(badHost), config.ErrLoopbackEndpoint)

	badPublic := billing.ProviderEndpoints{EasyPostAPIURL: "https://api.easypost.com"}
	require.ErrorIs(t, config.ValidateProviderEndpoints(badPublic), config.ErrLoopbackEndpoint)
}

func TestEasyPostEndToEndRoutingAndShippingEngine(t *testing.T) {
	const testKey = "EZTK_router_e2e_key_012345"
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte(testKey+":"))

	var seenCarrierAccounts []any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "/v2/shipments", r.URL.Path)
		require.Equal(t, wantAuth, r.Header.Get("Authorization"))

		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		shipment := body["shipment"].(map[string]any)
		seenCarrierAccounts, _ = shipment["carrier_accounts"].([]any)

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id": "shp_router_e2e",
			"mode": "test",
			"rates": [
				{
					"id": "rate_ups_2day",
					"carrier": "UPS",
					"service": "2ndDayAir",
					"rate": "18.50",
					"currency": "USD",
					"delivery_days": 2,
					"delivery_date": "2026-12-10T00:00:00Z",
					"delivery_date_guaranteed": true
				},
				{
					"id": "rate_usps_ground",
					"carrier": "USPS",
					"service": "GroundAdvantage",
					"rate": "6.75",
					"currency": "USD",
					"delivery_days": 4,
					"est_delivery_days": 5,
					"delivery_date_guaranteed": false
				}
			]
		}`))
	}))
	defer srv.Close()

	midLive := billing.MerchantID(uuid.New())
	midTest := billing.MerchantID(uuid.New())

	router := shippingproviders.NewRouter(shippingproviders.RouterOptions{
		Registry: shippingproviders.DefaultRegistry(),
		Endpoints: map[string]string{
			string(billing.ShippingProviderEasyPost): srv.URL,
		},
		Config: func(_ context.Context, id billing.MerchantID) (map[string]shippingproviders.ProviderDoc, error) {
			if id == midLive {
				return map[string]shippingproviders.ProviderDoc{
					"easypost-live": {
						Key:         "easypost-live",
						Kind:        string(billing.ShippingProviderEasyPost),
						Environment: "live",
						Secrets:     map[string]string{shippingproviders.SecretAPIKey: "EZAK_live_key_12345"},
						Active:      true,
						Revision:    1,
					},
				}, nil
			}
			if id == midTest {
				return map[string]shippingproviders.ProviderDoc{
					"easypost-test": {
						Key:         "easypost-test",
						Kind:        string(billing.ShippingProviderEasyPost),
						Environment: "test",
						Settings: map[string]any{
							shippingproviders.SettingCarrierAccounts: "ca_usps_test,ca_ups_test",
						},
						Secrets:  map[string]string{shippingproviders.SecretAPIKey: testKey},
						Active:   true,
						Revision: 1,
					},
				}, nil
			}
			return nil, nil
		},
	})

	// 1. Live EasyPost must refuse loopback EndpointOverride.
	_, err := router.Quote(context.Background(), billing.ShippingQuoteRequest{
		MerchantID: midLive,
		Currency:   "USD",
		Origin: &billing.ShippingAddress{
			Line1:   "1 Origin St",
			City:    "Austin",
			State:   "TX",
			Country: "US",
		},
		Destination: billing.ShippingAddress{
			Line1:   "2 Dest St",
			City:    "Seattle",
			State:   "WA",
			Country: "US",
		},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "refusing loopback endpoint override for live")

	// 2. End-to-end shipping.Calculate -> MerchantShippingRouter -> EasyPostDriver -> mock EasyPost server.
	handlingMin, handlingMax := 1, 1
	weightGrams := 454
	settings := billing.ShippingSettings{
		Mode:                   billing.ShippingModeExternal,
		FallbackOnError:        billing.ShippingFallbackFailClosed,
		DefaultSelection:       billing.ShippingDefaultCheapest,
		DefaultHandlingDaysMin: &handlingMin,
		DefaultHandlingDaysMax: &handlingMax,
		OriginAddress: &billing.ShippingAddress{
			RecipientName: "Warehouse",
			Line1:         "100 Main St",
			City:          "Austin",
			State:         "TX",
			PostalCode:    "78701",
			Country:       "US",
		},
	}

	calc, err := shipping.Calculate(context.Background(), nil, nil, settings, router, shipping.Input{
		MerchantID: midTest.UUID(),
		Currency:   "USD",
		Now:        time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC), // Monday
		Timezone:   "UTC",
		Destination: &billing.ShippingAddress{
			RecipientName: "Buyer",
			Line1:         "500 Pine St",
			City:          "Seattle",
			State:         "WA",
			PostalCode:    "98101",
			Country:       "US",
		},
		Lines: []shipping.LineInput{
			{
				Position:        0,
				ProductID:       uuid.New(),
				ShippingProfile: "physical",
				ShippingSpec:    &catalog.ShippingSpec{WeightGrams: &weightGrams},
				Description:     "Hardware Kit",
				Quantity:        1,
				Amount:          50_000_000, // $50.00 in USD native micro-units (6 decimals)
			},
		},
	})
	require.NoError(t, err)
	require.True(t, calc.RequiresShipping)
	require.Equal(t, billing.ShippingProviderExternal, calc.Provider)
	require.NotNil(t, calc.QuoteID)
	require.Equal(t, "shp_router_e2e", *calc.QuoteID)
	require.Len(t, seenCarrierAccounts, 2)
	require.Len(t, calc.Options, 2)

	// Cheapest option selected automatically ($6.75 = 6,750,000 USD native micro-units).
	require.NotNil(t, calc.Selected)
	require.Equal(t, "rate_usps_ground", calc.Selected.OptionID)
	require.Equal(t, "usps_groundadvantage", calc.Selected.Code)
	require.Equal(t, int64(6_750_000), calc.ShippingAmount)
	require.NotNil(t, calc.Selected.DeliveryEstimate)
	// 1 handling day + 4..5 transit days from Monday 2026-12-07 -> 5..6 business days -> 2026-12-14..2026-12-15.
	require.Equal(t, "2026-12-14", *calc.Selected.DeliveryEstimate.EstimatedDeliveryMin)
	require.Equal(t, "2026-12-15", *calc.Selected.DeliveryEstimate.EstimatedDeliveryMax)
	require.False(t, calc.Selected.DeliveryEstimate.Guaranteed)

	// Second option preserves EasyPost's guaranteed explicit delivery_date ($18.50 = 18,500,000).
	require.Equal(t, "rate_ups_2day", calc.Options[1].OptionID)
	require.Equal(t, int64(18_500_000), calc.Options[1].Amount)
	require.NotNil(t, calc.Options[1].DeliveryEstimate)
	require.Equal(t, "2026-12-10", *calc.Options[1].DeliveryEstimate.EstimatedDeliveryMin)
	require.Equal(t, "2026-12-10", *calc.Options[1].DeliveryEstimate.EstimatedDeliveryMax)
	require.True(t, calc.Options[1].DeliveryEstimate.Guaranteed)
}
