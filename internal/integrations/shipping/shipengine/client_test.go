package shipengine_test

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/integrations/shipping/shipengine"
	"github.com/open-rails/openrails/internal/integrations/shipping/shiphttp"
	"github.com/open-rails/openrails/internal/modules/shipping"
	"github.com/open-rails/openrails/internal/shared/httpx"
)

func allowLoopbackPolicy() httpx.Policy {
	return httpx.Policy{Allow: func(ip net.IP) bool { return ip != nil && ip.IsLoopback() }}
}

func intPtr(v int) *int { return &v }

func baseQuoteRequest() billing.ShippingQuoteRequest {
	return billing.ShippingQuoteRequest{
		MerchantID: billing.MerchantID(uuid.New()),
		Currency:   "USD",
		Origin: &billing.ShippingAddress{
			Line1:      "4009 Marathon Blvd",
			City:       "Austin",
			State:      "TX",
			PostalCode: "78756",
			Country:    "US",
		},
		Destination: billing.ShippingAddress{
			Line1:      "1600 Amphitheatre Pkwy",
			City:       "Mountain View",
			State:      "CA",
			PostalCode: "94043",
			Country:    "US",
		},
		Subtotal:       "49.99",
		DiscountAmount: "0",
		Lines: []billing.ShippingQuoteLine{
			{
				Position:        0,
				ProductID:       billing.ProductID(uuid.New()),
				ShippingProfile: "physical",
				Description:     "Widget",
				Quantity:        2,
				Amount:          "49.99",
				ShippingSpec: &catalog.ShippingSpec{
					WeightGrams:       intPtr(250),
					LengthMM:          intPtr(200),
					WidthMM:           intPtr(150),
					HeightMM:          intPtr(50),
					RequiresSignature: true,
				},
			},
		},
	}
}

func TestNewClientValidationAndNoSecretLeak(t *testing.T) {
	const leakedLive = "live_secret_value_should_never_echo"
	const leakedTest = "TEST_secret_value_should_never_echo"

	// Valid live client (defaults to DefaultBaseURL).
	c, err := shipengine.NewClient(shipengine.Config{
		Environment: "live",
		APIKey:      leakedLive,
		CarrierIDs:  []string{"se-111", "se-222", "se-111"},
	})
	require.NoError(t, err)
	require.NotNil(t, c)

	// Valid sandbox client.
	cSbx, err := shipengine.NewClient(shipengine.Config{
		Environment: "sandbox",
		APIKey:      leakedTest,
		CarrierIDs:  []string{"se-111"},
	})
	require.NoError(t, err)
	require.NotNil(t, cSbx)

	// Live environment refuses TEST_ sandbox key without leaking secret.
	_, err = shipengine.NewClient(shipengine.Config{
		Environment: "live",
		APIKey:      leakedTest,
		CarrierIDs:  []string{"se-111"},
	})
	require.Error(t, err)
	require.NotContains(t, err.Error(), leakedTest)

	// Sandbox environment requires TEST_ key prefix without leaking secret.
	_, err = shipengine.NewClient(shipengine.Config{
		Environment: "sandbox",
		APIKey:      leakedLive,
		CarrierIDs:  []string{"se-111"},
	})
	require.Error(t, err)
	require.NotContains(t, err.Error(), leakedLive)

	// Sandbox key equal to bare "TEST_" is refused.
	_, err = shipengine.NewClient(shipengine.Config{
		Environment: "sandbox",
		APIKey:      "TEST_",
		CarrierIDs:  []string{"se-111"},
	})
	require.Error(t, err)

	// Empty key and control-character key refused without echoing value.
	_, err = shipengine.NewClient(shipengine.Config{
		Environment: "live",
		APIKey:      "   ",
		CarrierIDs:  []string{"se-111"},
	})
	require.Error(t, err)

	ctrlKey := "live_bad\r\nheader_injection"
	_, err = shipengine.NewClient(shipengine.Config{
		Environment: "live",
		APIKey:      ctrlKey,
		CarrierIDs:  []string{"se-111"},
	})
	require.Error(t, err)
	require.NotContains(t, err.Error(), ctrlKey)

	// Unsupported environment refused.
	_, err = shipengine.NewClient(shipengine.Config{
		Environment: "test",
		APIKey:      leakedTest,
		CarrierIDs:  []string{"se-111"},
	})
	require.Error(t, err)

	// Missing / empty / invalid carrier_ids refused.
	_, err = shipengine.NewClient(shipengine.Config{
		Environment: "live",
		APIKey:      leakedLive,
	})
	require.Error(t, err)

	_, err = shipengine.ParseCarrierIDs("")
	require.Error(t, err)
	_, err = shipengine.ParseCarrierIDs("se-1, ,se-2")
	require.Error(t, err)
	_, err = shipengine.ParseCarrierIDs("se-1,se-2\x00")
	require.Error(t, err)

	parsed, err := shipengine.ParseCarrierIDs(" se-123 , se-456 , se-123 ")
	require.NoError(t, err)
	require.Equal(t, []string{"se-123", "se-456"}, parsed)

	// Non-https and SSRF base_url refused when AllowInsecureLoopback is false.
	for _, badURL := range []string{
		"http://api.shipengine.com",
		"http://127.0.0.1:18080",
		"https://169.254.169.254",
	} {
		_, err = shipengine.NewClient(shipengine.Config{
			Environment: "live",
			APIKey:      leakedLive,
			CarrierIDs:  []string{"se-111"},
			BaseURL:     badURL,
		})
		require.Error(t, err, badURL)
	}
}

