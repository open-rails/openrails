package anrok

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
	"github.com/open-rails/openrails/internal/integrations/tax/taxhttp"
	"github.com/open-rails/openrails/internal/shared/httpx"
)

func loopbackPolicy() httpx.Policy {
	return httpx.Policy{Allow: func(ip net.IP) bool { return ip != nil && ip.IsLoopback() }}
}

func newTestClient(t *testing.T, baseURL, apiKey, defaultProductID string) *Client {
	t.Helper()
	c, err := New(Config{
		APIKey:                apiKey,
		BaseURL:               baseURL,
		DefaultProductID:      defaultProductID,
		ProviderKey:           "anrok-primary",
		Policy:                loopbackPolicy(),
		AllowInsecureLoopback: true,
		Clock:                 func() time.Time { return time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC) },
	})
	require.NoError(t, err)
	return c
}

func TestCalculateExclusiveMultiJurisdictionUSSalesTax(t *testing.T) {
	const apiKey = "anrok_test_key_exclusive_123"
	var gotAuth string
	var gotPath string
	var gotReq map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		require.Equal(t, http.MethodPost, r.Method)
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotReq))
		w.Header().Set("Content-Type", "application/json")
		// Two jurisdictions with fractional minor-unit amounts (725 + 137.5 = 862.5 -> 863)
		// plus an untaxed jurisdiction that must be excluded when line tax > 0.
		_, _ = w.Write([]byte(`{
			"id": "eph_us_ca_1",
			"version": 1,
			"taxAmountToCollect": 863,
			"lineItems": [
				{
					"id": "line-0",
					"taxAmountToCollect": 863,
					"preTaxAmount": "10000",
					"jurises": [
						{
							"id": "us-ca-district-exempt",
							"name": "Special District",
							"taxes": null,
							"notTaxedReason": {"type": "productNotTaxed"}
						},
						{
							"id": "us-ca",
							"name": "California",
							"taxes": [
								{
									"id": "tx-ca-state",
									"taxName": "State Sales Tax",
									"taxType": "SALES_TAX",
									"taxableAmount": "10000",
									"taxAmount": "725",
									"taxRate": "0.0725"
								}
							]
						},
						{
							"id": "us-ca-sf",
							"name": "San Francisco",
							"taxes": [
								{
									"id": "tx-sf-local",
									"taxName": "Local Sales Tax",
									"taxType": "SALES_TAX",
									"taxableAmount": "10000",
									"taxAmount": "137.5",
									"taxRate": "0.01375"
								}
							]
						}
					]
				}
			]
		}`))
	}))
	defer srv.Close()

	client := newTestClient(t, srv.URL, apiKey, "fallback-prod")
	cid := billing.CustomerID(uuid.New())

	res, err := client.Calculate(context.Background(), billing.TaxCalculationRequest{
		MerchantID:   billing.MerchantID(uuid.New()),
		CustomerID:   cid,
		CustomerName: "Jane Doe",
		Currency:     "usd",
		CalculatedAt: time.Date(2026, 12, 6, 15, 30, 0, 0, time.UTC),
		CustomerIP:   "198.51.100.42",
		Address: &billing.TaxAddress{
			Country:    "us",
			State:      "CA",
			PostalCode: "94104",
			City:       "San Francisco",
			Line1:      "345 California St",
		},
		TaxExempt: billing.TaxExemptNone,
		Behavior:  billing.TaxBehaviorExclusive,
		Lines: []billing.TaxCalculationLine{
			{
				Position:    0,
				ProductKey:  "pro-plan",
				TaxCode:     "saas-pro",
				Description: "Pro Plan",
				Quantity:    2,
				Amount:      "100.00",
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t, "Bearer "+apiKey, gotAuth)
	require.Equal(t, pathCreateEphemeral, gotPath)
	require.Equal(t, "2026-12-06", gotReq["accountingDate"])
	require.Equal(t, "USD", gotReq["currencyCode"])
	require.Equal(t, cid.String(), gotReq["customerId"])
	require.Equal(t, "Jane Doe", gotReq["customerName"])

	addr := gotReq["customerAddress"].(map[string]any)
	require.Equal(t, "US", addr["country"])
	require.Equal(t, "CA", addr["region"])
	require.Equal(t, "94104", addr["postalCode"])
	require.Equal(t, "San Francisco", addr["city"])
	require.Equal(t, "345 California St", addr["line1"])
	require.Equal(t, "198.51.100.42", addr["ipAddress"])

	sentLines := gotReq["lineItems"].([]any)
	require.Len(t, sentLines, 1)
	l0 := sentLines[0].(map[string]any)
	require.Equal(t, "line-0", l0["id"])
	require.Equal(t, "saas-pro", l0["productExternalId"])
	require.Equal(t, float64(10000), l0["amount"])
	require.Equal(t, false, l0["isTaxIncludedInAmount"])
	require.Equal(t, "2", l0["quantity"])

	require.Equal(t, "anrok-primary", res.ProviderKey)
	require.Equal(t, "eph_us_ca_1", res.CalculationID)
	require.Equal(t, catalog.Decimal("8.63"), res.TaxAmount)
	require.Equal(t, catalog.Decimal("0"), res.TaxInclusiveAmount)
	require.Len(t, res.Lines, 2)

	require.NotNil(t, res.Lines[0].LinePosition)
	require.Equal(t, 0, *res.Lines[0].LinePosition)
	require.Equal(t, "California State Sales Tax", res.Lines[0].DisplayName)
	require.Equal(t, "California", res.Lines[0].Jurisdiction)
	require.Equal(t, billing.TaxTypeSalesTax, res.Lines[0].TaxType)
	require.Equal(t, 72500, res.Lines[0].RatePPM)
	require.False(t, res.Lines[0].Inclusive)
	require.Equal(t, catalog.Decimal("100"), res.Lines[0].TaxableAmount)
	require.Equal(t, catalog.Decimal("7.25"), res.Lines[0].TaxAmount)
	require.Equal(t, billing.TaxabilityStandard, res.Lines[0].TaxabilityReason)
	require.Equal(t, "tx-ca-state", res.Lines[0].ProviderRef)

	require.NotNil(t, res.Lines[1].LinePosition)
	require.Equal(t, 0, *res.Lines[1].LinePosition)
	require.Equal(t, "San Francisco Local Sales Tax", res.Lines[1].DisplayName)
	require.Equal(t, "San Francisco", res.Lines[1].Jurisdiction)
	require.Equal(t, billing.TaxTypeSalesTax, res.Lines[1].TaxType)
	require.Equal(t, 13750, res.Lines[1].RatePPM)
	require.False(t, res.Lines[1].Inclusive)
	require.Equal(t, catalog.Decimal("100"), res.Lines[1].TaxableAmount)
	require.Equal(t, catalog.Decimal("1.38"), res.Lines[1].TaxAmount)
	require.Equal(t, "tx-sf-local", res.Lines[1].ProviderRef)
}

func TestCalculateInclusiveGlobalVATAndZeroDecimalCurrency(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body transactionRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		w.Header().Set("Content-Type", "application/json")
		switch body.CurrencyCode {
		case "EUR":
			require.True(t, body.LineItems[0].IsTaxIncludedInAmount)
			require.Equal(t, int64(11900), body.LineItems[0].Amount)
			// Fractional preTaxAmount rounded cleanly to exact minor unit 10000.
			_, _ = w.Write([]byte(`{
				"id": "eph_eu_de_1",
				"taxAmountToCollect": 1900,
				"lineItems": [{
					"id": "line-0",
					"taxAmountToCollect": 1900,
					"preTaxAmount": "10000.00",
					"jurisdictions": [{
						"id": "de-vat",
						"name": "Germany",
						"taxName": "VAT",
						"taxType": "VAT",
						"taxableAmount": "10000",
						"taxAmount": "1900",
						"taxRate": "0.19"
					}]
				}]
			}`))
		case "JPY":
			require.True(t, body.LineItems[0].IsTaxIncludedInAmount)
			require.Equal(t, int64(1100), body.LineItems[0].Amount)
			_, _ = w.Write([]byte(`{
				"id": "eph_jp_1",
				"taxAmountToCollect": 100,
				"lineItems": [{
					"id": "line-0",
					"taxAmountToCollect": 100,
					"preTaxAmount": "1000",
					"jurises": [{
						"id": "jp-jct",
						"name": "Japan",
						"taxes": [{
							"taxName": "Consumption Tax",
							"taxType": "OTHER",
							"taxableAmount": "1000",
							"taxAmount": "100",
							"taxRate": "0.10"
						}]
					}]
				}]
			}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv.URL, "anrok_test_vat", "default-saas")

	euRes, err := client.Calculate(context.Background(), billing.TaxCalculationRequest{
		Currency: "EUR",
		Address:  &billing.TaxAddress{Country: "DE", City: "Berlin", PostalCode: "10115"},
		Behavior: billing.TaxBehaviorInclusive,
		Lines:    []billing.TaxCalculationLine{{Position: 0, ProductKey: "cloud-seat", Amount: "119.00", Quantity: 1}},
	})
	require.NoError(t, err)
	require.Equal(t, catalog.Decimal("0"), euRes.TaxAmount)
	require.Equal(t, catalog.Decimal("19"), euRes.TaxInclusiveAmount)
	require.Len(t, euRes.Lines, 1)
	require.True(t, euRes.Lines[0].Inclusive)
	require.Equal(t, billing.TaxTypeVAT, euRes.Lines[0].TaxType)
	require.Equal(t, 190000, euRes.Lines[0].RatePPM)
	require.Equal(t, catalog.Decimal("100"), euRes.Lines[0].TaxableAmount)
	require.Equal(t, catalog.Decimal("19"), euRes.Lines[0].TaxAmount)

	jpRes, err := client.Calculate(context.Background(), billing.TaxCalculationRequest{
		Currency: "JPY",
		Address:  &billing.TaxAddress{Country: "JP", City: "Tokyo"},
		Behavior: billing.TaxBehaviorInclusive,
		Lines:    []billing.TaxCalculationLine{{Position: 0, Amount: "1100", Quantity: 1}},
	})
	require.NoError(t, err)
	require.Equal(t, catalog.Decimal("0"), jpRes.TaxAmount)
	require.Equal(t, catalog.Decimal("100"), jpRes.TaxInclusiveAmount)
	require.Equal(t, catalog.Decimal("1000"), jpRes.Lines[0].TaxableAmount)
	require.Equal(t, 100000, jpRes.Lines[0].RatePPM)
}

func TestCalculateExemptAndReverseCharge(t *testing.T) {
	var calls atomic.Int32
	var gotVatID string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var body transactionRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		gotVatID = body.VatID
		w.Header().Set("Content-Type", "application/json")
		if body.VatID != "" {
			_, _ = w.Write([]byte(`{
				"id": "eph_reverse_1",
				"taxAmountToCollect": 0,
				"lineItems": [{
					"id": "line-0",
					"taxAmountToCollect": 0,
					"preTaxAmount": "5000",
					"jurises": [{
						"name": "Germany",
						"taxes": null,
						"notTaxedReason": {"type": "b2bReverseCharge"}
					}]
				}]
			}`))
			return
		}
		_, _ = w.Write([]byte(`{
			"id": "eph_cert_exempt_1",
			"taxAmountToCollect": 0,
			"lineItems": [{
				"id": "line-0",
				"taxAmountToCollect": 0,
				"preTaxAmount": "5000",
				"jurises": [{
					"name": "Texas",
					"taxes": null,
					"notTaxedReason": {"type": "customerExempt"}
				}]
			}]
		}`))
	}))
	defer srv.Close()

	client := newTestClient(t, srv.URL, "anrok_test_exempt", "")

	// 1. Explicit TaxExemptExempt short-circuits Calculate, Commit, and Reverse with zero HTTP calls.
	exemptRes, err := client.Calculate(context.Background(), billing.TaxCalculationRequest{
		Currency:  "USD",
		Address:   &billing.TaxAddress{Country: "US", State: "TX"},
		TaxExempt: billing.TaxExemptExempt,
		Behavior:  billing.TaxBehaviorExclusive,
		Lines:     []billing.TaxCalculationLine{{Position: 0, Amount: "50.00", Quantity: 1}},
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), calls.Load())
	require.Equal(t, catalog.Decimal("0"), exemptRes.TaxAmount)
	require.Equal(t, catalog.Decimal("0"), exemptRes.TaxInclusiveAmount)
	require.Len(t, exemptRes.Lines, 1)
	require.Equal(t, billing.TaxabilityExempt, exemptRes.Lines[0].TaxabilityReason)

	exemptInvID := billing.InvoiceID(uuid.New())
	exemptCommit, err := client.Commit(context.Background(), billing.TaxCommitRequest{
		InvoiceID: exemptInvID,
		Currency:  "USD",
		TaxExempt: billing.TaxExemptExempt,
		Lines:     []billing.TaxCommitLine{{Position: 0, TaxableAmount: "50.00", Quantity: 1}},
	})
	require.NoError(t, err)
	require.Equal(t, "exempt_inv_"+exemptInvID.String(), exemptCommit.TransactionID)
	require.Equal(t, int32(0), calls.Load())

	exemptRevByFlag, err := client.Reverse(context.Background(), billing.TaxReversalRequest{
		InvoiceID:             exemptInvID,
		ExternalTransactionID: exemptCommit.TransactionID,
		IsVoid:                true,
		IsFull:                true,
		Reference:             "void:exempt",
		Currency:              "USD",
		TaxExempt:             billing.TaxExemptExempt,
	})
	require.NoError(t, err)
	require.Equal(t, "exempt_rev_"+exemptInvID.String()+"_void_exempt", exemptRevByFlag.ReversalID)
	require.Equal(t, int32(0), calls.Load())

	// Even when TaxExempt is omitted on Reverse, an exempt_ ExternalTransactionID short-circuits.
	exemptRevByPrefix, err := client.Reverse(context.Background(), billing.TaxReversalRequest{
		InvoiceID:             exemptInvID,
		ExternalTransactionID: exemptCommit.TransactionID,
		IsVoid:                true,
		IsFull:                true,
		Reference:             "void:prefix",
		Currency:              "USD",
	})
	require.NoError(t, err)
	require.Equal(t, "exempt_rev_"+exemptInvID.String()+"_void_prefix", exemptRevByPrefix.ReversalID)
	require.Equal(t, int32(0), calls.Load())

	// 2. TaxExemptReverse sends vatId to Anrok and maps reverse-charge response.
	revRes, err := client.Calculate(context.Background(), billing.TaxCalculationRequest{
		Currency:      "EUR",
		Address:       &billing.TaxAddress{Country: "DE", City: "Berlin"},
		CustomerTaxID: &billing.TaxID{Type: "eu_vat", Value: "DE123456789"},
		TaxExempt:     billing.TaxExemptReverse,
		Behavior:      billing.TaxBehaviorExclusive,
		Lines:         []billing.TaxCalculationLine{{Position: 0, Amount: "50.00", Quantity: 1}},
	})
	require.NoError(t, err)
	require.Equal(t, int32(1), calls.Load())
	require.Equal(t, "DE123456789", gotVatID)
	require.Equal(t, catalog.Decimal("0"), revRes.TaxAmount)
	require.Len(t, revRes.Lines, 1)
	require.Equal(t, billing.TaxabilityReverseCharge, revRes.Lines[0].TaxabilityReason)
	require.Equal(t, billing.TaxTypeVAT, revRes.Lines[0].TaxType)

	// 3. Anrok-side exemption certificate (TaxExemptNone) maps customerExempt -> TaxabilityExempt.
	certRes, err := client.Calculate(context.Background(), billing.TaxCalculationRequest{
		Currency:  "USD",
		Address:   &billing.TaxAddress{Country: "US", State: "TX"},
		TaxExempt: billing.TaxExemptNone,
		Behavior:  billing.TaxBehaviorExclusive,
		Lines:     []billing.TaxCalculationLine{{Position: 0, Amount: "50.00", Quantity: 1}},
	})
	require.NoError(t, err)
	require.Equal(t, int32(2), calls.Load())
	require.Equal(t, catalog.Decimal("0"), certRes.TaxAmount)
	require.Len(t, certRes.Lines, 1)
	require.Equal(t, billing.TaxabilityExempt, certRes.Lines[0].TaxabilityReason)
}

func TestCalculateShippingLineAndProductIDFallbackPriority(t *testing.T) {
	var sent transactionRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&sent))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id": "eph_ship_1",
			"taxAmountToCollect": 350,
			"lineItems": [
				{
					"id": "line-0",
					"taxAmountToCollect": 100,
					"preTaxAmount": "1000",
					"jurises": [{"name": "TX", "taxes": [{"taxName": "Sales Tax", "taxableAmount": "1000", "taxAmount": "100", "taxRate": "0.1"}]}]
				},
				{
					"id": "line-1",
					"taxAmountToCollect": 100,
					"preTaxAmount": "1000",
					"jurises": [{"name": "TX", "taxes": [{"taxName": "Sales Tax", "taxableAmount": "1000", "taxAmount": "100", "taxRate": "0.1"}]}]
				},
				{
					"id": "line-2",
					"taxAmountToCollect": 100,
					"preTaxAmount": "1000",
					"jurises": [{"name": "TX", "taxes": [{"taxName": "Sales Tax", "taxableAmount": "1000", "taxAmount": "100", "taxRate": "0.1"}]}]
				},
				{
					"id": "shipping",
					"taxAmountToCollect": 50,
					"preTaxAmount": "500",
					"jurises": [{"name": "TX", "taxes": [{"taxName": "Sales Tax", "taxableAmount": "500", "taxAmount": "50", "taxRate": "0.1"}]}]
				}
			]
		}`))
	}))
	defer srv.Close()

	client := newTestClient(t, srv.URL, "anrok_test_ship", "cfg-default-prod")
	res, err := client.Calculate(context.Background(), billing.TaxCalculationRequest{
		Currency:        "USD",
		Address:         &billing.TaxAddress{Country: "US", State: "TX"},
		Behavior:        billing.TaxBehaviorExclusive,
		ShippingAmount:  "5.00",
		ShippingTaxCode: "shipping-ground",
		Lines: []billing.TaxCalculationLine{
			{Position: 0, TaxCode: "explicit-code", ProductKey: "ignored-key", Amount: "10.00", Quantity: 1},
			{Position: 1, ProductKey: "key-fallback", Amount: "10.00", Quantity: 1},
			{Position: 2, Amount: "10.00", Quantity: 1},
		},
	})
	require.NoError(t, err)
	require.Len(t, sent.LineItems, 4)
	require.Equal(t, "explicit-code", sent.LineItems[0].ProductExternalID)
	require.Equal(t, "key-fallback", sent.LineItems[1].ProductExternalID)
	require.Equal(t, "cfg-default-prod", sent.LineItems[2].ProductExternalID)
	require.Equal(t, "shipping-ground", sent.LineItems[3].ProductExternalID)
	require.Equal(t, int64(500), sent.LineItems[3].Amount)

	require.Equal(t, catalog.Decimal("3.5"), res.TaxAmount)
	require.Len(t, res.Lines, 4)
	require.NotNil(t, res.Lines[0].LinePosition)
	require.Equal(t, 0, *res.Lines[0].LinePosition)
	require.Nil(t, res.Lines[3].LinePosition, "shipping tax line must have nil LinePosition")
	require.Equal(t, catalog.Decimal("0.5"), res.Lines[3].TaxAmount)
	require.Contains(t, strings.ToLower(res.Lines[3].DisplayName), "shipping")

	// When DefaultProductID is empty, fallback is "default"; shippingProductID
	// never falls back to a general product DefaultProductID.
	noDefault := newTestClient(t, srv.URL, "anrok_test_ship", "")
	require.Equal(t, "default", noDefault.productID("", ""))
	require.Equal(t, "shipping", noDefault.shippingProductID(""))
	require.Equal(t, "shipping", client.shippingProductID(""))
}

