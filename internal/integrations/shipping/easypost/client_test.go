package easypost_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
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
	"github.com/open-rails/openrails/internal/integrations/shipping/easypost"
	"github.com/open-rails/openrails/internal/integrations/shipping/shiphttp"
	"github.com/open-rails/openrails/internal/shared/httpx"
)

func allowLoopbackPolicy() httpx.Policy {
	return httpx.Policy{Allow: func(ip net.IP) bool { return ip != nil && ip.IsLoopback() }}
}

func intPtr(v int) *int { return &v }

func TestValidateAPIKeyAndEnvironmentAlignment(t *testing.T) {
	require.NoError(t, easypost.ValidateAPIKey("live", "EZAK0123456789abcdef"))
	require.NoError(t, easypost.ValidateAPIKey("", "EZAK0123456789abcdef"))
	require.NoError(t, easypost.ValidateAPIKey("test", "EZTK0123456789abcdef"))

	const liveSecret = "EZAK_super_secret_live_99999"
	const testSecret = "EZTK_super_secret_test_88888"

	cases := []struct {
		name string
		env  string
		key  string
		leak string
	}{
		{"empty_key", "live", "", ""},
		{"whitespace_key", "test", "   ", ""},
		{"prefix_only_live", "live", "EZAK", ""},
		{"prefix_only_test", "test", "EZTK", ""},
		{"test_key_in_live", "live", testSecret, testSecret},
		{"live_key_in_test", "test", liveSecret, liveSecret},
		{"unknown_prefix_live", "live", "sk_live_not_easypost", "sk_live_not_easypost"},
		{"control_char", "test", "EZTK1234\n5678", "EZTK1234"},
		{"colon_in_key", "test", "EZTK1234:password", "password"},
		{"unsupported_env", "sandbox", testSecret, testSecret},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := easypost.ValidateAPIKey(tc.env, tc.key)
			require.Error(t, err)
			if tc.leak != "" {
				require.NotContains(t, err.Error(), tc.leak)
			}
		})
	}
}

func TestParseAndValidateCarrierAccounts(t *testing.T) {
	got, err := easypost.ParseCarrierAccounts("")
	require.NoError(t, err)
	require.Nil(t, got)

	got, err = easypost.ParseCarrierAccounts("   ")
	require.NoError(t, err)
	require.Nil(t, got)

	got, err = easypost.ParseCarrierAccounts("ca_usps_1, ca_ups_2 , ca_usps_1")
	require.NoError(t, err)
	require.Equal(t, []string{"ca_usps_1", "ca_ups_2"}, got)

	for _, bad := range []string{
		",",
		"ca_usps_1,,ca_ups_2",
		"USPS",
		"ca_",
		"ca_bad space",
		"ca_bad\x00id",
	} {
		_, err := easypost.ParseCarrierAccounts(bad)
		require.Error(t, err, "expected %q to fail", bad)
	}

	tooMany := make([]string, 51)
	for i := range tooMany {
		tooMany[i] = "ca_acc_" + strings.Repeat("a", 4)
	}
	_, err = easypost.ValidateCarrierAccounts(tooMany)
	require.Error(t, err)
}

