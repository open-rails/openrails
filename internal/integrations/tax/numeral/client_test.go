package numeral

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/integrations/tax/taxhttp"
	"github.com/open-rails/openrails/internal/shared/httpx"
)

func allowLoopbackPolicy() httpx.Policy {
	return httpx.Policy{Allow: func(ip net.IP) bool { return ip != nil && ip.IsLoopback() }}
}

func newTestClient(t *testing.T, baseURL, env, apiKey string, ipMode IPResolutionMode) *Client {
	t.Helper()
	c, err := NewClient(Config{
		APIKey:                apiKey,
		Environment:           env,
		IPResolution:          ipMode,
		BaseURL:               baseURL,
		Policy:                allowLoopbackPolicy(),
		AllowInsecureLoopback: true,
		Timeout:               2 * time.Second,
	})
	require.NoError(t, err)
	return c
}

func TestKeyPrefixEnvironmentGuardAndNoLeak(t *testing.T) {
	liveKey := "sk_prod_live_secret_987654321"
	testKey := "sk_test_sandbox_secret_123456"
	rawSecret := "arbitrary_secret_value_xyz"

	cases := []struct {
		name    string
		env     string
		key     string
		wantErr bool
	}{
		{"live with sk_prod", "live", liveKey, false},
		{"default env with sk_prod", "", liveKey, false},
		{"sandbox with sk_test", "sandbox", testKey, false},
		{"test alias with sk_test", "test", testKey, false},
		{"live with sk_test refused", "live", testKey, true},
		{"sandbox with sk_prod refused", "sandbox", liveKey, true},
		{"test alias with sk_prod refused", "test", liveKey, true},
		{"live with arbitrary key refused", "live", rawSecret, true},
		{"bare sk_prod_ prefix refused", "live", "sk_prod_", true},
		{"bare sk_test_ prefix refused", "sandbox", "sk_test_", true},
		{"empty key refused", "live", "", true},
		{"unknown env refused", "staging", testKey, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateAPIKey(tc.env, tc.key)
			if tc.wantErr {
				require.Error(t, err)
				if tc.key != "" && tc.key != KeyPrefixLive && tc.key != KeyPrefixSandbox {
					require.NotContains(t, err.Error(), tc.key, "error must never echo secret key")
				}
			} else {
				require.NoError(t, err)
			}
		})
	}

	_, err := NewClient(Config{
		APIKey:       testKey,
		Environment:  "live",
		IPResolution: IPResolutionOff,
	})
	require.Error(t, err)
	require.NotContains(t, err.Error(), testKey)

	_, err = NewClient(Config{
		APIKey:       testKey,
		Environment:  "sandbox",
		IPResolution: IPResolutionMode("bogus"),
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "ip_resolution")
}