func TestCommitCreateOrUpdate(t *testing.T) {
	var gotPath string
	var gotIdemKey string
	var gotReq transactionRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotIdemKey = r.Header.Get("Idempotency-Key")
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotReq))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":                 gotReq.ID,
			"version":            1,
			"taxAmountToCollect": 950,
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv.URL, "anrok_test_commit", "default-sku")
	invID := billing.InvoiceID(uuid.New())
	cid := billing.CustomerID(uuid.New())

	res, err := client.Commit(context.Background(), billing.TaxCommitRequest{
		MerchantID:      billing.MerchantID(uuid.New()),
		InvoiceID:       invID,
		CustomerID:      cid,
		CustomerName:    "Acme GmbH",
		Behavior:        billing.TaxBehaviorExclusive,
		Currency:        "USD",
		ShippingAmount:  "10.00",
		ShippingTaxCode: "shipping-ground",
		Address:         &billing.TaxAddress{Country: "US", State: "NY", PostalCode: "10001"},
		CustomerTaxID:   &billing.TaxID{Type: "us_ein", Value: "12-3456789"},
		Lines: []billing.TaxCommitLine{
			{Position: 0, TaxCode: "saas-core", Quantity: 3, TaxableAmount: "100.00"},
			{Position: 0, TaxCode: "saas-addon", Quantity: 1, TaxableAmount: "20.00"},
		},
		CommittedAt: time.Date(2026, 12, 7, 14, 0, 0, 0, time.UTC),
	})
	require.NoError(t, err)
	expectedID := "inv_" + invID.String()
	require.Equal(t, pathCreateOrUpdate, gotPath)
	require.Equal(t, expectedID, gotIdemKey)
	require.Equal(t, expectedID, gotReq.ID)
	require.Equal(t, expectedID, res.TransactionID)
	require.Equal(t, "2026-12-07", gotReq.AccountingDate)
	require.Equal(t, "USD", gotReq.CurrencyCode)
	require.Equal(t, cid.String(), gotReq.CustomerID)
	require.Equal(t, "Acme GmbH", gotReq.CustomerName)
	require.Equal(t, "12-3456789", gotReq.VatID)
	require.Len(t, gotReq.LineItems, 3)
	require.Equal(t, "line-0", gotReq.LineItems[0].ID)
	require.Equal(t, int64(10000), gotReq.LineItems[0].Amount)
	require.Equal(t, "3", gotReq.LineItems[0].Quantity)
	require.Equal(t, "line-0-1", gotReq.LineItems[1].ID, "duplicate Position must be deduplicated")
	require.Equal(t, int64(2000), gotReq.LineItems[1].Amount)
	require.Equal(t, "shipping", gotReq.LineItems[2].ID)
	require.Equal(t, "shipping-ground", gotReq.LineItems[2].ProductExternalID)
	require.Equal(t, int64(1000), gotReq.LineItems[2].Amount)

	// When ShippingTaxCode is omitted on Commit, shipping falls back to "shipping" (not DefaultProductID).
	_, err = client.Commit(context.Background(), billing.TaxCommitRequest{
		InvoiceID:      billing.InvoiceID(uuid.New()),
		Currency:       "USD",
		ShippingAmount: "5.00",
		Lines:          []billing.TaxCommitLine{{Position: 0, TaxableAmount: "10.00", Quantity: 1}},
	})
	require.NoError(t, err)
	require.Equal(t, "shipping", gotReq.LineItems[1].ProductExternalID)
}