func TestQuoteRequestPayloadMappingAndFallbacks(t *testing.T) {
	const apiKey = "TEST_shipengine_payload_key_123"
	var capturedPath string
	var capturedMethod string
	var capturedAPIKey string
	var capturedBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedPath = r.URL.Path
		capturedMethod = r.Method
		capturedAPIKey = r.Header.Get("API-Key")
		capturedBody = nil
		require.NoError(t, json.NewDecoder(r.Body).Decode(&capturedBody))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	client, err := shipengine.NewClient(shipengine.Config{
		Environment:           "sandbox",
		BaseURL:               srv.URL,
		APIKey:                apiKey,
		CarrierIDs:            []string{"se-100", "se-200"},
		Policy:                allowLoopbackPolicy(),
		AllowInsecureLoopback: true,
	})
	require.NoError(t, err)

	// 1. Full request with weight, dimensions, multi-quantity stacking, and signature confirmation.
	res, err := client.Quote(context.Background(), baseQuoteRequest())
	require.NoError(t, err)
	require.Empty(t, res.Options)
	require.Equal(t, http.MethodPost, capturedMethod)
	require.Equal(t, "/v1/rates/estimate", capturedPath)
	require.Equal(t, apiKey, capturedAPIKey)
	require.Equal(t, []any{"se-100", "se-200"}, capturedBody["carrier_ids"])
	require.Equal(t, "US", capturedBody["from_country_code"])
	require.Equal(t, "78756", capturedBody["from_postal_code"])
	require.Equal(t, "Austin", capturedBody["from_city_locality"])
	require.Equal(t, "TX", capturedBody["from_state_province"])
	require.Equal(t, "US", capturedBody["to_country_code"])
	require.Equal(t, "94043", capturedBody["to_postal_code"])
	require.Equal(t, "Mountain View", capturedBody["to_city_locality"])
	require.Equal(t, "CA", capturedBody["to_state_province"])
	require.Equal(t, "signature", capturedBody["confirmation"])

	weight := capturedBody["weight"].(map[string]any)
	require.Equal(t, "gram", weight["unit"])
	require.Equal(t, float64(500), weight["value"]) // 250g * qty 2

	dims := capturedBody["dimensions"].(map[string]any)
	require.Equal(t, "centimeter", dims["unit"])
	require.Equal(t, float64(20), dims["length"]) // 200mm -> 20cm
	require.Equal(t, float64(15), dims["width"])  // 150mm -> 15cm
	require.Equal(t, float64(10), dims["height"]) // 50mm * qty 2 -> 10cm

	// 2. Fallback weight when ShippingSpec is absent; dimensions & confirmation omitted.
	fallbackReq := baseQuoteRequest()
	fallbackReq.Lines = []billing.ShippingQuoteLine{
		{Position: 0, Quantity: 1, Description: "Light item"},
	}
	_, err = client.Quote(context.Background(), fallbackReq)
	require.NoError(t, err)
	weight = capturedBody["weight"].(map[string]any)
	require.Equal(t, "gram", weight["unit"])
	require.Equal(t, float64(shipengine.DefaultWeightGrams), weight["value"])
	_, hasDims := capturedBody["dimensions"]
	require.False(t, hasDims)
	_, hasConf := capturedBody["confirmation"]
	require.False(t, hasConf)

	// 3. Local validation refuses missing origin, bad destination country, and invalid currency.
	noOrigin := baseQuoteRequest()
	noOrigin.Origin = nil
	_, err = client.Quote(context.Background(), noOrigin)
	require.Error(t, err)
	require.True(t, shiphttp.IsNonRetryable(err))

	badDest := baseQuoteRequest()
	badDest.Destination.Country = "USA"
	_, err = client.Quote(context.Background(), badDest)
	require.Error(t, err)
	require.True(t, shiphttp.IsNonRetryable(err))

	badCur := baseQuoteRequest()
	badCur.Currency = "INVALID"
	_, err = client.Quote(context.Background(), badCur)
	require.Error(t, err)
	require.True(t, shiphttp.IsNonRetryable(err))
}