func TestCalculateExclusiveUSSalesTaxAndShippingAndJPY(t *testing.T) {
	const apiKey = "sk_test_calc_us_123"
	var lastReq calculationRequest
	var gotVersion, gotAuth string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "/tax/calculations", r.URL.Path)
		gotVersion = r.Header.Get("X-API-Version")
		gotAuth = r.Header.Get("Authorization")
		require.NoError(t, json.NewDecoder(r.Body).Decode(&lastReq))
		w.Header().Set("Content-Type", "application/json")

		if lastReq.OrderDetails.CustomerCurrencyCode == "JPY" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                     "calc_jpy_1",
				"customer_currency_code": "JPY",
				"tax_included_in_amount": false,
				"total_tax_amount":       100,
				"line_items": []map[string]any{
					{
						"line_item_id": "li_jpy_0",
						"tax_amount":   100,
						"product":      map[string]any{"reference_line_item_id": "line_0"},
						"tax_jurisdictions": []map[string]any{
							{"jurisdiction_name": "Japan", "rate_type": "CONSUMPTION TAX", "tax_type": "vat", "tax_rate": 0.10},
						},
					},
				},
			})
			return
		}

		// US CA multi-jurisdiction response (total line tax = 825 cents + shipping tax = 83 cents = 908 cents)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":                         "calc_us_ca_1",
			"customer_currency_code":     "USD",
			"tax_included_in_amount":     false,
			"total_amount_excluding_tax": 11000,
			"total_amount_including_tax": 11908,
			"total_tax_amount":           908,
			"shipping_tax_amount":        83,
			"line_items": []map[string]any{
				{
					"line_item_id": "li_us_0",
					"quantity":     2,
					"tax_amount":   825,
					"product": map[string]any{
						"reference_line_item_id": "line_0",
						"reference_product_id":   "pro_plan",
						"reference_product_name": "Pro Plan",
						"product_tax_code":       "txcd_10103001",
					},
					"tax_jurisdictions": []map[string]any{
						{"jurisdiction_name": "California", "rate_type": "STATE SALES TAX", "tax_rate": 0.06},
						{"jurisdiction_name": "San Francisco County", "rate_type": "COUNTY SALES TAX", "tax_rate": 0.0125},
						{"jurisdiction_name": "San Francisco District", "rate_type": "DISTRICT TAX", "tax_rate": 0.01},
					},
				},
			},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv.URL, "sandbox", apiKey, IPResolutionOff)
	calcTime := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)

	res, err := client.Calculate(context.Background(), billing.TaxCalculationRequest{
		MerchantID:      billing.MerchantID(uuid.New()),
		CustomerID:      billing.CustomerID(uuid.New()),
		Currency:        "USD",
		CalculatedAt:    calcTime,
		CustomerIP:      "203.0.113.42",
		CustomerName:    "Jane Doe",
		CustomerEmail:   "jane@example.com",
		Address:         &billing.TaxAddress{Country: "us", State: "CA", PostalCode: "94107", City: "San Francisco", Line1: "500 Townsend St"},
		TaxExempt:       billing.TaxExemptNone,
		Behavior:        billing.TaxBehaviorExclusive,
		ShippingAmount:  "10.00",
		ShippingTaxCode: "txcd_92010001",
		Lines: []billing.TaxCalculationLine{
			{
				Position:    0,
				ProductID:   billing.ProductID(uuid.New()),
				ProductKey:  "pro_plan",
				TaxCode:     "txcd_10103001",
				Description: "Pro Plan",
				Quantity:    2,
				Amount:      "100.00",
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t, APIVersion, gotVersion)
	require.Equal(t, "Bearer "+apiKey, gotAuth)
	require.Nil(t, lastReq.Customer.IP, "ip_resolution=off must omit customer.ip")
	require.Equal(t, "US", lastReq.Customer.Address.AddressCountry)
	require.Equal(t, "CA", lastReq.Customer.Address.AddressProvince)
	require.Equal(t, "94107", lastReq.Customer.Address.AddressPostalCode)
	require.Equal(t, int64(10000), lastReq.OrderDetails.LineItems[0].Amount)
	require.Equal(t, int64(1000), lastReq.OrderDetails.ShippingAmount)
	require.Equal(t, "txcd_92010001", lastReq.OrderDetails.ShippingTaxCode)
	require.False(t, lastReq.OrderDetails.TaxIncludedInAmount)

	require.Equal(t, "calc_us_ca_1", res.CalculationID)
	require.Equal(t, catalog.Decimal("9.08"), res.TaxAmount)
	require.Equal(t, catalog.Decimal("0"), res.TaxInclusiveAmount)
	require.Len(t, res.Lines, 4) // 3 jurisdictions + 1 shipping tax line
	// Verify exact proportional allocation sums to 8.25: 6.00 + 1.25 + 1.00
	require.Equal(t, catalog.Decimal("6"), res.Lines[0].TaxAmount)
	require.Equal(t, 60000, res.Lines[0].RatePPM)
	require.Equal(t, billing.TaxTypeSalesTax, res.Lines[0].TaxType)
	require.NotNil(t, res.Lines[0].LinePosition)
	require.Equal(t, 0, *res.Lines[0].LinePosition)
	require.Equal(t, catalog.Decimal("1.25"), res.Lines[1].TaxAmount)
	require.Equal(t, catalog.Decimal("1"), res.Lines[2].TaxAmount)
	require.Nil(t, res.Lines[3].LinePosition)
	require.Equal(t, catalog.Decimal("0.83"), res.Lines[3].TaxAmount)

	// Zero-decimal currency (JPY): 1000 JPY minor units = 1000, tax = 100
	jpyRes, err := client.Calculate(context.Background(), billing.TaxCalculationRequest{
		Currency: "JPY",
		Address:  &billing.TaxAddress{Country: "JP"},
		Behavior: billing.TaxBehaviorExclusive,
		Lines:    []billing.TaxCalculationLine{{Position: 0, Description: "Plan", Quantity: 1, Amount: "1000"}},
	})
	require.NoError(t, err)
	require.Equal(t, int64(1000), lastReq.OrderDetails.LineItems[0].Amount)
	require.Equal(t, catalog.Decimal("100"), jpyRes.TaxAmount)
}

func TestCalculateInclusiveVATAndExemptAndReverseCharge(t *testing.T) {
	const apiKey = "sk_prod_vat_live_456"
	var lastReq calculationRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&lastReq))
		w.Header().Set("Content-Type", "application/json")

		switch lastReq.Customer.TaxExemption {
		case "exempt":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                     "calc_exempt_1",
				"customer_currency_code": "USD",
				"tax_included_in_amount": false,
				"total_tax_amount":       0,
				"line_items": []map[string]any{
					{
						"line_item_id":     "li_ex_0",
						"tax_amount":       0,
						"exemption_reason": "no_collection_exempt_customer",
						"product":          map[string]any{"reference_line_item_id": "line_0"},
					},
				},
			})
		case "reverse_charge":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                     "calc_rc_1",
				"customer_currency_code": "EUR",
				"tax_included_in_amount": true,
				"total_tax_amount":       0,
				"line_items": []map[string]any{
					{
						"line_item_id":      "li_rc_0",
						"tax_amount":        0,
						"taxability_reason": "reverse_charge",
						"product":           map[string]any{"reference_line_item_id": "line_0"},
					},
				},
			})
		default:
			// Inclusive 19% German VAT on EUR 119.00 -> net 100.00, tax 19.00
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                     "calc_de_vat_1",
				"customer_currency_code": "EUR",
				"tax_included_in_amount": true,
				"total_tax_amount":       1900,
				"line_items": []map[string]any{
					{
						"line_item_id": "li_de_0",
						"tax_amount":   1900,
						"product":      map[string]any{"reference_line_item_id": "line_0"},
						"tax_jurisdictions": []map[string]any{
							{"jurisdiction_name": "Germany", "rate_type": "VAT", "tax_rate": 0.19},
						},
					},
				},
			})
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv.URL, "live", apiKey, IPResolutionOff)

	// 1. Inclusive EU VAT
	vatRes, err := client.Calculate(context.Background(), billing.TaxCalculationRequest{
		Currency:  "EUR",
		Address:   &billing.TaxAddress{Country: "DE", PostalCode: "10115", City: "Berlin"},
		TaxExempt: billing.TaxExemptNone,
		Behavior:  billing.TaxBehaviorInclusive,
		Lines:     []billing.TaxCalculationLine{{Position: 0, Description: "SaaS", Quantity: 1, Amount: "119.00"}},
	})
	require.NoError(t, err)
	require.True(t, lastReq.OrderDetails.TaxIncludedInAmount)
	require.Equal(t, catalog.Decimal("0"), vatRes.TaxAmount)
	require.Equal(t, catalog.Decimal("19"), vatRes.TaxInclusiveAmount)
	require.Len(t, vatRes.Lines, 1)
	require.True(t, vatRes.Lines[0].Inclusive)
	require.Equal(t, billing.TaxTypeVAT, vatRes.Lines[0].TaxType)
	require.Equal(t, 190000, vatRes.Lines[0].RatePPM)
	require.Equal(t, catalog.Decimal("100"), vatRes.Lines[0].TaxableAmount)
	require.Equal(t, catalog.Decimal("19"), vatRes.Lines[0].TaxAmount)

	// 2. Tax exempt
	exRes, err := client.Calculate(context.Background(), billing.TaxCalculationRequest{
		Currency:  "USD",
		Address:   &billing.TaxAddress{Country: "US", State: "NY", PostalCode: "10001"},
		TaxExempt: billing.TaxExemptExempt,
		Behavior:  billing.TaxBehaviorExclusive,
		Lines:     []billing.TaxCalculationLine{{Position: 0, Description: "Org License", Quantity: 1, Amount: "50.00"}},
	})
	require.NoError(t, err)
	require.Equal(t, "exempt", lastReq.Customer.TaxExemption)
	require.Equal(t, catalog.Decimal("0"), exRes.TaxAmount)
	require.Len(t, exRes.Lines, 1)
	require.Equal(t, billing.TaxabilityExempt, exRes.Lines[0].TaxabilityReason)

	// 3. EU B2B reverse charge with VAT ID
	rcRes, err := client.Calculate(context.Background(), billing.TaxCalculationRequest{
		Currency:      "EUR",
		Address:       &billing.TaxAddress{Country: "DE", PostalCode: "10115"},
		CustomerTaxID: &billing.TaxID{Type: "eu_vat", Value: "DE123456789"},
		TaxExempt:     billing.TaxExemptReverse,
		Behavior:      billing.TaxBehaviorInclusive,
		Lines:         []billing.TaxCalculationLine{{Position: 0, Description: "Enterprise", Quantity: 1, Amount: "200.00"}},
	})
	require.NoError(t, err)
	require.Equal(t, "reverse_charge", lastReq.Customer.TaxExemption)
	require.NotNil(t, lastReq.Customer.TaxID)
	require.Equal(t, "eu_vat", lastReq.Customer.TaxID.Type)
	require.Equal(t, "DE123456789", lastReq.Customer.TaxID.Value)
	require.Equal(t, catalog.Decimal("0"), rcRes.TaxInclusiveAmount)
	require.Equal(t, billing.TaxabilityReverseCharge, rcRes.Lines[0].TaxabilityReason)
}

