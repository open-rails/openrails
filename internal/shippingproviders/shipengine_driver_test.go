package shippingproviders_test

import (
	"context"
	"encoding/json"
	"net"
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
	"github.com/open-rails/openrails/internal/shared/httpx"
	"github.com/open-rails/openrails/internal/shippingproviders"
)

func TestShipEngineDriverRegistrationAndDescriptorValidation(t *testing.T) {
	reg := shippingproviders.DefaultRegistry()
	drv, ok := reg.Lookup(shippingproviders.KindShipEngine)
	require.True(t, ok, "shipengine driver must be registered in DefaultRegistry")
	require.NotNil(t, drv)

	desc, ok := shippingproviders.GetDescriptor(shippingproviders.KindShipEngine)
	require.True(t, ok)
	require.Equal(t, "shipengine", desc.Kind)
	require.Equal(t, "ShipEngine", desc.DisplayName)
	require.Equal(t, []string{"live", "sandbox"}, desc.Environments)

	carrierSetting, ok := desc.Setting(shippingproviders.SettingShipEngineCarrierIDs)
	require.True(t, ok)
	require.Equal(t, shippingproviders.ValueString, carrierSetting.Kind)
	require.True(t, carrierSetting.Required)

	baseURLSetting, ok := desc.Setting(shippingproviders.SettingShipEngineBaseURL)
	require.True(t, ok)
	require.Equal(t, shippingproviders.ValueString, baseURLSetting.Kind)
	require.False(t, baseURLSetting.Required)

	apiKeySlot, ok := desc.Secret(shippingproviders.SecretShipEngineAPIKey)
	require.True(t, ok)
	require.True(t, apiKeySlot.Required)
	require.True(t, apiKeySlot.MerchantWritable)

	valid := shippingproviders.Entry{
		Key:         "shipengine-prod",
		Kind:        shippingproviders.KindShipEngine,
		Environment: "live",
		Settings: map[string]any{
			shippingproviders.SettingShipEngineCarrierIDs: "se-123456,se-789012",
		},
		SecretKeys: []string{shippingproviders.SecretShipEngineAPIKey},
		Active:     true,
	}
	require.NoError(t, shippingproviders.ValidateEntry(valid))

	// Optional valid HTTPS base_url is accepted.
	withBaseURL := valid
	withBaseURL.Settings = map[string]any{
		shippingproviders.SettingShipEngineCarrierIDs: "se-123456",
		shippingproviders.SettingShipEngineBaseURL:    "https://api.shipengine.com",
	}
	require.NoError(t, shippingproviders.ValidateEntry(withBaseURL))

	// Empty base_url is treated as omitted.
	withEmptyBaseURL := valid
	withEmptyBaseURL.Settings = map[string]any{
		shippingproviders.SettingShipEngineCarrierIDs: "se-123456",
		shippingproviders.SettingShipEngineBaseURL:    "",
	}
	require.NoError(t, shippingproviders.ValidateEntry(withEmptyBaseURL))

	// Sandbox environment is accepted.
	sbx := valid
	sbx.Environment = "sandbox"
	require.NoError(t, shippingproviders.ValidateEntry(sbx))

	// Unsupported environment ("test") is refused.
	badEnv := valid
	badEnv.Environment = "test"
	require.Error(t, shippingproviders.ValidateEntry(badEnv))

	// Missing or empty carrier_ids is refused.
	missingCarriers := valid
	missingCarriers.Settings = map[string]any{}
	require.Error(t, shippingproviders.ValidateEntry(missingCarriers))

	emptyCarriers := valid
	emptyCarriers.Settings = map[string]any{
		shippingproviders.SettingShipEngineCarrierIDs: " , ",
	}
	require.Error(t, shippingproviders.ValidateEntry(emptyCarriers))

	// Non-https and SSRF base_url in persisted settings are refused.
	for _, badURL := range []string{
		"http://api.shipengine.com",
		"http://127.0.0.1:18080",
		"https://169.254.169.254",
		"https://api.shipengine.com\r\n",
	} {
		bad := valid
		bad.Settings = map[string]any{
			shippingproviders.SettingShipEngineCarrierIDs: "se-123456",
			shippingproviders.SettingShipEngineBaseURL:    badURL,
		}
		require.Error(t, shippingproviders.ValidateEntry(bad), badURL)
	}

	// Missing api_key secret and unknown secret are refused.
	noSecret := valid
	noSecret.SecretKeys = nil
	require.Error(t, shippingproviders.ValidateEntry(noSecret))

	badSecret := valid
	badSecret.SecretKeys = []string{shippingproviders.SecretShipEngineAPIKey, "extra_secret"}
	require.Error(t, shippingproviders.ValidateEntry(badSecret))

	// Secret validation enforces live vs sandbox alignment without leaking secret values.
	require.NotNil(t, desc.ValidateSecrets)
	require.NoError(t, desc.ValidateSecrets("live", map[string]string{"api_key": "prod_shipengine_key_1"}))
	require.NoError(t, desc.ValidateSecrets("sandbox", map[string]string{"api_key": "TEST_shipengine_key_1"}))

	const leakedSbx = "TEST_leaked_sandbox_secret_123"
	err := desc.ValidateSecrets("live", map[string]string{"api_key": leakedSbx})
	require.Error(t, err)
	require.NotContains(t, err.Error(), leakedSbx)

	const leakedLive = "live_leaked_prod_secret_456"
	err = desc.ValidateSecrets("sandbox", map[string]string{"api_key": leakedLive})
	require.Error(t, err)
	require.NotContains(t, err.Error(), leakedLive)

	// Flat merchant document decoding accepts ShipEngine settings and refuses unknown fields.
	decoded, err := config.DecodeShippingProviderDocument(map[string]any{
		"kind":        "shipengine",
		"environment": "sandbox",
		"active":      true,
		"carrier_ids": "se-123456,se-789012",
		"base_url":    "https://api.shipengine.com",
		"secrets":     map[string]any{"api_key": "TEST_doc_key"},
	})
	require.NoError(t, err)
	require.Equal(t, "shipengine", decoded.Kind)
	require.Equal(t, "sandbox", decoded.Environment)
	require.Equal(t, "se-123456,se-789012", decoded.Settings["carrier_ids"])
	require.Equal(t, "TEST_doc_key", decoded.Secrets["api_key"])

	_, err = config.DecodeShippingProviderDocument(map[string]any{
		"kind":        "shipengine",
		"carrier_ids": "se-123456",
		"bogus_field": "nope",
	})
	require.Error(t, err)
}