func TestReverseVoidFullNegationAndIdempotentConflict(t *testing.T) {
	var callNum atomic.Int32
	var gotNeg negationRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, pathCreateNegation, r.URL.Path)
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotNeg))
		n := callNum.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":      gotNeg.NewTransactionID,
				"version": 1,
			})
			return
		}
		// Second attempt returns 409 already negated -> treated as idempotent success.
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"code":"transactionAlreadyNegated","message":"transaction has already been negated"}`))
	}))
	defer srv.Close()

	client := newTestClient(t, srv.URL, "anrok_test_void", "")
	invID := billing.InvoiceID(uuid.New())

	req := billing.TaxReversalRequest{
		InvoiceID:             invID,
		ExternalTransactionID: "inv_" + invID.String(),
		IsVoid:                true,
		IsFull:                true,
		Reference:             "void:42",
		Currency:              "USD",
		ReversedAt:            time.Date(2026, 12, 7, 16, 0, 0, 0, time.UTC),
	}

	res1, err := client.Reverse(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, "inv_"+invID.String(), gotNeg.OriginalTransactionID)
	require.Equal(t, "rev_"+invID.String()+"_void_42", gotNeg.NewTransactionID)
	require.Equal(t, gotNeg.NewTransactionID, res1.ReversalID)

	// Retry hitting 409 already negated succeeds idempotently with same ReversalID.
	res2, err := client.Reverse(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, res1.ReversalID, res2.ReversalID)

	// Fallback originalTransactionId when ExternalTransactionID is omitted.
	req.ExternalTransactionID = ""
	res3, err := client.Reverse(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, "inv_"+invID.String(), gotNeg.OriginalTransactionID)
	require.Equal(t, res1.ReversalID, res3.ReversalID)
}

func TestReversePartialCreditNoteAndPartialRefund(t *testing.T) {
	var gotReqs []transactionRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, pathCreateOrUpdate, r.URL.Path)
		var req transactionRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		gotReqs = append(gotReqs, req)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": req.ID, "version": 1})
	}))
	defer srv.Close()

	client := newTestClient(t, srv.URL, "anrok_test_partial", "default-saas")
	invID := billing.InvoiceID(uuid.New())
	cid := billing.CustomerID(uuid.New())

	// 1. Partial credit note with explicit lines.
	cnRes, err := client.Reverse(context.Background(), billing.TaxReversalRequest{
		InvoiceID:  invID,
		CustomerID: cid,
		Behavior:   billing.TaxBehaviorExclusive,
		Reference:  "CN-2026-0001",
		Currency:   "USD",
		Address:    &billing.TaxAddress{Country: "US", State: "CA", PostalCode: "94104"},
		ReversedAt: time.Date(2026, 12, 7, 17, 0, 0, 0, time.UTC),
		Lines: []billing.TaxReversalLine{
			{Position: 0, TaxCode: "saas-pro", Quantity: 1, Subtotal: "25.00", TaxAmount: "2.16"},
		},
	})
	require.NoError(t, err)
	require.Equal(t, "rev_"+invID.String()+"_CN-2026-0001", cnRes.ReversalID)

	// 2. Partial standalone refund without lines (exclusive: subtotal derived from Amount - TaxAmount).
	refRes, err := client.Reverse(context.Background(), billing.TaxReversalRequest{
		InvoiceID:  invID,
		CustomerID: cid,
		Behavior:   billing.TaxBehaviorExclusive,
		Reference:  "pmt_partial_1",
		Currency:   "USD",
		Amount:     "54.13",
		TaxAmount:  "4.13",
		ReversedAt: time.Date(2026, 12, 7, 18, 0, 0, 0, time.UTC),
	})
	require.NoError(t, err)
	require.Equal(t, "rev_"+invID.String()+"_pmt_partial_1", refRes.ReversalID)

	// 3. Partial standalone refund without lines (inclusive: full gross negated with isTaxIncludedInAmount=true).
	inclRes, err := client.Reverse(context.Background(), billing.TaxReversalRequest{
		InvoiceID:          invID,
		CustomerID:         cid,
		Behavior:           billing.TaxBehaviorInclusive,
		Reference:          "pmt_incl_1",
		Currency:           "EUR",
		Subtotal:           "60.00",
		Amount:             "60.00",
		TaxInclusiveAmount: "10.00",
		ReversedAt:         time.Date(2026, 12, 7, 18, 30, 0, 0, time.UTC),
	})
	require.NoError(t, err)
	require.Equal(t, "rev_"+invID.String()+"_pmt_incl_1", inclRes.ReversalID)

	require.Len(t, gotReqs, 3)
	require.Equal(t, int64(-2500), gotReqs[0].LineItems[0].Amount)
	require.False(t, gotReqs[0].LineItems[0].IsTaxIncludedInAmount)
	require.Equal(t, "saas-pro", gotReqs[0].LineItems[0].ProductExternalID)

	require.Equal(t, int64(-5000), gotReqs[1].LineItems[0].Amount)
	require.False(t, gotReqs[1].LineItems[0].IsTaxIncludedInAmount)
	require.Equal(t, "default-saas", gotReqs[1].LineItems[0].ProductExternalID)

	require.Equal(t, int64(-6000), gotReqs[2].LineItems[0].Amount)
	require.True(t, gotReqs[2].LineItems[0].IsTaxIncludedInAmount)
}

func TestErrorClassificationAndZeroSecretLeakage(t *testing.T) {
	const secretKey = "anrok_live_super_secret_token_999"

	cases := []struct {
		name       string
		status     int
		body       string
		retryAfter string
		retryable  bool
	}{
		{
			name:      "401 unauthorized non-retryable and strips secret",
			status:    http.StatusUnauthorized,
			body:      `{"code":"unauthorized","message":"Bearer anrok_live_super_secret_token_999 invalid"}`,
			retryable: false,
		},
		{
			name:      "403 forbidden non-retryable",
			status:    http.StatusForbidden,
			body:      `{"code":"forbidden","message":"access denied"}`,
			retryable: false,
		},
		{
			name:      "400 bad request non-retryable",
			status:    http.StatusBadRequest,
			body:      `{"code":"productExternalIdUnknown","message":"unknown product"}`,
			retryable: false,
		},
		{
			name:      "422 unprocessable entity non-retryable",
			status:    http.StatusUnprocessableEntity,
			body:      `{"code":"invalidAddress","message":"address unresolved"}`,
			retryable: false,
		},
		{
			name:       "429 rate limited retryable with Retry-After",
			status:     http.StatusTooManyRequests,
			body:       `{"code":"rate_limited","message":"slow down"}`,
			retryAfter: "30",
			retryable:  true,
		},
		{
			name:      "503 service unavailable retryable",
			status:    http.StatusServiceUnavailable,
			body:      `{"code":"unavailable","message":"try again"}`,
			retryable: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			client := newTestClient(t, srv.URL, secretKey, "")
			_, err := client.Calculate(context.Background(), billing.TaxCalculationRequest{
				Currency: "USD",
				Address:  &billing.TaxAddress{Country: "US", State: "CA"},
				Lines:    []billing.TaxCalculationLine{{Position: 0, Amount: "10.00", Quantity: 1}},
			})
			require.Error(t, err)
			require.NotContains(t, err.Error(), secretKey, "API key must never leak in error string")

			var te *taxhttp.Error
			require.ErrorAs(t, err, &te)
			require.Equal(t, ProviderName, te.Provider)
			require.Equal(t, tc.status, te.StatusCode)
			require.Equal(t, tc.retryable, taxhttp.IsRetryable(err))
			require.Equal(t, !tc.retryable, taxhttp.IsNonRetryable(err))
			require.NotContains(t, te.Message, secretKey, "API key must never leak in error message")
			if tc.retryAfter == "30" {
				require.Equal(t, 30*time.Second, te.RetryAfter)
			}
		})
	}
}

func TestCalculateRefusesMalformedAnrokResponses(t *testing.T) {
	badBodies := []struct {
		name string
		body string
	}{
		{
			name: "negative line tax",
			body: `{"taxAmountToCollect":-10,"lineItems":[{"id":"line-0","taxAmountToCollect":-10}]}`,
		},
		{
			name: "top-level mismatch with line sum",
			body: `{"taxAmountToCollect":500,"lineItems":[{"id":"line-0","taxAmountToCollect":100}]}`,
		},
		{
			name: "unknown line id",
			body: `{"taxAmountToCollect":100,"lineItems":[{"id":"line-999","taxAmountToCollect":100}]}`,
		},
		{
			name: "duplicate line id",
			body: `{"taxAmountToCollect":200,"lineItems":[{"id":"line-0","taxAmountToCollect":100},{"id":"line-0","taxAmountToCollect":100}]}`,
		},
	}

	for _, tc := range badBodies {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			client := newTestClient(t, srv.URL, "anrok_test_bad", "")
			_, err := client.Calculate(context.Background(), billing.TaxCalculationRequest{
				Currency: "USD",
				Address:  &billing.TaxAddress{Country: "US", State: "CA"},
				Lines:    []billing.TaxCalculationLine{{Position: 0, Amount: "10.00", Quantity: 1}},
			})
			require.Error(t, err)
			require.True(t, taxhttp.IsNonRetryable(err))
		})
	}
}

func TestNewRequiresAPIKey(t *testing.T) {
	_, err := New(Config{APIKey: "   "})
	require.ErrorContains(t, err, "api_key")
}

func TestReverseNegationRefusesNonAlreadyNegatedConflicts(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{name: "empty 409 body", body: ""},
		{name: "generic conflict", body: `{"code":"conflict","message":"conflict"}`},
		{name: "locked transaction", body: `{"code":"transactionLocked","message":"cannot negate locked transaction"}`},
		{name: "duplicate newTransactionId", body: `{"code":"duplicateTransactionId","message":"newTransactionId already exists"}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			client := newTestClient(t, srv.URL, "anrok_test_409", "")
			_, err := client.Reverse(context.Background(), billing.TaxReversalRequest{
				InvoiceID:             billing.InvoiceID(uuid.New()),
				ExternalTransactionID: "inv_123",
				IsVoid:                true,
				IsFull:                true,
				Reference:             "void:99",
				Currency:              "USD",
			})
			require.Error(t, err)
			require.True(t, taxhttp.IsNonRetryable(err))
		})
	}
}