func TestCalculateIPResolutionModes(t *testing.T) {
	var seenIP *ipPayload
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req calculationRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		seenIP = req.Customer.IP
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":               "calc_ip_1",
			"total_tax_amount": 0,
			"line_items":       []any{},
		})
	}))
	defer srv.Close()

	baseReq := billing.TaxCalculationRequest{
		Currency:   "USD",
		CustomerIP: "203.0.113.55",
		Behavior:   billing.TaxBehaviorExclusive,
		Lines:      []billing.TaxCalculationLine{{Position: 0, Description: "Item", Quantity: 1, Amount: "10.00"}},
	}

	// off -> omits customer.ip even when address is absent
	cOff := newTestClient(t, srv.URL, "sandbox", "sk_test_ip_off", IPResolutionOff)
	_, err := cOff.Calculate(context.Background(), baseReq)
	require.NoError(t, err)
	require.Nil(t, seenIP)

	// lenient -> passes customer.ip with resolution=lenient (both without and with address)
	cLenient := newTestClient(t, srv.URL, "sandbox", "sk_test_ip_lenient", IPResolutionLenient)
	_, err = cLenient.Calculate(context.Background(), baseReq)
	require.NoError(t, err)
	require.Equal(t, &ipPayload{Value: "203.0.113.55", Resolution: "lenient"}, seenIP)

	withAddr := baseReq
	withAddr.Address = &billing.TaxAddress{Country: "US", State: "CA", PostalCode: "94107"}
	_, err = cLenient.Calculate(context.Background(), withAddr)
	require.NoError(t, err)
	require.Equal(t, &ipPayload{Value: "203.0.113.55", Resolution: "lenient"}, seenIP)

	// strict -> passes customer.ip when address absent or incomplete US address, omits when full US address supplied
	cStrict := newTestClient(t, srv.URL, "sandbox", "sk_test_ip_strict", IPResolutionStrict)
	_, err = cStrict.Calculate(context.Background(), baseReq)
	require.NoError(t, err)
	require.Equal(t, &ipPayload{Value: "203.0.113.55", Resolution: "strict"}, seenIP)

	partialUS := baseReq
	partialUS.Address = &billing.TaxAddress{Country: "US", State: "CA"}
	_, err = cStrict.Calculate(context.Background(), partialUS)
	require.NoError(t, err)
	require.Equal(t, &ipPayload{Value: "203.0.113.55", Resolution: "strict"}, seenIP)

	_, err = cStrict.Calculate(context.Background(), withAddr)
	require.NoError(t, err)
	require.Nil(t, seenIP, "strict mode should prefer complete explicit address over IP")
}

