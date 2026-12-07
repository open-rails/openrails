package shippo

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/integrations/shipping/shiphttp"
	"github.com/open-rails/openrails/internal/shared/httpx"
)

func allowLoopbackPolicy() httpx.Policy {
	return httpx.Policy{Allow: func(ip net.IP) bool { return ip != nil && ip.IsLoopback() }}
}

func intPtr(v int) *int { return &v }

func sampleOrigin() *billing.ShippingAddress {
	return &billing.ShippingAddress{
		RecipientName: "Warehouse A",
		Line1:         "215 Clayton St.",
		Line2:         "Suite 100",
		City:          "San Francisco",
		State:         "CA",
		PostalCode:    "94117",
		Country:       "us",
		Phone:         "+14155550100",
	}
}

func sampleDestination() billing.ShippingAddress {
	return billing.ShippingAddress{
		RecipientName: "Ada Lovelace",
		Line1:         "965 Mission St.",
		City:          "San Francisco",
		State:         "CA",
		PostalCode:    "94103",
		Country:       "US",
		Phone:         "+14155550199",
	}
}

func TestValidateAPIKeyAndCarrierAccounts(t *testing.T) {
	liveKey := "shippo_live_secret_987654321"
	testKey := "shippo_test_secret_123456789"
	bogusKey := "raw_secret_token_xyz"

	cases := []struct {
		name    string
		env     string
		key     string
		wantErr bool
	}{
		{"live with live key", "live", liveKey, false},
		{"default env with live key", "", liveKey, false},
		{"test with test key", "test", testKey, false},
		{"live with test key refused", "live", testKey, true},
		{"test with live key refused", "test", liveKey, true},
		{"live with bogus key refused", "live", bogusKey, true},
		{"bare live prefix refused", "live", KeyPrefixLive, true},
		{"bare test prefix refused", "test", KeyPrefixTest, true},
		{"empty key refused", "live", "", true},
		{"control char key refused", "test", testKey + "\r\n", true},
		{"unsupported env refused", "sandbox", testKey, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateAPIKey(tc.env, tc.key)
			if tc.wantErr {
				require.Error(t, err)
				if tc.key != "" && tc.key != KeyPrefixLive && tc.key != KeyPrefixTest {
					require.NotContains(t, err.Error(), tc.key, "error must never echo secret")
				}
			} else {
				require.NoError(t, err)
			}
		})
	}

	// NewClient refuses mismatched prefix without leaking secret.
	_, err := NewClient(Config{
		APIKey:      testKey,
		Environment: "live",
	})
	require.Error(t, err)
	require.NotContains(t, err.Error(), testKey)

	// NewClient refuses non-HTTPS / SSRF base URL under strict policy.
	_, err = NewClient(Config{
		APIKey:      testKey,
		Environment: "test",
		BaseURL:     "http://127.0.0.1:8080",
	})
	require.Error(t, err)

	// Carrier accounts parsing and validation.
	accts, err := ParseCarrierAccounts("  ")
	require.NoError(t, err)
	require.Nil(t, accts)

	accts, err = ParseCarrierAccounts("ca_usps_1, ca_ups_2 , ca_usps_1")
	require.NoError(t, err)
	require.Equal(t, []string{"ca_usps_1", "ca_ups_2"}, accts)

	for _, bad := range []string{",", "ca_1,,ca_2", "ca 1", "ca_1\n", strings.Repeat("a", 129)} {
		_, err = ParseCarrierAccounts(bad)
		require.Error(t, err, "expected %q to be refused", bad)
	}

	tooMany := make([]string, MaxCarrierAccounts+1)
	for i := range tooMany {
		tooMany[i] = "ca_" + strconv.Itoa(i)
	}
	_, err = ValidateCarrierAccounts(tooMany)
	require.Error(t, err)
}