func TestCalculateAdversarialDecimalsDivergentTotalsMixedIDsAndZeroTaxComponents(t *testing.T) {
	t.Run("huge scientific exponent rejected without OOM", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"taxAmountToCollect": 100,
				"lineItems": [{
					"id": "line-0",
					"taxAmountToCollect": 100,
					"jurises": [{"name": "CA", "taxes": [{"taxName": "Tax", "taxAmount": "1e100000000", "taxRate": "0.1"}]}]
				}]
			}`))
		}))
		defer srv.Close()

		client := newTestClient(t, srv.URL, "anrok_test_dos", "")
		_, err := client.Calculate(context.Background(), billing.TaxCalculationRequest{
			Currency: "USD",
			Lines:    []billing.TaxCalculationLine{{Position: 0, Amount: "10.00", Quantity: 1}},
		})
		require.Error(t, err)
		require.True(t, taxhttp.IsNonRetryable(err))
	})

	t.Run("oversized decimal rejected", func(t *testing.T) {
		huge := strings.Repeat("9", 70)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"taxAmountToCollect":100,"lineItems":[{"id":"line-0","taxAmountToCollect":100,"jurises":[{"name":"CA","taxes":[{"taxName":"Tax","taxAmount":"` + huge + `","taxRate":"0.1"}]}]}]}`))
		}))
		defer srv.Close()

		client := newTestClient(t, srv.URL, "anrok_test_dos2", "")
		_, err := client.Calculate(context.Background(), billing.TaxCalculationRequest{
			Currency: "USD",
			Lines:    []billing.TaxCalculationLine{{Position: 0, Amount: "10.00", Quantity: 1}},
		})
		require.Error(t, err)
		require.True(t, taxhttp.IsNonRetryable(err))
	})

	t.Run("divergent single and multi-component sums rejected", func(t *testing.T) {
		for _, body := range []string{
			`{"taxAmountToCollect":722,"lineItems":[{"id":"line-0","taxAmountToCollect":722,"jurises":[{"name":"CA","taxes":[{"taxName":"Tax","taxAmount":"100","taxRate":"0.07"}]}]}]}`,
			`{"taxAmountToCollect":10000,"lineItems":[{"id":"line-0","taxAmountToCollect":10000,"jurises":[{"name":"CA","taxes":[{"taxName":"State","taxAmount":"100","taxRate":"0.05"},{"taxName":"Local","taxAmount":"100","taxRate":"0.05"}]}]}]}`,
		} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(body))
			}))
			client := newTestClient(t, srv.URL, "anrok_test_div", "")
			_, err := client.Calculate(context.Background(), billing.TaxCalculationRequest{
				Currency: "USD",
				Lines:    []billing.TaxCalculationLine{{Position: 0, Amount: "100.00", Quantity: 1}},
			})
			srv.Close()
			require.Error(t, err)
			require.True(t, taxhttp.IsNonRetryable(err))
		}
	})

	t.Run("mixed ID and positional duplicate line matching refused", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"taxAmountToCollect": 200,
				"lineItems": [
					{"id": "line-1", "taxAmountToCollect": 100},
					{"id": "", "taxAmountToCollect": 100}
				]
			}`))
		}))
		defer srv.Close()

		client := newTestClient(t, srv.URL, "anrok_test_mixed", "")
		_, err := client.Calculate(context.Background(), billing.TaxCalculationRequest{
			Currency: "USD",
			Lines: []billing.TaxCalculationLine{
				{Position: 0, Amount: "10.00", Quantity: 1},
				{Position: 1, Amount: "10.00", Quantity: 1},
			},
		})
		require.Error(t, err)
		require.True(t, taxhttp.IsNonRetryable(err))
		require.ErrorContains(t, err, "duplicate")
	})

	t.Run("explicit zero taxAmount component excluded even with positive rate", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"taxAmountToCollect": 825,
				"lineItems": [{
					"id": "line-0",
					"taxAmountToCollect": 825,
					"preTaxAmount": "10000",
					"jurises": [
						{"name": "State", "taxes": [{"taxName": "Sales Tax", "taxAmount": "825", "taxRate": "0.0825"}]},
						{"name": "District", "taxes": [{"taxName": "Special", "taxAmount": "0", "taxRate": "0.01"}]}
					]
				}]
			}`))
		}))
		defer srv.Close()

		client := newTestClient(t, srv.URL, "anrok_test_zero", "")
		res, err := client.Calculate(context.Background(), billing.TaxCalculationRequest{
			Currency: "USD",
			Address:  &billing.TaxAddress{Country: "US", State: "TX"},
			Lines:    []billing.TaxCalculationLine{{Position: 0, Amount: "100.00", Quantity: 1}},
		})
		require.NoError(t, err)
		require.Len(t, res.Lines, 1)
		require.Equal(t, "State", res.Lines[0].Jurisdiction)
		require.Equal(t, catalog.Decimal("8.25"), res.Lines[0].TaxAmount)
	})
}