func TestCommitHappyPathAndExpiredCalculationAutoRecovery(t *testing.T) {
	invID := billing.InvoiceID(uuid.New())
	var calcCalls atomic.Int32
	var txnCalls atomic.Int32
	var seenIdemKeys []string
	var seenCalcIDs []string
	var seenRefOrderID string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, APIVersion, r.Header.Get("X-API-Version"))
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/tax/calculations":
			calcCalls.Add(1)
			var req calculationRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			require.Equal(t, "USD", req.OrderDetails.CustomerCurrencyCode)
			require.Len(t, req.OrderDetails.LineItems, 1)
			require.Equal(t, int64(2500), req.OrderDetails.LineItems[0].Amount)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":               "calc_fresh_999",
				"total_tax_amount": 200,
				"line_items": []map[string]any{
					{
						"line_item_id": "li_0",
						"tax_amount":   200,
						"product":      map[string]any{"reference_line_item_id": "line_0"},
					},
				},
			})
		case "/tax/transactions":
			n := txnCalls.Add(1)
			var req transactionRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			seenIdemKeys = append(seenIdemKeys, r.Header.Get("Idempotency-Key"))
			seenCalcIDs = append(seenCalcIDs, req.CalculationID)
			seenRefOrderID = req.ReferenceOrderID
			if n == 1 {
				w.WriteHeader(http.StatusGone)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code":    "calculation_expired",
					"message": "tax calculation expired before commit",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "tr_numeral_recovered_1",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv.URL, "sandbox", "sk_test_commit_recover", IPResolutionOff)
	res, err := client.Commit(context.Background(), billing.TaxCommitRequest{
		MerchantID:    billing.MerchantID(uuid.New()),
		InvoiceID:     invID,
		CustomerID:    billing.CustomerID(uuid.New()),
		CalculationID: "calc_expired_old",
		Behavior:      billing.TaxBehaviorExclusive,
		Currency:      "USD",
		Address:       &billing.TaxAddress{Country: "US", State: "TX", PostalCode: "78701"},
		Lines: []billing.TaxCommitLine{
			{
				Position:       0,
				ProductKey:     "starter",
				Description:    "Starter Plan",
				Quantity:       1,
				Subtotal:       "30.00",
				DiscountAmount: "5.00",
				TaxableAmount:  "25.00",
			},
		},
		CommittedAt: time.Date(2026, 12, 7, 11, 0, 0, 0, time.UTC),
	})
	require.NoError(t, err)
	require.Equal(t, "tr_numeral_recovered_1", res.TransactionID)
	require.Equal(t, int32(1), calcCalls.Load(), "must re-run calculation exactly once")
	require.Equal(t, int32(2), txnCalls.Load(), "must retry transaction exactly once")
	require.Equal(t, "inv_"+invID.String(), seenRefOrderID)
	require.Equal(t, []string{"calc_expired_old", "calc_fresh_999"}, seenCalcIDs)
	require.Equal(t, []string{
		"openrails:tax_commit:" + invID.String(),
		"openrails:tax_commit:" + invID.String() + ":recalc:calc_fresh_999",
	}, seenIdemKeys)
}