func TestQuoteMapsShipmentRatesDeliveryAndSortsDeterministically(t *testing.T) {
	const apiKey = "shippo_test_quote_flow_abc123"
	// Friday 2026-12-04: +1 business day = Mon 2026-12-07, +2 business days = Tue 2026-12-08, +5 business days = Fri 2026-12-11
	fixedNow := time.Date(2026, 12, 4, 15, 30, 0, 0, time.UTC)

	var gotAuth string
	var gotReq shipmentRequest
	var rawBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "/shipments/", r.URL.Path)
		gotAuth = r.Header.Get("Authorization")
		var buf json.RawMessage
		require.NoError(t, json.NewDecoder(r.Body).Decode(&buf))
		require.NoError(t, json.Unmarshal(buf, &gotReq))
		require.NoError(t, json.Unmarshal(buf, &rawBody))

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"object_id": "ship_obj_001",
			"status":    "SUCCESS",
			"rates": []map[string]any{
				{
					"object_id":      "rate_ups_2day",
					"provider":       "UPS",
					"servicelevel":   map[string]any{"name": "UPS 2nd Day Air", "token": "ups_second_day_air"},
					"amount":         "18.50",
					"currency":       "USD",
					"estimated_days": 2,
					"duration_terms": "Delivery within 2 business days.",
					"attributes":     []string{"FASTEST"},
				},
				{
					"object_id":      "rate_eur_only",
					"provider":       "DHL Express",
					"servicelevel":   map[string]any{"name": "Worldwide", "token": "dhl_express_worldwide"},
					"amount":         "14.00",
					"currency":       "EUR",
					"estimated_days": 3,
				},
				{
					"object_id":      "rate_usps_ground",
					"provider":       "USPS",
					"servicelevel":   map[string]any{"name": "Ground Advantage", "token": "usps_ground_advantage"},
					"amount":         "9.99",
					"currency":       "usd", // case-insensitive currency match
					"estimated_days": 5,
					"duration_terms": "Delivery in 2 to 5 business days.",
					"attributes":     []string{"CHEAPEST"},
				},
				{
					"object_id":      "rate_fedex_priority",
					"provider":       "FedEx",
					"servicelevel":   map[string]any{"name": "Priority Overnight", "token": ""},
					"amount":         "10.00",
					"currency":       "USD",
					"estimated_days": 1,
					"duration_terms": "Next business day morning.",
				},
				{
					"object_id":      "rate_usps_priority",
					"provider":       "USPS",
					"servicelevel":   map[string]any{"name": "Priority Mail", "token": "usps_priority"},
					"amount":         "10.00",
					"currency":       "USD",
					"estimated_days": 2,
					"duration_terms": "1-3 business days.",
				},
				{
					"object_id":      "rate_usps_priority", // duplicate object_id skipped
					"provider":       "USPS",
					"servicelevel":   map[string]any{"name": "Priority Mail", "token": "usps_priority"},
					"amount":         "10.00",
					"currency":       "USD",
					"estimated_days": 2,
				},
				{
					"object_id":      "rate_local_usd",
					"provider":       "Canada Post",
					"servicelevel":   map[string]any{"name": "Tracked Packet", "token": "canada_post_tracked_packet"},
					"amount":         "16.00",
					"currency":       "CAD",
					"amount_local":   "11.75",
					"currency_local": "USD",
					"estimated_days": nil,
				},
				{
					"object_id":      "rate_invalid_neg",
					"provider":       "BadCarrier",
					"servicelevel":   map[string]any{"name": "Negative", "token": "bad_neg"},
					"amount":         "-5.00",
					"currency":       "USD",
					"estimated_days": 1,
				},
			},
		})
	}))
	defer srv.Close()

	client, err := NewClient(Config{
		APIKey:                apiKey,
		Environment:           "test",
		CarrierAccounts:       []string{"ca_usps_1", "ca_ups_2"},
		BaseURL:               srv.URL,
		Policy:                allowLoopbackPolicy(),
		AllowInsecureLoopback: true,
		Now:                   func() time.Time { return fixedNow },
	})
	require.NoError(t, err)

	res, err := client.Quote(context.Background(), billing.ShippingQuoteRequest{
		MerchantID:  billing.MerchantID(uuid.New()),
		Currency:    catalog.Currency("USD"),
		Origin:      sampleOrigin(),
		Destination: sampleDestination(),
		Lines: []billing.ShippingQuoteLine{
			{
				Position:        0,
				Quantity:        2,
				ShippingProfile: "standard",
				ShippingSpec: &catalog.ShippingSpec{
					WeightGrams:       intPtr(450),
					LengthMM:          intPtr(205),
					WidthMM:           intPtr(150),
					HeightMM:          intPtr(40),
					RequiresSignature: true,
				},
			},
			{
				Position:        1,
				Quantity:        1,
				ShippingProfile: "standard",
				ShippingSpec: &catalog.ShippingSpec{
					WeightGrams: intPtr(300),
					LengthMM:    intPtr(180),
					WidthMM:     intPtr(165),
					HeightMM:    intPtr(25),
				},
			},
		},
	})
	require.NoError(t, err)

	// Verify wire request shape.
	require.Equal(t, "ShippoToken "+apiKey, gotAuth)
	asyncVal, hasAsync := rawBody["async"]
	require.True(t, hasAsync, "async field must be explicitly serialized")
	require.Equal(t, false, asyncVal)
	require.Equal(t, "US", gotReq.AddressFrom.Country)
	require.Equal(t, "215 Clayton St.", gotReq.AddressFrom.Street1)
	require.Equal(t, "Suite 100", gotReq.AddressFrom.Street2)
	require.Equal(t, "94117", gotReq.AddressFrom.Zip)
	require.Equal(t, "Ada Lovelace", gotReq.AddressTo.Name)
	require.Equal(t, "965 Mission St.", gotReq.AddressTo.Street1)
	require.Equal(t, []string{"ca_usps_1", "ca_ups_2"}, gotReq.CarrierAccounts)
	require.NotNil(t, gotReq.Extra)
	require.Equal(t, "STANDARD", gotReq.Extra.SignatureConfirmation)

	require.Len(t, gotReq.Parcels, 1)
	parcel := gotReq.Parcels[0]
	require.Equal(t, "g", parcel.MassUnit)
	require.Equal(t, "1200", parcel.Weight) // 450*2 + 300*1 = 1200g
	require.Equal(t, "cm", parcel.DistanceUnit)
	require.Equal(t, "20.5", parcel.Length) // max(205, 180) mm = 20.5 cm
	require.Equal(t, "16.5", parcel.Width)  // max(150, 165) mm = 16.5 cm
	require.Equal(t, "10.5", parcel.Height) // 40*2 + 25*1 = 105 mm = 10.5 cm

	// Verify mapped & deterministically sorted options (EUR and negative rate filtered out, duplicate skipped).
	require.Equal(t, "ship_obj_001", res.QuoteID)
	require.Len(t, res.Options, 5)

	// 1. $9.99 USPS Ground Advantage (numeric sort puts 9.99 before 10.00!)
	require.Equal(t, "rate_usps_ground", res.Options[0].OptionID)
	require.Equal(t, "usps_ground_advantage", res.Options[0].Code)
	require.Equal(t, "USPS", res.Options[0].Carrier)
	require.Equal(t, "Ground Advantage", res.Options[0].Service)
	require.Equal(t, "USPS Ground Advantage", res.Options[0].DisplayName)
	require.Equal(t, "Delivery in 2 to 5 business days.", res.Options[0].Description)
	require.Equal(t, catalog.Decimal("9.99"), res.Options[0].Amount)
	require.Equal(t, "rate_usps_ground", res.Options[0].ProviderRef)
	require.NotNil(t, res.Options[0].DeliveryEstimate)
	require.Equal(t, 5, *res.Options[0].DeliveryEstimate.TransitDaysMin)
	require.Equal(t, 5, *res.Options[0].DeliveryEstimate.TransitDaysMax)
	require.Equal(t, "2026-12-11", *res.Options[0].DeliveryEstimate.EstimatedDeliveryMin)
	require.Equal(t, "2026-12-11", *res.Options[0].DeliveryEstimate.EstimatedDeliveryMax)

	// 2. $10.00 FedEx Priority Overnight (1 day beats 2 days on price tie; derived slug when token empty)
	require.Equal(t, "rate_fedex_priority", res.Options[1].OptionID)
	require.Equal(t, "fedex_priority_overnight", res.Options[1].Code)
	require.Equal(t, "FedEx Priority Overnight", res.Options[1].DisplayName)
	require.Equal(t, catalog.Decimal("10.00"), res.Options[1].Amount)
	require.NotNil(t, res.Options[1].DeliveryEstimate)
	require.Equal(t, 1, *res.Options[1].DeliveryEstimate.TransitDaysMin)
	require.Equal(t, "2026-12-07", *res.Options[1].DeliveryEstimate.EstimatedDeliveryMin)

	// 3. $10.00 USPS Priority Mail (2 days)
	require.Equal(t, "rate_usps_priority", res.Options[2].OptionID)
	require.Equal(t, "usps_priority", res.Options[2].Code)
	require.Equal(t, "USPS Priority Mail", res.Options[2].DisplayName)
	require.Equal(t, catalog.Decimal("10.00"), res.Options[2].Amount)
	require.NotNil(t, res.Options[2].DeliveryEstimate)
	require.Equal(t, 2, *res.Options[2].DeliveryEstimate.TransitDaysMin)
	require.Equal(t, "2026-12-08", *res.Options[2].DeliveryEstimate.EstimatedDeliveryMin)

	// 4. $11.75 Canada Post Tracked Packet (matched via amount_local/currency_local; nil estimated_days -> nil DeliveryEstimate)
	require.Equal(t, "rate_local_usd", res.Options[3].OptionID)
	require.Equal(t, "canada_post_tracked_packet", res.Options[3].Code)
	require.Equal(t, catalog.Decimal("11.75"), res.Options[3].Amount)
	require.Nil(t, res.Options[3].DeliveryEstimate)

	// 5. $18.50 UPS 2nd Day Air (carrier prefix not duplicated in DisplayName)
	require.Equal(t, "rate_ups_2day", res.Options[4].OptionID)
	require.Equal(t, "ups_second_day_air", res.Options[4].Code)
	require.Equal(t, "UPS 2nd Day Air", res.Options[4].DisplayName)
	require.Equal(t, catalog.Decimal("18.50"), res.Options[4].Amount)
}