func TestQuoteSuccessParcelMappingCurrencyFilteringAndDeterministicSorting(t *testing.T) {
	const testKey = "EZTK_test_key_0123456789abcdef"
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte(testKey+":"))

	var capturedBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "/v2/shipments", r.URL.Path)
		require.Equal(t, wantAuth, r.Header.Get("Authorization"))
		require.Equal(t, "application/json", r.Header.Get("Content-Type"))
		require.Equal(t, "application/json", r.Header.Get("Accept"))

		require.NoError(t, json.NewDecoder(r.Body).Decode(&capturedBody))

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id": "shp_1234567890",
			"mode": "test",
			"rates": [
				{
					"id": "rate_fedex_2day",
					"carrier": "FedEx",
					"service": "FEDEX_2_DAY",
					"rate": "19.95",
					"currency": "USD",
					"delivery_days": 2,
					"est_delivery_days": 3,
					"delivery_date": "2026-12-11T00:00:00Z",
					"delivery_date_guaranteed": true
				},
				{
					"id": "rate_cad_ignored",
					"carrier": "CanadaPost",
					"service": "RegularParcel",
					"rate": "5.00",
					"currency": "CAD",
					"delivery_days": 4
				},
				{
					"id": "rate_ups_b",
					"carrier": "UPS",
					"service": "Ground",
					"rate": "7.50",
					"currency": "usd",
					"delivery_days": 5,
					"est_delivery_days": 5,
					"delivery_date": null,
					"delivery_date_guaranteed": false
				},
				{
					"id": "rate_usps_a",
					"carrier": "USPS",
					"service": "Priority",
					"rate": "7.50",
					"currency": "USD",
					"est_delivery_days": 2,
					"delivery_date": "2026-12-10",
					"delivery_date_guaranteed": false
				},
				{
					"id": "rate_usps_a",
					"carrier": "USPS",
					"service": "Priority",
					"rate": "99.00",
					"currency": "USD"
				},
				{
					"id": "rate_economy_nodate",
					"carrier": "DHL eCommerce",
					"service": "Parcel Ground",
					"rate": "4.00",
					"currency": "USD"
				}
			]
		}`))
	}))
	defer srv.Close()

	client, err := easypost.New(easypost.Config{
		Environment:           "test",
		APIKey:                testKey,
		BaseURL:               srv.URL,
		CarrierAccounts:       []string{"ca_usps_1", "ca_ups_2"},
		Policy:                allowLoopbackPolicy(),
		AllowInsecureLoopback: true,
	})
	require.NoError(t, err)

	res, err := client.Quote(context.Background(), billing.ShippingQuoteRequest{
		MerchantID: billing.MerchantID(uuid.New()),
		Currency:   "USD",
		Origin: &billing.ShippingAddress{
			RecipientName: "Acme Warehouse",
			Line1:         "417 Montgomery St",
			Line2:         "Floor 5",
			City:          "San Francisco",
			State:         "CA",
			PostalCode:    "94104",
			Country:       "us",
			Phone:         "415-555-0100",
		},
		Destination: billing.ShippingAddress{
			RecipientName: "Jane Buyer",
			Line1:         "388 Townsend St",
			City:          "San Francisco",
			State:         "CA",
			PostalCode:    "94107",
			Country:       "US",
		},
		Lines: []billing.ShippingQuoteLine{
			{
				Position:        0,
				ShippingProfile: "physical",
				Quantity:        2,
				ShippingSpec: &catalog.ShippingSpec{
					WeightGrams:       intPtr(500), // 2 * 500g = 1000g -> 35.27 oz
					LengthMM:          intPtr(254), // 10.0 in
					WidthMM:           intPtr(127), // 5.0 in
					HeightMM:          intPtr(51),  // 2.01 in * 2 = 4.02 in
					RequiresSignature: true,
				},
			},
			{
				Position:        1,
				ShippingProfile: "physical",
				Quantity:        1,
				ShippingSpec: &catalog.ShippingSpec{
					WeightGrams: intPtr(283), // ~9.98 oz -> total ~45.26 oz
					LengthMM:    intPtr(305), // 12.01 in (new max length)
					WidthMM:     intPtr(102), // 4.02 in (max stays 5.0)
					HeightMM:    intPtr(25),  // ~0.98 in -> total height ~5.0 in
				},
			},
		},
	})
	require.NoError(t, err)

	// Verify outbound EasyPost shipment payload.
	shipment := capturedBody["shipment"].(map[string]any)
	fromAddr := shipment["from_address"].(map[string]any)
	require.Equal(t, "US", fromAddr["country"])
	require.Equal(t, "417 Montgomery St", fromAddr["street1"])
	require.Equal(t, "Floor 5", fromAddr["street2"])
	require.Equal(t, "94104", fromAddr["zip"])

	toAddr := shipment["to_address"].(map[string]any)
	require.Equal(t, "US", toAddr["country"])
	require.Equal(t, "388 Townsend St", toAddr["street1"])

	parcel := shipment["parcel"].(map[string]any)
	require.InDelta(t, 45.26, parcel["weight"].(float64), 0.02)
	require.InDelta(t, 12.01, parcel["length"].(float64), 0.02)
	require.InDelta(t, 5.0, parcel["width"].(float64), 0.02)
	require.InDelta(t, 5.0, parcel["height"].(float64), 0.05)

	accounts := shipment["carrier_accounts"].([]any)
	require.Len(t, accounts, 2)
	require.Equal(t, "ca_usps_1", accounts[0].(map[string]any)["id"])
	require.Equal(t, "ca_ups_2", accounts[1].(map[string]any)["id"])

	opts := shipment["options"].(map[string]any)
	require.Equal(t, "USD", opts["currency"])
	require.Equal(t, "SIGNATURE", opts["delivery_confirmation"])

	// Verify response filtering, deduplication, deterministic sorting (price asc, ID asc), and delivery mapping.
	require.Equal(t, "shp_1234567890", res.QuoteID)
	require.Len(t, res.Options, 4)

	// 0: cheapest ($4.00 -> "4") with no delivery metadata.
	require.Equal(t, "rate_economy_nodate", res.Options[0].OptionID)
	require.Equal(t, catalog.Decimal("4"), res.Options[0].Amount)
	require.Equal(t, "dhl_ecommerce_parcel_ground", res.Options[0].Code)
	require.Equal(t, "DHL eCommerce Parcel Ground", res.Options[0].DisplayName)
	require.Equal(t, "DHL eCommerce", res.Options[0].Carrier)
	require.Equal(t, "Parcel Ground", res.Options[0].Service)
	require.Equal(t, "rate_economy_nodate", res.Options[0].ProviderRef)
	require.Nil(t, res.Options[0].DeliveryEstimate)

	// 1 & 2: tied at $7.50 -> sorted by ID: rate_ups_b < rate_usps_a.
	require.Equal(t, "rate_ups_b", res.Options[1].OptionID)
	require.Equal(t, catalog.Decimal("7.5"), res.Options[1].Amount)
	require.Equal(t, "ups_ground", res.Options[1].Code)
	require.Equal(t, "UPS Ground", res.Options[1].DisplayName)
	require.NotNil(t, res.Options[1].DeliveryEstimate)
	require.Equal(t, 5, *res.Options[1].DeliveryEstimate.TransitDaysMin)
	require.Equal(t, 5, *res.Options[1].DeliveryEstimate.TransitDaysMax)
	require.Nil(t, res.Options[1].DeliveryEstimate.EstimatedDeliveryMin)
	require.False(t, res.Options[1].DeliveryEstimate.Guaranteed)

	require.Equal(t, "rate_usps_a", res.Options[2].OptionID)
	require.Equal(t, catalog.Decimal("7.5"), res.Options[2].Amount)
	require.Equal(t, "usps_priority", res.Options[2].Code)
	require.Equal(t, "USPS Priority", res.Options[2].DisplayName)
	require.NotNil(t, res.Options[2].DeliveryEstimate)
	require.Equal(t, 2, *res.Options[2].DeliveryEstimate.TransitDaysMin)
	require.Equal(t, 2, *res.Options[2].DeliveryEstimate.TransitDaysMax)
	require.Equal(t, "2026-12-10", *res.Options[2].DeliveryEstimate.EstimatedDeliveryMin)
	require.Equal(t, "2026-12-10", *res.Options[2].DeliveryEstimate.EstimatedDeliveryMax)
	require.False(t, res.Options[2].DeliveryEstimate.Guaranteed)

	// 3: FedEx 2Day ($19.95), guaranteed, range 2..3 days, no duplicated carrier slug.
	require.Equal(t, "rate_fedex_2day", res.Options[3].OptionID)
	require.Equal(t, catalog.Decimal("19.95"), res.Options[3].Amount)
	require.Equal(t, "fedex_2_day", res.Options[3].Code)
	require.NotNil(t, res.Options[3].DeliveryEstimate)
	require.Equal(t, 2, *res.Options[3].DeliveryEstimate.TransitDaysMin)
	require.Equal(t, 3, *res.Options[3].DeliveryEstimate.TransitDaysMax)
	require.Equal(t, "2026-12-11", *res.Options[3].DeliveryEstimate.EstimatedDeliveryMin)
	require.Equal(t, "2026-12-11", *res.Options[3].DeliveryEstimate.EstimatedDeliveryMax)
	require.True(t, res.Options[3].DeliveryEstimate.Guaranteed)
}

func TestQuoteFallbackParcelDefaultsAndOriginValidation(t *testing.T) {
	var seenParcel map[string]any
	var seenFrom map[string]any
	var seenOptions any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		shipment := body["shipment"].(map[string]any)
		seenParcel = shipment["parcel"].(map[string]any)
		seenFrom = shipment["from_address"].(map[string]any)
		seenOptions = shipment["options"]
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"shp_fallback","rates":[]}`))
	}))
	defer srv.Close()

	// Client with configured OriginAddress fallback.
	clientWithOrigin, err := easypost.New(easypost.Config{
		Environment: "test",
		APIKey:      "EZTK_fallback_0123456789",
		BaseURL:     srv.URL,
		OriginAddress: &billing.ShippingAddress{
			Line1:      "100 Default Way",
			City:       "Denver",
			State:      "CO",
			PostalCode: "80202",
			Country:    "US",
		},
		Policy:                allowLoopbackPolicy(),
		AllowInsecureLoopback: true,
	})
	require.NoError(t, err)

	res, err := clientWithOrigin.Quote(context.Background(), billing.ShippingQuoteRequest{
		Currency: "USD",
		Destination: billing.ShippingAddress{
			Line1:      "1 Infinite Loop",
			City:       "Cupertino",
			State:      "CA",
			PostalCode: "95014",
			Country:    "US",
		},
		Lines: []billing.ShippingQuoteLine{
			{Position: 0, Quantity: 2}, // Nil ShippingSpec -> safe defaults
		},
	})
	require.NoError(t, err)
	require.Equal(t, "shp_fallback", res.QuoteID)
	require.Empty(t, res.Options)
	require.Equal(t, "100 Default Way", seenFrom["street1"])
	require.Equal(t, easypost.DefaultUnitWeightOz*2, seenParcel["weight"])
	require.Equal(t, easypost.DefaultLengthInches, seenParcel["length"])
	require.Equal(t, easypost.DefaultWidthInches, seenParcel["width"])
	require.Equal(t, easypost.DefaultHeightInches*2, seenParcel["height"])
	require.Equal(t, map[string]any{"currency": "USD"}, seenOptions)

	// Client without origin refuses quote with non-retryable error before hitting network.
	clientNoOrigin, err := easypost.New(easypost.Config{
		Environment:           "test",
		APIKey:                "EZTK_noorigin_0123456789",
		BaseURL:               srv.URL,
		Policy:                allowLoopbackPolicy(),
		AllowInsecureLoopback: true,
	})
	require.NoError(t, err)

	_, err = clientNoOrigin.Quote(context.Background(), billing.ShippingQuoteRequest{
		Currency:    "USD",
		Destination: billing.ShippingAddress{Country: "US"},
	})
	require.Error(t, err)
	require.True(t, shiphttp.IsNonRetryable(err))

	// Missing destination country is also refused before hitting network.
	_, err = clientWithOrigin.Quote(context.Background(), billing.ShippingQuoteRequest{
		Currency: "USD",
	})
	require.Error(t, err)
	require.True(t, shiphttp.IsNonRetryable(err))
}