func TestCommitEmptyCalculationIDRecalculatesOrRefusesWhenEmpty(t *testing.T) {
	invID := billing.InvoiceID(uuid.New())
	var calcCalls atomic.Int32
	var gotIdemKey string
	var gotCalcID string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/tax/calculations":
			calcCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":               "calc_upfront_42",
				"total_tax_amount": 100,
				"line_items": []map[string]any{
					{"line_item_id": "li_0", "tax_amount": 100, "product": map[string]any{"reference_line_item_id": "line_0"}},
				},
			})
		case "/tax/transactions":
			var req transactionRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			gotIdemKey = r.Header.Get("Idempotency-Key")
			gotCalcID = req.CalculationID
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "tr_upfront_42"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv.URL, "sandbox", "sk_test_empty_calc", IPResolutionOff)

	// 1. Empty CalculationID with frozen lines computes calculation up front and commits cleanly.
	res, err := client.Commit(context.Background(), billing.TaxCommitRequest{
		InvoiceID: invID,
		Currency:  "USD",
		Address:   &billing.TaxAddress{Country: "US", State: "CA", PostalCode: "94107"},
		Lines: []billing.TaxCommitLine{
			{Position: 0, Description: "Plan", Quantity: 1, TaxableAmount: "10.00"},
		},
	})
	require.NoError(t, err)
	require.Equal(t, "tr_upfront_42", res.TransactionID)
	require.Equal(t, int32(1), calcCalls.Load())
	require.Equal(t, "calc_upfront_42", gotCalcID)
	require.Equal(t, "openrails:tax_commit:"+invID.String()+":recalc:calc_upfront_42", gotIdemKey)

	// 2. Empty CalculationID with no lines and no shipping fails with non-retryable missing_calculation_id.
	_, err = client.Commit(context.Background(), billing.TaxCommitRequest{
		InvoiceID: billing.InvoiceID(uuid.New()),
		Currency:  "USD",
	})
	require.Error(t, err)
	require.True(t, taxhttp.IsNonRetryable(err))
	var te *taxhttp.Error
	require.ErrorAs(t, err, &te)
	require.Equal(t, "missing_calculation_id", te.Code)
}

func TestCommitRecalcRetryUsesDistinctIdempotencyKeysAnd409DuplicateRecovery(t *testing.T) {
	invID := billing.InvoiceID(uuid.New())
	var calcSeq atomic.Int32
	var txnAttempt atomic.Int32
	var seenKeys []string
	var lookupHits atomic.Int32
	lookupReturnMatch := true

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/tax/calculations":
			n := calcSeq.Add(1)
			cid := "calc_fresh_1"
			if n == 2 {
				cid = "calc_fresh_2"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":               cid,
				"total_tax_amount": 80,
				"line_items": []map[string]any{
					{"line_item_id": "li_0", "tax_amount": 80, "product": map[string]any{"reference_line_item_id": "line_0"}},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/tax/transactions":
			seenKeys = append(seenKeys, r.Header.Get("Idempotency-Key"))
			n := txnAttempt.Add(1)
			switch n {
			case 1:
				// First River attempt: stale calc -> expired
				w.WriteHeader(http.StatusGone)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": "calculation_expired"})
			case 2:
				// First River attempt recalc retry: transient 503 simulating crash/timeout
				w.WriteHeader(http.StatusServiceUnavailable)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": "unavailable"})
			case 3:
				// Second River attempt: stale calc -> expired
				w.WriteHeader(http.StatusGone)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": "calculation_expired"})
			case 4:
				// Second River attempt recalc retry: 409 Conflict (already committed)
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": "duplicate_order", "message": "already committed"})
			default:
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": "duplicate_order"})
			}
		case r.Method == http.MethodGet && r.URL.Path == "/tax/transactions":
			lookupHits.Add(1)
			require.Equal(t, "inv_"+invID.String(), r.URL.Query().Get("reference_order_id"))
			if lookupReturnMatch {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": []map[string]any{
						{"id": "tr_other", "reference_order_id": "inv_other"},
						{"id": "tr_existing_409", "reference_order_id": "inv_" + invID.String()},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{"id": "tr_wrong", "reference_order_id": "inv_someone_else"},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv.URL, "sandbox", "sk_test_retry_409", IPResolutionOff)
	commitReq := billing.TaxCommitRequest{
		InvoiceID:     invID,
		CalculationID: "calc_stale",
		Currency:      "USD",
		Lines:         []billing.TaxCommitLine{{Position: 0, Description: "Plan", Quantity: 1, TaxableAmount: "10.00"}},
	}

	// River attempt 1: fails on 503 after recalculating calc_fresh_1.
	_, err := client.Commit(context.Background(), commitReq)
	require.Error(t, err)
	require.True(t, taxhttp.IsRetryable(err))

	// River attempt 2: recalculates calc_fresh_2 (distinct idempotency key!), gets 409, recovers via GET lookup.
	res, err := client.Commit(context.Background(), commitReq)
	require.NoError(t, err)
	require.Equal(t, "tr_existing_409", res.TransactionID)
	require.Equal(t, int32(1), lookupHits.Load())
	require.Equal(t, []string{
		"openrails:tax_commit:" + invID.String(),
		"openrails:tax_commit:" + invID.String() + ":recalc:calc_fresh_1",
		"openrails:tax_commit:" + invID.String(),
		"openrails:tax_commit:" + invID.String() + ":recalc:calc_fresh_2",
	}, seenKeys)

	// When 409 lookup finds no matching reference_order_id, original 409 error is propagated.
	lookupReturnMatch = false
	_, err = client.Commit(context.Background(), commitReq)
	require.Error(t, err)
	var te *taxhttp.Error
	require.ErrorAs(t, err, &te)
	require.Equal(t, http.StatusConflict, te.StatusCode)
}

func TestCommitDoesNotRecalcOn404CustomerNotFound(t *testing.T) {
	var calcCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/tax/calculations" {
			calcCalls.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code":    "not_found",
			"message": "customer not found",
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv.URL, "sandbox", "sk_test_404_customer", IPResolutionOff)
	_, err := client.Commit(context.Background(), billing.TaxCommitRequest{
		InvoiceID:     billing.InvoiceID(uuid.New()),
		CalculationID: "calc_123",
		Currency:      "USD",
		Lines:         []billing.TaxCommitLine{{Position: 0, Description: "Plan", Quantity: 1, TaxableAmount: "10.00"}},
	})
	require.Error(t, err)
	require.True(t, taxhttp.IsNonRetryable(err))
	require.Equal(t, int32(0), calcCalls.Load(), "404 customer not found must not trigger recalculation")
}

func TestCommitDoesNotRecalcOnUnrelated400(t *testing.T) {
	var calcCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/tax/calculations" {
			calcCalls.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code":    "invalid_address",
			"message": "postal code is invalid",
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv.URL, "sandbox", "sk_test_no_recalc", IPResolutionOff)
	_, err := client.Commit(context.Background(), billing.TaxCommitRequest{
		InvoiceID:     billing.InvoiceID(uuid.New()),
		CalculationID: "calc_123",
		Currency:      "USD",
	})
	require.Error(t, err)
	require.True(t, taxhttp.IsNonRetryable(err))
	require.Equal(t, int32(0), calcCalls.Load())
}