func TestQuoteDefaultParcelDimensionsAndMissingFieldsValidation(t *testing.T) {
	var gotReq shipmentRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotReq))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"object_id": "ship_default_parcel",
			"status":    "SUCCESS",
			"rates":     []any{},
		})
	}))
	defer srv.Close()

	client, err := NewClient(Config{
		APIKey:                "shippo_test_defaults_123",
		Environment:           "test",
		BaseURL:               srv.URL,
		Policy:                allowLoopbackPolicy(),
		AllowInsecureLoopback: true,
	})
	require.NoError(t, err)

	// Nil ShippingSpec falls back to safe positive defaults (500g, 25x20x10 cm) and omits carrier_accounts/extra.
	res, err := client.Quote(context.Background(), billing.ShippingQuoteRequest{
		Currency:    "USD",
		Origin:      sampleOrigin(),
		Destination: sampleDestination(),
		Lines: []billing.ShippingQuoteLine{
			{Position: 0, Quantity: 1, ShippingProfile: "standard"},
		},
	})
	require.NoError(t, err)
	require.Equal(t, "ship_default_parcel", res.QuoteID)
	require.Empty(t, res.Options)
	require.NotNil(t, res.Options)
	require.Len(t, gotReq.Parcels, 1)
	require.Equal(t, "500", gotReq.Parcels[0].Weight)
	require.Equal(t, "g", gotReq.Parcels[0].MassUnit)
	require.Equal(t, "25", gotReq.Parcels[0].Length)
	require.Equal(t, "20", gotReq.Parcels[0].Width)
	require.Equal(t, "10", gotReq.Parcels[0].Height)
	require.Equal(t, "cm", gotReq.Parcels[0].DistanceUnit)
	require.Nil(t, gotReq.CarrierAccounts)
	require.Nil(t, gotReq.Extra)

	// Missing origin / destination / currency return non-retryable errors without hitting network.
	_, err = client.Quote(context.Background(), billing.ShippingQuoteRequest{
		Currency:    "USD",
		Origin:      nil,
		Destination: sampleDestination(),
	})
	require.Error(t, err)
	require.True(t, shiphttp.IsNonRetryable(err))

	_, err = client.Quote(context.Background(), billing.ShippingQuoteRequest{
		Currency:    "USD",
		Origin:      sampleOrigin(),
		Destination: billing.ShippingAddress{},
	})
	require.Error(t, err)
	require.True(t, shiphttp.IsNonRetryable(err))

	_, err = client.Quote(context.Background(), billing.ShippingQuoteRequest{
		Currency:    "",
		Origin:      sampleOrigin(),
		Destination: sampleDestination(),
	})
	require.Error(t, err)
	require.True(t, shiphttp.IsNonRetryable(err))

	var nilClient *Client
	_, err = nilClient.Quote(context.Background(), billing.ShippingQuoteRequest{
		Currency:    "USD",
		Origin:      sampleOrigin(),
		Destination: sampleDestination(),
	})
	require.Error(t, err)
	require.True(t, shiphttp.IsNonRetryable(err))
}