func TestQuoteResponseMappingFeeSummationFilteringAndSorting(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{
				"rate_id": "se-rate-err",
				"carrier_id": "se-100",
				"carrier_code": "ups",
				"carrier_friendly_name": "UPS",
				"service_type": "UPS Ground",
				"service_code": "ups_ground",
				"shipping_amount": {"currency": "usd", "amount": 5.00},
				"validation_status": "error"
			},
			{
				"rate_id": "se-rate-eur",
				"carrier_id": "se-100",
				"carrier_code": "dhl_express",
				"carrier_friendly_name": "DHL",
				"service_type": "Express",
				"service_code": "dhl_express_worldwide",
				"shipping_amount": {"currency": "eur", "amount": 8.00},
				"validation_status": "valid"
			},
			{
				"rate_id": "se-rate-ups-2day",
				"carrier_id": "se-100",
				"carrier_code": "ups",
				"carrier_friendly_name": "UPS",
				"service_type": "UPS 2nd Day Air",
				"service_code": "ups_2nd_day_air",
				"shipping_amount": {"currency": "usd", "amount": 18.25},
				"insurance_amount": {"currency": "usd", "amount": 1.50},
				"confirmation_amount": {"currency": "usd", "amount": 2.75},
				"other_amount": {"currency": "usd", "amount": 0.50},
				"delivery_days": 2,
				"estimated_delivery_date": "2026-12-10T00:00:00Z",
				"guaranteed_service": true,
				"validation_status": "valid"
			},
			{
				"rate_id": "",
				"carrier_id": "se-200",
				"carrier_code": "stamps_com",
				"carrier_friendly_name": "USPS",
				"service_type": "Priority Mail",
				"service_code": "usps_priority_mail",
				"shipping_amount": {"currency": "usd", "amount": 9.95},
				"insurance_amount": {"currency": "usd", "amount": 0.00},
				"confirmation_amount": {"currency": "usd", "amount": 0},
				"other_amount": {"currency": "usd", "amount": "0.05"},
				"delivery_days": 3,
				"estimated_delivery_date": "2026-12-11",
				"guaranteed_service": false,
				"validation_status": "has_warnings"
			},
			{
				"rate_id": "se-rate-fedex-ground",
				"carrier_id": "se-300",
				"carrier_code": "fedex",
				"carrier_friendly_name": "FedEx",
				"service_type": "Ground",
				"service_code": "fedex_ground",
				"shipping_amount": {"currency": "usd", "amount": 10.00},
				"delivery_days": 5,
				"guaranteed_service": false,
				"validation_status": "valid"
			}
		]`))
	}))
	defer srv.Close()

	client, err := shipengine.NewClient(shipengine.Config{
		Environment:           "sandbox",
		BaseURL:               srv.URL,
		APIKey:                "TEST_shipengine_rates_key",
		CarrierIDs:            []string{"se-100", "se-200", "se-300"},
		Policy:                allowLoopbackPolicy(),
		AllowInsecureLoopback: true,
	})
	require.NoError(t, err)

	res, err := client.Quote(context.Background(), baseQuoteRequest())
	require.NoError(t, err)
	require.Len(t, res.Options, 3)

	// Option 0: USPS Priority Mail = $9.95 + $0.05 = $10.00, 3 days (beats FedEx $10.00 5 days on tie-breaker).
	opt0 := res.Options[0]
	require.Equal(t, "shipengine:stamps_com:usps_priority_mail", opt0.OptionID)
	require.Equal(t, "usps_priority_mail", opt0.Code)
	require.Equal(t, "USPS", opt0.Carrier)
	require.Equal(t, "Priority Mail", opt0.Service)
	require.Equal(t, "USPS Priority Mail", opt0.DisplayName)
	require.Equal(t, catalog.Decimal("10"), opt0.Amount)
	require.Equal(t, "se-200:usps_priority_mail", opt0.ProviderRef)
	require.NotNil(t, opt0.DeliveryEstimate)
	require.NotNil(t, opt0.DeliveryEstimate.TransitDaysMin)
	require.Equal(t, 3, *opt0.DeliveryEstimate.TransitDaysMin)
	require.Equal(t, 3, *opt0.DeliveryEstimate.TransitDaysMax)
	require.NotNil(t, opt0.DeliveryEstimate.EstimatedDeliveryMin)
	require.Equal(t, "2026-12-11", *opt0.DeliveryEstimate.EstimatedDeliveryMin)
	require.Equal(t, "2026-12-11", *opt0.DeliveryEstimate.EstimatedDeliveryMax)
	require.False(t, opt0.DeliveryEstimate.Guaranteed)

	// Option 1: FedEx Ground = $10.00, 5 days.
	opt1 := res.Options[1]
	require.Equal(t, "se-rate-fedex-ground", opt1.OptionID)
	require.Equal(t, "fedex_ground", opt1.Code)
	require.Equal(t, "FedEx", opt1.Carrier)
	require.Equal(t, "Ground", opt1.Service)
	require.Equal(t, "FedEx Ground", opt1.DisplayName)
	require.Equal(t, catalog.Decimal("10"), opt1.Amount)
	require.Equal(t, "se-rate-fedex-ground", opt1.ProviderRef)
	require.NotNil(t, opt1.DeliveryEstimate)
	require.Equal(t, 5, *opt1.DeliveryEstimate.TransitDaysMin)
	require.Nil(t, opt1.DeliveryEstimate.EstimatedDeliveryMin)

	// Option 2: UPS 2nd Day Air = $18.25 + $1.50 + $2.75 + $0.50 = $23.00, 2 days, guaranteed.
	opt2 := res.Options[2]
	require.Equal(t, "se-rate-ups-2day", opt2.OptionID)
	require.Equal(t, "ups_2nd_day_air", opt2.Code)
	require.Equal(t, "UPS", opt2.Carrier)
	require.Equal(t, "UPS 2nd Day Air", opt2.Service)
	require.Equal(t, "UPS 2nd Day Air", opt2.DisplayName) // no redundant "UPS UPS 2nd Day Air"
	require.Equal(t, catalog.Decimal("23"), opt2.Amount)
	require.Equal(t, "se-rate-ups-2day", opt2.ProviderRef)
	require.NotNil(t, opt2.DeliveryEstimate)
	require.Equal(t, 2, *opt2.DeliveryEstimate.TransitDaysMin)
	require.Equal(t, 2, *opt2.DeliveryEstimate.TransitDaysMax)
	require.Equal(t, "2026-12-10", *opt2.DeliveryEstimate.EstimatedDeliveryMin)
	require.Equal(t, "2026-12-10", *opt2.DeliveryEstimate.EstimatedDeliveryMax)
	require.True(t, opt2.DeliveryEstimate.Guaranteed)

	// End-to-end compatibility check with internal/modules/shipping.Calculate.
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	sampleReq := baseQuoteRequest()
	calc, err := shipping.Calculate(context.Background(), nil, nil, billing.ShippingSettings{
		Mode:             billing.ShippingModeExternal,
		FallbackOnError:  billing.ShippingFallbackFailClosed,
		DefaultSelection: billing.ShippingDefaultCheapest,
		OriginAddress:    sampleReq.Origin,
	}, client, shipping.Input{
		MerchantID:  uuid.New(),
		Currency:    "USD",
		Destination: &sampleReq.Destination,
		Subtotal:    49_990_000,
		Now:         now,
		Lines: []shipping.LineInput{
			{
				Position:        0,
				ProductID:       uuid.New(),
				ShippingProfile: "physical",
				Description:     "Widget",
				Quantity:        1,
				Amount:          49_990_000,
			},
		},
	})
	require.NoError(t, err)
	require.True(t, calc.RequiresShipping)
	require.Equal(t, billing.ShippingProviderExternal, calc.Provider)
	require.Len(t, calc.Options, 3)
	require.NotNil(t, calc.Selected)
	require.Equal(t, opt0.OptionID, calc.Selected.OptionID)
	require.Equal(t, int64(10_000_000), calc.ShippingAmount)
}

func TestQuoteZeroDecimalCurrencyAndDuplicateRateIDDisambiguation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{
				"rate_id": "se-dup",
				"carrier_code": "jp_post",
				"carrier_friendly_name": "Japan Post",
				"service_type": "EMS",
				"service_code": "ems",
				"shipping_amount": {"currency": "jpy", "amount": 1200},
				"other_amount": {"currency": "jpy", "amount": 300},
				"validation_status": "valid"
			},
			{
				"rate_id": "se-dup",
				"carrier_code": "jp_post",
				"carrier_friendly_name": "Japan Post",
				"service_type": "Parcel",
				"service_code": "parcel",
				"shipping_amount": {"currency": "jpy", "amount": 1500},
				"validation_status": "valid"
			}
		]`))
	}))
	defer srv.Close()

	client, err := shipengine.NewClient(shipengine.Config{
		Environment:           "sandbox",
		BaseURL:               srv.URL,
		APIKey:                "TEST_shipengine_jpy_key",
		CarrierIDs:            []string{"se-jp-1"},
		Policy:                allowLoopbackPolicy(),
		AllowInsecureLoopback: true,
	})
	require.NoError(t, err)

	req := baseQuoteRequest()
	req.Currency = "JPY"
	res, err := client.Quote(context.Background(), req)
	require.NoError(t, err)
	require.Len(t, res.Options, 2)
	require.Equal(t, catalog.Decimal("1500"), res.Options[0].Amount)
	require.Equal(t, catalog.Decimal("1500"), res.Options[1].Amount)
	require.NotEqual(t, res.Options[0].OptionID, res.Options[1].OptionID)
	require.Equal(t, "se-dup", res.Options[0].OptionID)
	require.Equal(t, "se-dup:2", res.Options[1].OptionID)
}