func TestQuoteErrorClassificationRetriesAndZeroSecretLeakage(t *testing.T) {
	const secretKey = "EZTK_super_secret_do_not_leak_999"
	basicTok := base64.StdEncoding.EncodeToString([]byte(secretKey + ":"))

	var status atomic.Int32
	var respBody atomic.Value
	var retryAfter atomic.Value
	var hits atomic.Int32
	var succeedAfter atomic.Int32

	respBody.Store(`{"id":"shp_ok","rates":[{"id":"rate_1","carrier":"USPS","service":"GroundAdvantage","rate":"5.25","currency":"USD"}]}`)
	retryAfter.Store("")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if ra, _ := retryAfter.Load().(string); ra != "" {
			w.Header().Set("Retry-After", ra)
		}
		if sa := succeedAfter.Load(); sa > 0 && n >= sa {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"shp_recovered","rates":[{"id":"rate_ok","carrier":"USPS","service":"Priority","rate":"8.10","currency":"USD"}]}`))
			return
		}
		w.WriteHeader(int(status.Load()))
		body, _ := respBody.Load().(string)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	client, err := easypost.New(easypost.Config{
		Environment:           "test",
		APIKey:                secretKey,
		BaseURL:               srv.URL,
		MaxRetries:            2,
		RetryBaseDelay:        time.Millisecond,
		Policy:                allowLoopbackPolicy(),
		AllowInsecureLoopback: true,
	})
	require.NoError(t, err)

	req := billing.ShippingQuoteRequest{
		Currency: "USD",
		Origin: &billing.ShippingAddress{
			Line1:      "1 Origin St",
			City:       "San Francisco",
			State:      "CA",
			PostalCode: "94104",
			Country:    "US",
		},
		Destination: billing.ShippingAddress{
			Line1:      "2 Dest St",
			City:       "New York",
			State:      "NY",
			PostalCode: "10001",
			Country:    "US",
		},
		Lines: []billing.ShippingQuoteLine{{Position: 0, Quantity: 1}},
	}

	// 401 Unauthorized echoing API key and Basic token -> non-retryable, zero retries, zero secret leak.
	hits.Store(0)
	succeedAfter.Store(0)
	status.Store(http.StatusUnauthorized)
	retryAfter.Store("")
	respBody.Store(`{"error":{"code":"APIKEY.INACTIVE","message":"Invalid credential ` + secretKey + ` (` + basicTok + `)"}}`)
	_, err = client.Quote(context.Background(), req)
	require.Error(t, err)
	require.Equal(t, int32(1), hits.Load())
	require.True(t, shiphttp.IsNonRetryable(err))
	require.False(t, shiphttp.IsRetryable(err))
	var se *shiphttp.Error
	require.ErrorAs(t, err, &se)
	require.Equal(t, http.StatusUnauthorized, se.StatusCode)
	require.NotContains(t, err.Error(), secretKey)
	require.NotContains(t, err.Error(), basicTok)
	require.NotContains(t, se.Message, secretKey)
	require.NotContains(t, se.Message, basicTok)

	// 429 Too Many Requests with long Retry-After -> retryable, fails fast (1 attempt), RetryAfter preserved.
	hits.Store(0)
	status.Store(http.StatusTooManyRequests)
	retryAfter.Store("15")
	respBody.Store(`{"error":{"code":"RATE_LIMITED","message":"Too many requests"}}`)
	_, err = client.Quote(context.Background(), req)
	require.Error(t, err)
	require.Equal(t, int32(1), hits.Load())
	require.True(t, shiphttp.IsRetryable(err))
	require.ErrorAs(t, err, &se)
	require.Equal(t, http.StatusTooManyRequests, se.StatusCode)
	require.Equal(t, 15*time.Second, se.RetryAfter)

	// Transient 503 followed by 200 OK -> automatically retried and succeeds.
	hits.Store(0)
	status.Store(http.StatusServiceUnavailable)
	retryAfter.Store("")
	succeedAfter.Store(2)
	respBody.Store(`{"error":{"code":"SERVICE_UNAVAILABLE","message":"Try again"}}`)
	res, err := client.Quote(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, int32(2), hits.Load())
	require.Equal(t, "shp_recovered", res.QuoteID)
	require.Len(t, res.Options, 1)
	require.Equal(t, catalog.Decimal("8.1"), res.Options[0].Amount)

	// Persistent 500 -> retries exhausted, classified as retryable.
	hits.Store(0)
	succeedAfter.Store(0)
	status.Store(http.StatusInternalServerError)
	respBody.Store(`{"error":{"code":"INTERNAL_ERROR","message":"boom"}}`)
	_, err = client.Quote(context.Background(), req)
	require.Error(t, err)
	require.Equal(t, int32(3), hits.Load()) // 1 initial + 2 retries
	require.True(t, shiphttp.IsRetryable(err))

	// Malformed negative rate in 200 OK -> non-retryable invalid_rate_amount.
	hits.Store(0)
	status.Store(http.StatusOK)
	respBody.Store(`{"id":"shp_bad","rates":[{"id":"rate_bad","carrier":"USPS","service":"Priority","rate":"-4.00","currency":"USD"}]}`)
	_, err = client.Quote(context.Background(), req)
	require.Error(t, err)
	require.True(t, shiphttp.IsNonRetryable(err))
	require.True(t, errors.As(err, &se))
	require.Equal(t, "invalid_rate_amount", se.Code)

	// Default strict SSRF policy refuses insecure HTTP / loopback base URLs.
	_, err = easypost.New(easypost.Config{
		Environment: "test",
		APIKey:      secretKey,
		BaseURL:     srv.URL,
	})
	require.Error(t, err)
}