func TestQuoteErrorClassificationRetryRecoveryAndZeroSecretLeak(t *testing.T) {
	const secretKey = "shippo_test_ultra_secret_key_999"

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
		st := int(statusCode.Load())
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(st)
		body, _ := respBody.Load().(string)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	client, err := NewClient(Config{
		APIKey:                secretKey,
		Environment:           "test",
		BaseURL:               srv.URL,
		Policy:                allowLoopbackPolicy(),
		AllowInsecureLoopback: true,
		MaxRetries:            2,
		RetryBaseDelay:        time.Millisecond,
	})
	require.NoError(t, err)

	req := billing.ShippingQuoteRequest{
		Currency:    "USD",
		Origin:      sampleOrigin(),
		Destination: sampleDestination(),
	}

	// 401 Unauthorized -> non-retryable, single attempt, secret scrubbed.
	attempts.Store(0)
	statusCode.Store(http.StatusUnauthorized)
	respBody.Store(`{"detail":"Invalid token ` + secretKey + `"}`)
	_, err = client.Quote(context.Background(), req)
	require.Error(t, err)
	require.Equal(t, int32(1), attempts.Load())
	require.True(t, shiphttp.IsNonRetryable(err))
	require.False(t, shiphttp.IsRetryable(err))
	require.NotContains(t, err.Error(), secretKey)
	var se *shiphttp.Error
	require.ErrorAs(t, err, &se)
	require.Equal(t, http.StatusUnauthorized, se.StatusCode)
	require.NotContains(t, se.Message, secretKey)

	// 429 Too Many Requests with long Retry-After -> retryable, fails fast, RetryAfter preserved.
	attempts.Store(0)
	statusCode.Store(http.StatusTooManyRequests)
	retryAfter.Store("15")
	respBody.Store(`{"detail":"Rate limit exceeded for ShippoToken ` + secretKey + `"}`)
	_, err = client.Quote(context.Background(), req)
	require.Error(t, err)
	require.Equal(t, int32(1), attempts.Load())
	require.True(t, shiphttp.IsRetryable(err))
	require.NotContains(t, err.Error(), secretKey)
	require.ErrorAs(t, err, &se)
	require.Equal(t, http.StatusTooManyRequests, se.StatusCode)
	require.Equal(t, 15*time.Second, se.RetryAfter)
	require.NotContains(t, se.Message, secretKey)

	// 503 Service Unavailable -> retried (1 + 2 = 3 attempts), classified retryable.
	attempts.Store(0)
	statusCode.Store(http.StatusServiceUnavailable)
	retryAfter.Store("")
	respBody.Store(`{"detail":"upstream unavailable"}`)
	_, err = client.Quote(context.Background(), req)
	require.Error(t, err)
	require.Equal(t, int32(3), attempts.Load())
	require.True(t, shiphttp.IsRetryable(err))
	require.ErrorAs(t, err, &se)
	require.Equal(t, http.StatusServiceUnavailable, se.StatusCode)

	// 200 OK with status=ERROR and zero rates -> non-retryable shipment_error, secret scrubbed.
	attempts.Store(0)
	statusCode.Store(http.StatusOK)
	respBody.Store(`{"object_id":"ship_err_1","status":"ERROR","rates":[],"messages":[{"source":"USPS","text":"Token ` + secretKey + ` rejected"},{"source":"USPS","text":"Invalid destination postal code"}]}`)
	_, err = client.Quote(context.Background(), req)
	require.Error(t, err)
	require.True(t, shiphttp.IsNonRetryable(err))
	require.NotContains(t, err.Error(), secretKey)
	require.ErrorAs(t, err, &se)
	require.Equal(t, "shipment_error", se.Code)
	require.Equal(t, "Invalid destination postal code", se.Message)
}