func TestShipEngineMerchantShippingRouterEndToEnd(t *testing.T) {
	const sbxKey = "TEST_shipengine_router_key_01"
	var seenAPIKey string
	var seenCarriers []any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "/v1/rates/estimate", r.URL.Path)
		seenAPIKey = r.Header.Get("API-Key")

		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		seenCarriers, _ = body["carrier_ids"].([]any)

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{
				"rate_id": "se-rate-express",
				"carrier_id": "se-100",
				"carrier_code": "ups",
				"carrier_friendly_name": "UPS",
				"service_type": "UPS Next Day Air",
				"service_code": "ups_next_day_air",
				"shipping_amount": {"currency": "usd", "amount": 29.50},
				"confirmation_amount": {"currency": "usd", "amount": 2.50},
				"delivery_days": 1,
				"estimated_delivery_date": "2026-12-08T17:00:00Z",
				"guaranteed_service": true,
				"validation_status": "valid"
			},
			{
				"rate_id": "se-rate-ground",
				"carrier_id": "se-200",
				"carrier_code": "stamps_com",
				"carrier_friendly_name": "USPS",
				"service_type": "USPS Ground Advantage",
				"service_code": "usps_ground_advantage",
				"shipping_amount": {"currency": "usd", "amount": 6.45},
				"delivery_days": 4,
				"estimated_delivery_date": "2026-12-11T00:00:00Z",
				"guaranteed_service": false,
				"validation_status": "valid"
			}
		]`))
	}))
	defer srv.Close()

	midLive := billing.MerchantID(uuid.New())
	midSandbox := billing.MerchantID(uuid.New())
	midBaseURL := billing.MerchantID(uuid.New())

	router := shippingproviders.NewRouter(shippingproviders.RouterOptions{
		Registry: shippingproviders.DefaultRegistry(),
		Endpoints: map[string]string{
			shippingproviders.KindShipEngine: srv.URL,
		},
		Config: func(_ context.Context, id billing.MerchantID) (map[string]shippingproviders.ProviderDoc, error) {
			switch id {
			case midLive:
				return map[string]shippingproviders.ProviderDoc{
					"shipengine-live": {
						Key:         "shipengine-live",
						Kind:        shippingproviders.KindShipEngine,
						Environment: "live",
						Settings: map[string]any{
							shippingproviders.SettingShipEngineCarrierIDs: "se-100,se-200",
						},
						Secrets: map[string]string{
							shippingproviders.SecretShipEngineAPIKey: "live_shipengine_key_01",
						},
						Active:   true,
						Revision: 1,
					},
				}, nil
			case midSandbox:
				return map[string]shippingproviders.ProviderDoc{
					"shipengine-sbx": {
						Key:         "shipengine-sbx",
						Kind:        shippingproviders.KindShipEngine,
						Environment: "sandbox",
						Settings: map[string]any{
							shippingproviders.SettingShipEngineCarrierIDs: "se-100, se-200",
						},
						Secrets: map[string]string{
							shippingproviders.SecretShipEngineAPIKey: sbxKey,
						},
						Active:   true,
						Revision: 1,
					},
				}, nil
			default:
				return nil, nil
			}
		},
	})

	origin := &billing.ShippingAddress{
		Line1:      "4009 Marathon Blvd",
		City:       "Austin",
		State:      "TX",
		PostalCode: "78756",
		Country:    "US",
	}
	dest := billing.ShippingAddress{
		Line1:      "1600 Amphitheatre Pkwy",
		City:       "Mountain View",
		State:      "CA",
		PostalCode: "94043",
		Country:    "US",
	}

	// 1. Live ShipEngine refuses loopback EndpointOverride.
	_, err := router.Quote(context.Background(), billing.ShippingQuoteRequest{
		MerchantID:  midLive,
		Currency:    "USD",
		Origin:      origin,
		Destination: dest,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "refusing loopback endpoint override for live")

	// 2. End-to-end routing via internal/modules/shipping.Calculate -> MerchantShippingRouter -> ShipEngineDriver.
	weight := 400
	calc, err := shipping.Calculate(context.Background(), nil, nil, billing.ShippingSettings{
		Mode:             billing.ShippingModeExternal,
		FallbackOnError:  billing.ShippingFallbackFailClosed,
		DefaultSelection: billing.ShippingDefaultCheapest,
		OriginAddress:    origin,
	}, router, shipping.Input{
		MerchantID:  midSandbox.UUID(),
		Currency:    "USD",
		Destination: &dest,
		Subtotal:    50_000_000,
		Now:         time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC),
		Lines: []shipping.LineInput{
			{
				Position:        0,
				ProductID:       uuid.New(),
				ShippingProfile: "physical",
				Description:     "Hardware Kit",
				Quantity:        1,
				Amount:          50_000_000,
				ShippingSpec: &catalog.ShippingSpec{
					WeightGrams: &weight,
				},
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t, sbxKey, seenAPIKey)
	require.Equal(t, []any{"se-100", "se-200"}, seenCarriers)
	require.Len(t, calc.Options, 2)
	require.NotNil(t, calc.Selected)
	require.Equal(t, "se-rate-ground", calc.Selected.OptionID)
	require.Equal(t, "usps_ground_advantage", calc.Selected.Code)
	require.Equal(t, int64(6_450_000), calc.ShippingAmount)
	require.Equal(t, "se-rate-express", calc.Options[1].OptionID)
	require.Equal(t, int64(32_000_000), calc.Options[1].Amount)
	require.NotNil(t, calc.Options[1].DeliveryEstimate)
	require.True(t, calc.Options[1].DeliveryEstimate.Guaranteed)
	require.Equal(t, "2026-12-08", *calc.Options[1].DeliveryEstimate.EstimatedDeliveryMin)

	// 3. Optional base_url setting routes cleanly when AllowInsecureLoopback + loopback policy are enabled.
	baseURLRouter := shippingproviders.NewRouter(shippingproviders.RouterOptions{
		Registry:              shippingproviders.DefaultRegistry(),
		AllowInsecureLoopback: true,
		Policy:                httpx.Policy{Allow: func(ip net.IP) bool { return ip != nil && ip.IsLoopback() }},
		Config: func(_ context.Context, id billing.MerchantID) (map[string]shippingproviders.ProviderDoc, error) {
			if id != midBaseURL {
				return nil, nil
			}
			return map[string]shippingproviders.ProviderDoc{
				"shipengine-custom": {
					Key:         "shipengine-custom",
					Kind:        shippingproviders.KindShipEngine,
					Environment: "sandbox",
					Settings: map[string]any{
						shippingproviders.SettingShipEngineCarrierIDs: "se-100",
						shippingproviders.SettingShipEngineBaseURL:    srv.URL,
					},
					Secrets: map[string]string{
						shippingproviders.SecretShipEngineAPIKey: sbxKey,
					},
					Active:   true,
					Revision: 1,
				},
			}, nil
		},
	})
	res, err := baseURLRouter.Quote(context.Background(), billing.ShippingQuoteRequest{
		MerchantID:  midBaseURL,
		Currency:    "USD",
		Origin:      origin,
		Destination: dest,
	})
	require.NoError(t, err)
	require.Len(t, res.Options, 2)
	require.Equal(t, "se-rate-ground", res.Options[0].OptionID)
}