func TestRejectsDirectNonFiatCryptoCurrencyAndSupports3DecimalKWD(t *testing.T) {
	var gotReqs []transactionRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req transactionRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		gotReqs = append(gotReqs, req)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == pathCreateEphemeral {
			_, _ = w.Write([]byte(`{
				"id": "eph_kwd_1",
				"taxAmountToCollect": 500,
				"lineItems": [{
					"id": "line-0",
					"taxAmountToCollect": 500,
					"preTaxAmount": "10000",
					"jurises": [{"name": "Kuwait", "taxes": [{"taxName": "VAT", "taxType": "VAT", "taxableAmount": "10000", "taxAmount": "500", "taxRate": "0.05"}]}]
				}]
			}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": req.ID, "version": 1})
	}))
	defer srv.Close()

	client := newTestClient(t, srv.URL, "anrok_test_cur", "default-saas")

	// Direct SOL must be rejected without calling Anrok.
	_, err := client.Calculate(context.Background(), billing.TaxCalculationRequest{
		Currency: "SOL",
		Lines:    []billing.TaxCalculationLine{{Position: 0, Amount: "1", Quantity: 1}},
	})
	require.Error(t, err)
	require.True(t, taxhttp.IsNonRetryable(err))
	require.ErrorContains(t, err, "non-fiat")

	_, err = client.Commit(context.Background(), billing.TaxCommitRequest{
		InvoiceID: billing.InvoiceID(uuid.New()),
		Currency:  "SOL",
		Lines:     []billing.TaxCommitLine{{Position: 0, TaxableAmount: "1", Quantity: 1}},
	})
	require.Error(t, err)
	require.True(t, taxhttp.IsNonRetryable(err))

	_, err = client.Reverse(context.Background(), billing.TaxReversalRequest{
		InvoiceID: billing.InvoiceID(uuid.New()),
		Reference: "cn_sol",
		Currency:  "SOL",
		Subtotal:  "1",
	})
	require.Error(t, err)
	require.True(t, taxhttp.IsNonRetryable(err))
	require.Empty(t, gotReqs)

	// 3-decimal KWD Calculate, Commit, and partial Reverse (with duplicate Position dedup).
	calcRes, err := client.Calculate(context.Background(), billing.TaxCalculationRequest{
		Currency: "KWD",
		Address:  &billing.TaxAddress{Country: "KW"},
		Behavior: billing.TaxBehaviorExclusive,
		Lines:    []billing.TaxCalculationLine{{Position: 0, Amount: "10.000", Quantity: 1}},
	})
	require.NoError(t, err)
	require.Equal(t, catalog.Decimal("0.5"), calcRes.TaxAmount)
	require.Equal(t, catalog.Decimal("10"), calcRes.Lines[0].TaxableAmount)
	require.Equal(t, int64(10000), gotReqs[0].LineItems[0].Amount)

	invID := billing.InvoiceID(uuid.New())
	commitRes, err := client.Commit(context.Background(), billing.TaxCommitRequest{
		InvoiceID: invID,
		Currency:  "KWD",
		Lines:     []billing.TaxCommitLine{{Position: 0, TaxableAmount: "10.250", Quantity: 1}},
	})
	require.NoError(t, err)
	require.Equal(t, "inv_"+invID.String(), commitRes.TransactionID)
	require.Equal(t, int64(10250), gotReqs[1].LineItems[0].Amount)

	revRes, err := client.Reverse(context.Background(), billing.TaxReversalRequest{
		InvoiceID: invID,
		Reference: "cn_kwd",
		Currency:  "KWD",
		Lines: []billing.TaxReversalLine{
			{Position: 0, Subtotal: "2.125", Quantity: 1},
			{Position: 0, Subtotal: "1.000", Quantity: 1},
		},
	})
	require.NoError(t, err)
	require.Equal(t, "rev_"+invID.String()+"_cn_kwd", revRes.ReversalID)
	require.Len(t, gotReqs[2].LineItems, 2)
	require.Equal(t, "rev-line-0", gotReqs[2].LineItems[0].ID)
	require.Equal(t, int64(-2125), gotReqs[2].LineItems[0].Amount)
	require.Equal(t, "rev-line-0-1", gotReqs[2].LineItems[1].ID)
	require.Equal(t, int64(-1000), gotReqs[2].LineItems[1].Amount)
}