func TestReverseVoidFullAndPartialCreditNote(t *testing.T) {
	var seenReqs []refundRequest
	var seenKeys []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/tax/refunds", r.URL.Path)
		require.Equal(t, APIVersion, r.Header.Get("X-API-Version"))
		seenKeys = append(seenKeys, r.Header.Get("Idempotency-Key"))
		var req refundRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		seenReqs = append(seenReqs, req)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "ref_num_" + req.ReferenceRefundID})
	}))
	defer srv.Close()

	client := newTestClient(t, srv.URL, "sandbox", "sk_test_refund_123", IPResolutionOff)
	mid := billing.MerchantID(uuid.New())
	invID := billing.InvoiceID(uuid.New())
	revAt := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	// 0. Missing both ExternalTransactionID and InvoiceID is refused up front.
	_, err := client.Reverse(context.Background(), billing.TaxReversalRequest{
		Reference: "orphan:1",
		Currency:  "USD",
	})
	require.Error(t, err)
	require.True(t, taxhttp.IsNonRetryable(err))

	// 1. Invoice void with synthetic shipping line -> type=full, line_items omitted, exclusive amount = subtotal.
	res1, err := client.Reverse(context.Background(), billing.TaxReversalRequest{
		MerchantID:            mid,
		InvoiceID:             invID,
		ExternalTransactionID: "tr_1",
		IsVoid:                true,
		IsFull:                true,
		Reference:             "void:1001",
		Currency:              "USD",
		Subtotal:              "100.00",
		Amount:                "108.25",
		TaxAmount:             "8.25",
		Reason:                "invoice_void",
		Lines: []billing.TaxReversalLine{
			{Position: 0, Description: "Plan", Quantity: 1, Subtotal: "90.00", TaxAmount: "7.43"},
			{Position: 1, Description: "Shipping", Quantity: 1, Subtotal: "10.00", TaxAmount: "0.82"},
		},
		ReversedAt: revAt,
	})
	require.NoError(t, err)
	require.Equal(t, "ref_num_void:1001", res1.ReversalID)

	// 2. Full refund -> type=full, line_items omitted.
	res2, err := client.Reverse(context.Background(), billing.TaxReversalRequest{
		MerchantID:            mid,
		InvoiceID:             invID,
		ExternalTransactionID: "tr_1",
		IsFull:                true,
		Reference:             "refund:pay_1",
		Currency:              "USD",
		Amount:                "108.25",
		TaxAmount:             "8.25",
		ReversedAt:            revAt,
	})
	require.NoError(t, err)
	require.Equal(t, "ref_num_refund:pay_1", res2.ReversalID)

	// 3. Partial credit note with synthetic shipping line -> type=partial, shipping mapped to shipping_amount,
	//    top-level exclusive amount aligned with pre-tax subtotal.
	res3, err := client.Reverse(context.Background(), billing.TaxReversalRequest{
		MerchantID:            mid,
		InvoiceID:             invID,
		ExternalTransactionID: "tr_1",
		IsFull:                false,
		Reference:             "cn:501",
		Currency:              "USD",
		Behavior:              billing.TaxBehaviorExclusive,
		Subtotal:              "55.00",
		Amount:                "59.54",
		TaxAmount:             "4.54",
		Lines: []billing.TaxReversalLine{
			{
				Position:   2,
				ProductKey: "pro_plan",
				Quantity:   1,
				Subtotal:   "50.00",
				TaxAmount:  "4.13",
			},
			{
				Position:    3,
				Description: "Shipping",
				Quantity:    1,
				Subtotal:    "5.00",
				TaxAmount:   "0.41",
			},
		},
		ReversedAt: revAt,
	})
	require.NoError(t, err)
	require.Equal(t, "ref_num_cn:501", res3.ReversalID)

	// 4. Partial inclusive VAT credit note -> top-level amount stays gross tax-inclusive.
	res4, err := client.Reverse(context.Background(), billing.TaxReversalRequest{
		MerchantID:            mid,
		InvoiceID:             invID,
		ExternalTransactionID: "tr_2",
		IsFull:                false,
		Reference:             "cn:502",
		Currency:              "EUR",
		Behavior:              billing.TaxBehaviorInclusive,
		Subtotal:              "59.50",
		Amount:                "59.50",
		TaxInclusiveAmount:    "9.50",
		Lines: []billing.TaxReversalLine{
			{
				Position:           0,
				ProductKey:         "eu_plan",
				Quantity:           1,
				Subtotal:           "59.50",
				TaxInclusiveAmount: "9.50",
			},
		},
		ReversedAt: revAt,
	})
	require.NoError(t, err)
	require.Equal(t, "ref_num_cn:502", res4.ReversalID)

	require.Len(t, seenReqs, 4)
	require.Equal(t, "full", seenReqs[0].Type)
	require.Empty(t, seenReqs[0].LineItems, "full void must omit line_items so synthetic shipping line_N is never emitted")
	require.Equal(t, int64(10000), seenReqs[0].Amount)
	require.Equal(t, int64(825), seenReqs[0].TaxAmount)
	require.Equal(t, "inv_"+invID.String(), seenReqs[0].ReferenceOrderID)
	require.Equal(t, "tr_1", seenReqs[0].TransactionID)
	require.Equal(t, "2026-12-07T12:00:00Z", seenReqs[0].RefundedAt)

	require.Equal(t, "full", seenReqs[1].Type)
	require.Empty(t, seenReqs[1].LineItems)
	require.Equal(t, int64(10000), seenReqs[1].Amount)

	require.Equal(t, "partial", seenReqs[2].Type)
	require.Equal(t, int64(5500), seenReqs[2].Amount, "exclusive partial refund amount must align with pre-tax subtotal")
	require.Equal(t, int64(454), seenReqs[2].TaxAmount)
	require.Equal(t, int64(500), seenReqs[2].ShippingAmount)
	require.Equal(t, int64(41), seenReqs[2].ShippingTaxAmount)
	require.Len(t, seenReqs[2].LineItems, 1)
	require.Equal(t, "line_2", seenReqs[2].LineItems[0].ReferenceLineItemID)
	require.Equal(t, int64(5000), seenReqs[2].LineItems[0].Amount)
	require.Equal(t, int64(413), seenReqs[2].LineItems[0].TaxAmount)

	require.Equal(t, "partial", seenReqs[3].Type)
	require.Equal(t, int64(5950), seenReqs[3].Amount, "inclusive partial refund amount must equal gross inclusive total")
	require.Equal(t, int64(950), seenReqs[3].TaxAmount)

	prefix := "openrails:tax_reverse:" + mid.String() + ":" + invID.String() + ":"
	require.Equal(t, []string{
		prefix + "void:1001",
		prefix + "refund:pay_1",
		prefix + "cn:501",
		prefix + "cn:502",
	}, seenKeys)
}