func TestQuoteErrorClassificationAndZeroSecretLeak(t *testing.T) {
	const secretKey = "TEST_shipengine_super_secret_987654"

	var statusCode atomic.Int32
	var respBody atomic.Value
	var retryAfter atomic.Value
	var attempts atomic.Int32

	respBody.Store(`{}`)
	retryAfter.Store("")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		if ra, _ := retryAfter.Load().(string); ra != "" {
			w.Header().Set("Retry-After", ra)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(int(statusCode.Load()))
		body, _ := respBody.Load().(string)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	client, err := shipengine.NewClient(shipengine.Config{
		Environment:           "sandbox",
		BaseURL:               srv.URL,
		APIKey:                secretKey,
		CarrierIDs:            []string{"se-100"},
		MaxRetries:            2,
		RetryBaseDelay:        time.Millisecond,
		Policy:                allowLoopbackPolicy(),
		AllowInsecureLoopback: true,
	})
	require.NoError(t, err)

	// 401 Unauthorized echoing raw secret -> non-retryable, single attempt, zero secret leak.
	attempts.Store(0)
	statusCode.Store(http.StatusUnauthorized)
	respBody.Store(`{"errors":[{"error_code":"unauthorized","message":"rejected ` + secretKey + `"}]}`)
	_, err = client.Quote(context.Background(), baseQuoteRequest())
	require.Error(t, err)
	require.Equal(t, int32(1), attempts.Load())
	require.True(t, shiphttp.IsNonRetryable(err))
	require.False(t, shiphttp.IsRetryable(err))
	require.NotContains(t, err.Error(), secretKey)
	var se *shiphttp.Error
	require.ErrorAs(t, err, &se)
	require.Equal(t, http.StatusUnauthorized, se.StatusCode)
	require.Equal(t, "unauthorized", se.Code)
	require.NotContains(t, se.Message, secretKey)

	// 403 Forbidden with empty error body -> non-retryable, fallback code "forbidden".
	attempts.Store(0)
	statusCode.Store(http.StatusForbidden)
	respBody.Store(``)
	_, err = client.Quote(context.Background(), baseQuoteRequest())
	require.Error(t, err)
	require.Equal(t, int32(1), attempts.Load())
	require.True(t, shiphttp.IsNonRetryable(err))
	require.ErrorAs(t, err, &se)
	require.Equal(t, "forbidden", se.Code)

	// 429 Too Many Requests with long Retry-After -> fails fast, retryable, RetryAfter preserved.
	attempts.Store(0)
	statusCode.Store(http.StatusTooManyRequests)
	retryAfter.Store("10")
	respBody.Store(`{"errors":[{"message":"rate limit hit for ` + secretKey + `"}]}`)
	_, err = client.Quote(context.Background(), baseQuoteRequest())
	require.Error(t, err)
	require.Equal(t, int32(1), attempts.Load())
	require.True(t, shiphttp.IsRetryable(err))
	require.ErrorAs(t, err, &se)
	require.Equal(t, http.StatusTooManyRequests, se.StatusCode)
	require.Equal(t, "rate_limited", se.Code)
	require.Equal(t, 10*time.Second, se.RetryAfter)
	require.NotContains(t, se.Message, secretKey)

	// 503 Service Unavailable -> bounded retries (3 attempts), retryable, fallback code "upstream_error".
	attempts.Store(0)
	statusCode.Store(http.StatusServiceUnavailable)
	retryAfter.Store("")
	respBody.Store(`{}`)
	_, err = client.Quote(context.Background(), baseQuoteRequest())
	require.Error(t, err)
	require.Equal(t, int32(3), attempts.Load())
	require.True(t, shiphttp.IsRetryable(err))
	require.ErrorAs(t, err, &se)
	require.Equal(t, "upstream_error", se.Code)

	// Negative rate amount -> non-retryable invalid_response.
	attempts.Store(0)
	statusCode.Store(http.StatusOK)
	respBody.Store(`[{"rate_id":"se-neg","service_code":"ground","shipping_amount":{"currency":"usd","amount":-5.00},"validation_status":"valid"}]`)
	_, err = client.Quote(context.Background(), baseQuoteRequest())
	require.Error(t, err)
	require.True(t, shiphttp.IsNonRetryable(err))
	require.ErrorAs(t, err, &se)
	require.Equal(t, "invalid_response", se.Code)
	require.True(t, strings.Contains(se.Message, "negative"))
}