func TestAllocateJurisdictionTaxExactMathBigAndRateToPPMOverflowGuard(t *testing.T) {
	// Reject negative line tax and negative fee amount.
	_, err := allocateJurisdictionTax(-1, []taxJurisdictionResp{{TaxRate: 0.05}})
	require.Error(t, err)
	_, err = allocateJurisdictionTax(100, []taxJurisdictionResp{{TaxRate: 0.05, FeeAmount: -5}})
	require.Error(t, err)

	// Extreme ratio + huge int64 amount: must sum to exact lineTaxMinor with zero float drift.
	const hugeTax int64 = 1<<60 + 7
	jurs := []taxJurisdictionResp{
		{TaxRate: 0.000001},
		{TaxRate: 0.000002},
		{TaxRate: 0.999997},
	}
	alloc, err := allocateJurisdictionTax(hugeTax, jurs)
	require.NoError(t, err)
	var sum int64
	for _, v := range alloc {
		require.GreaterOrEqual(t, v, int64(0))
		sum += v
	}
	require.Equal(t, hugeTax, sum)

	// rateToPPM must clamp huge rates >= 1 without int64 overflow.
	require.Equal(t, ppmScale, rateToPPM(1.0))
	require.Equal(t, ppmScale, rateToPPM(2.5))
	require.Equal(t, ppmScale, rateToPPM(1e300))
	require.Equal(t, 0, rateToPPM(-0.1))
}

func TestCalculateDuplicatePositionsPositionalFallbackAndNULSanitization(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req calculationRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		require.Len(t, req.OrderDetails.LineItems, 2)
		// Duplicate input positions (both 0) must be deduplicated to line_0 and line_1.
		require.Equal(t, "line_0", req.OrderDetails.LineItems[0].ReferenceLineItemID)
		require.Equal(t, "line_1", req.OrderDetails.LineItems[1].ReferenceLineItemID)

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":                  "calc_nul\x00_safe",
			"total_tax_amount":    350,
			"shipping_tax_amount": 50, // must NOT be double-counted since shipping line is already in line_items
			"line_items": []map[string]any{
				// Shipping line first (must not advance nonShippingIdx)
				{"line_item_id": "li_ship\x00", "is_shipping": true, "tax_amount": 50},
				// Positional fallback (empty refID) -> maps to nonShippingIdx=0 (pos 0)
				{"line_item_id": "li_0\x00ref", "tax_amount": 100},
				// Positional fallback (empty refID) -> maps to nonShippingIdx=1 (pos 1)
				{"line_item_id": "li_1", "tax_amount": 200},
			},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv.URL, "sandbox", "sk_test_dup_pos", IPResolutionOff)
	res, err := client.Calculate(context.Background(), billing.TaxCalculationRequest{
		Currency:       "USD",
		Behavior:       billing.TaxBehaviorExclusive,
		ShippingAmount: "5.00",
		Lines: []billing.TaxCalculationLine{
			{Position: 0, Description: "Item A", Quantity: 1, Amount: "10.00"},
			{Position: 0, Description: "Item B", Quantity: 1, Amount: "20.00"},
		},
	})
	require.NoError(t, err)
	require.Equal(t, "calc_nul _safe", res.CalculationID)
	require.NotContains(t, res.CalculationID, "\x00")
	require.Equal(t, catalog.Decimal("3.5"), res.TaxAmount)
	require.Len(t, res.Lines, 3)
	require.Nil(t, res.Lines[0].LinePosition)
	require.NotContains(t, res.Lines[0].ProviderRef, "\x00")
	require.NotNil(t, res.Lines[1].LinePosition)
	require.Equal(t, 0, *res.Lines[1].LinePosition)
	require.NotContains(t, res.Lines[1].ProviderRef, "\x00")
	require.NotNil(t, res.Lines[2].LinePosition)
	require.Equal(t, 1, *res.Lines[2].LinePosition)
}

func TestErrorClassificationAndZeroSecretLeakage(t *testing.T) {
	const secret = "sk_prod_ultra_secret_do_not_leak_999"
	var status int
	var body string
	var retryAfter string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	client := newTestClient(t, srv.URL, "live", secret, IPResolutionOff)
	req := billing.TaxCalculationRequest{
		Currency: "USD",
		Behavior: billing.TaxBehaviorExclusive,
		Lines:    []billing.TaxCalculationLine{{Position: 0, Description: "Plan", Quantity: 1, Amount: "10.00"}},
	}

	cases := []struct {
		name      string
		status    int
		retryHdr  string
		body      string
		retryable bool
	}{
		{"401 unauthorized echoes raw key", http.StatusUnauthorized, "", `{"code":"invalid_key_` + secret + `","message":"rejected ` + secret + `"}`, false},
		{"403 forbidden", http.StatusForbidden, "", `{"code":"forbidden","message":"denied ` + secret + `"}`, false},
		{"400 bad request", http.StatusBadRequest, "", `{"code":"bad_request","message":"missing postal"}`, false},
		{"422 unprocessable", http.StatusUnprocessableEntity, "", `{"code":"validation_error","message":"invalid tax code"}`, false},
		{"429 rate limited", http.StatusTooManyRequests, "15", `{"code":"rate_limited","message":"slow down"}`, true},
		{"500 internal error", http.StatusInternalServerError, "", `{"code":"internal_error","message":"boom"}`, true},
		{"503 unavailable", http.StatusServiceUnavailable, "", `{"code":"unavailable","message":"try again"}`, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status = tc.status
			retryAfter = tc.retryHdr
			body = tc.body

			_, err := client.Calculate(context.Background(), req)
			require.Error(t, err)
			require.Equal(t, tc.retryable, taxhttp.IsRetryable(err))
			require.Equal(t, !tc.retryable, taxhttp.IsNonRetryable(err))
			require.NotContains(t, err.Error(), secret)
			var te *taxhttp.Error
			require.ErrorAs(t, err, &te)
			require.NotContains(t, te.Message, secret)
			require.NotContains(t, te.Code, secret)
			if tc.retryHdr == "15" {
				require.Equal(t, 15*time.Second, te.RetryAfter)
			}
		})
	}
}
