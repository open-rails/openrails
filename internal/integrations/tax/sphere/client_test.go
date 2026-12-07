package sphere_test

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/integrations/tax/sphere"
	"github.com/open-rails/openrails/internal/integrations/tax/taxhttp"
	"github.com/open-rails/openrails/internal/shared/httpx"
)

func loopbackPolicy() httpx.Policy {
	return httpx.Policy{
		Allow: func(ip net.IP) bool { return ip != nil && ip.IsLoopback() },
	}
}

func newTestClient(t *testing.T, baseURL, apiKey, defaultProductID string) *sphere.Client {
	t.Helper()
	client, err := sphere.NewClient(sphere.Config{
		BaseURL:               baseURL,
		APIKey:                apiKey,
		DefaultProductID:      defaultProductID,
		ProviderKey:           "sphere-primary",
		Policy:                loopbackPolicy(),
		AllowInsecureLoopback: true,
	})
	require.NoError(t, err)
	return client
}

func TestCalculateExclusiveUSSalesTaxShippingAndProductFallback(t *testing.T) {
	const apiKey = "sph_test_key_exclusive_us"
	var gotBody map[string]any
	var gotHeaderKey string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "/calculate_tax", r.URL.Path)
		gotHeaderKey = r.Header.Get("X-API-KEY")
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"message": "Tax calculated successfully",
			"data": map[string]any{
				"sphere_tax_calculation_id": "cfd1e35a-ccb8-4bf1-86ed-49e332be220b",
				"lines": []map[string]any{
					{
						"id":             "line_0",
						"calculation_id": "sph_line_calc_0",
						"tax_amounts": []map[string]any{
							{
								"amount":         600,
								"taxable_amount": 10000,
								"tax_rate": map[string]any{
									"percentage":        6.0,
									"inclusive":         false,
									"display_name":      "California State Tax",
									"jurisdiction":      "California",
									"country":           "US",
									"state":             "CA",
									"tax_type":          "sales_tax",
									"taxability_reason": "standard_rated",
								},
							},
							{
								"amount":         225,
								"taxable_amount": 10000,
								"tax_rate": map[string]any{
									"percentage":        2.25,
									"inclusive":         false,
									"display_name":      "San Francisco County Tax",
									"jurisdiction":      "San Francisco",
									"country":           "US",
									"state":             "CA",
									"tax_type":          "sales_tax",
									"taxability_reason": "standard_rated",
								},
							},
						},
					},
					{
						"id":             "line_1",
						"calculation_id": "sph_line_calc_1",
						"tax_amounts": []map[string]any{
							{
								"amount":         413,
								"taxable_amount": 5000,
								"tax_rate": map[string]any{
									"percentage":        8.25,
									"inclusive":         false,
									"display_name":      "CA Combined Tax",
									"jurisdiction":      "California",
									"country":           "US",
									"state":             "CA",
									"tax_type":          "sales_tax",
									"taxability_reason": "standard_rated",
								},
							},
						},
					},
					{
						"id":             "shipping",
						"calculation_id": "sph_line_calc_ship",
						"tax_amounts": []map[string]any{
							{
								"amount":         83,
								"taxable_amount": 1000,
								"tax_rate": map[string]any{
									"percentage":        8.25,
									"inclusive":         false,
									"display_name":      "CA Shipping Tax",
									"jurisdiction":      "California",
									"country":           "US",
									"state":             "CA",
									"tax_type":          "sales_tax",
									"taxability_reason": "standard_rated",
								},
							},
						},
					},
				},
			},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv.URL, apiKey, "prod_fallback_saas")
	custID := billing.CustomerID(uuid.New())

	res, err := client.Calculate(context.Background(), billing.TaxCalculationRequest{
		CustomerID:   custID,
		Currency:     "USD",
		CalculatedAt: time.Date(2026, 12, 6, 15, 30, 0, 0, time.UTC),
		Behavior:     billing.TaxBehaviorExclusive,
		Address: &billing.TaxAddress{
			Line1:      "123 Market St",
			City:       "San Francisco",
			State:      "CA",
			PostalCode: "94105",
			Country:    "us",
		},
		ShippingAmount:  "10.00",
		ShippingTaxCode: "prod_shipping",
		Lines: []billing.TaxCalculationLine{
			{
				Position:   0,
				ProductKey: "pro-plan",
				TaxCode:    "prod_explicit_tax_code",
				Amount:     "100.00",
			},
			{
				Position: 1,
				Amount:   "50.00", // no TaxCode, no ProductKey -> uses default_product_id
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t, apiKey, gotHeaderKey)
	require.Equal(t, "usd", gotBody["currency"])
	require.Equal(t, true, gotBody["include_taxability_reason"])
	require.Equal(t, custID.String(), gotBody["customer_id"])

	lineItems, ok := gotBody["line_items"].([]any)
	require.True(t, ok)
	require.Len(t, lineItems, 3)
	l0 := lineItems[0].(map[string]any)
	require.Equal(t, "line_0", l0["id"])
	require.Equal(t, float64(10000), l0["amount"])
	require.Equal(t, "prod_explicit_tax_code", l0["product_id"])
	l1 := lineItems[1].(map[string]any)
	require.Equal(t, "line_1", l1["id"])
	require.Equal(t, float64(5000), l1["amount"])
	require.Equal(t, "prod_fallback_saas", l1["product_id"])
	lShip := lineItems[2].(map[string]any)
	require.Equal(t, "shipping", lShip["id"])
	require.Equal(t, float64(1000), lShip["amount"])
	require.Equal(t, "prod_shipping", lShip["product_id"])

	require.Equal(t, "sphere-primary", res.ProviderKey)
	require.Equal(t, "cfd1e35a-ccb8-4bf1-86ed-49e332be220b", res.CalculationID)
	require.Equal(t, catalog.Decimal("13.21"), res.TaxAmount)
	require.Equal(t, catalog.Decimal("0"), res.TaxInclusiveAmount)
	require.Len(t, res.Lines, 4)

	require.NotNil(t, res.Lines[0].LinePosition)
	require.Equal(t, 0, *res.Lines[0].LinePosition)
	require.Equal(t, 60_000, res.Lines[0].RatePPM)
	require.Equal(t, catalog.Decimal("6"), res.Lines[0].TaxAmount)
	require.Equal(t, "sph_line_calc_0", res.Lines[0].ProviderRef)
	require.Equal(t, billing.TaxTypeSalesTax, res.Lines[0].TaxType)
	require.Equal(t, billing.TaxabilityStandard, res.Lines[0].TaxabilityReason)

	require.Equal(t, 22_500, res.Lines[1].RatePPM)
	require.Equal(t, catalog.Decimal("2.25"), res.Lines[1].TaxAmount)

	require.NotNil(t, res.Lines[2].LinePosition)
	require.Equal(t, 1, *res.Lines[2].LinePosition)
	require.Equal(t, "sph_line_calc_1", res.Lines[2].ProviderRef)

	require.Nil(t, res.Lines[3].LinePosition)
	require.Equal(t, catalog.Decimal("0.83"), res.Lines[3].TaxAmount)
	require.Equal(t, "sph_line_calc_ship", res.Lines[3].ProviderRef)
}

func TestCalculateInclusiveVATAndZeroDecimalJPY(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Currency  string `json:"currency"`
			LineItems []struct {
				ID           string `json:"id"`
				Amount       int64  `json:"amount"`
				TaxInclusive bool   `json:"tax_inclusive"`
			} `json:"line_items"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		w.Header().Set("Content-Type", "application/json")

		if body.Currency == "eur" {
			require.True(t, body.LineItems[0].TaxInclusive)
			require.Equal(t, int64(11900), body.LineItems[0].Amount)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"message": "ok",
				"data": map[string]any{
					"sphere_tax_calculation_id": "calc_de_vat_1",
					"lines": []map[string]any{
						{
							"id":             "line_0",
							"calculation_id": "vat_line_0",
							"tax_amounts": []map[string]any{
								{
									"amount":         1900,
									"taxable_amount": 10000,
									"tax_rate": map[string]any{
										"percentage":        19.0,
										"inclusive":         true,
										"display_name":      "Germany VAT",
										"jurisdiction":      "Germany",
										"country":           "DE",
										"tax_type":          "vat",
										"taxability_reason": "standard_rated",
									},
								},
							},
						},
					},
				},
			})
			return
		}

		// Zero-decimal JPY
		require.Equal(t, "jpy", body.Currency)
		require.Equal(t, int64(10000), body.LineItems[0].Amount)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"message": "ok",
			"data": map[string]any{
				"sphere_tax_calculation_id": "calc_jp_jct_1",
				"lines": []map[string]any{
					{
						"id": "line_0",
						"tax_amounts": []map[string]any{
							{
								"amount":         1000,
								"taxable_amount": 10000,
								"tax_rate": map[string]any{
									"percentage":        10.0,
									"inclusive":         false,
									"display_name":      "Japan Consumption Tax",
									"jurisdiction":      "Japan",
									"country":           "JP",
									"tax_type":          "jct",
									"taxability_reason": "standard_rated",
								},
							},
						},
					},
				},
			},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv.URL, "sph_test_vat", "prod_default")

	eurRes, err := client.Calculate(context.Background(), billing.TaxCalculationRequest{
		Currency: "EUR",
		Behavior: billing.TaxBehaviorInclusive,
		Address:  &billing.TaxAddress{City: "Berlin", PostalCode: "10115", Country: "DE"},
		Lines: []billing.TaxCalculationLine{
			{Position: 0, ProductKey: "eu-sub", Amount: "119.00"},
		},
	})
	require.NoError(t, err)
	require.Equal(t, "calc_de_vat_1", eurRes.CalculationID)
	require.Equal(t, catalog.Decimal("0"), eurRes.TaxAmount)
	require.Equal(t, catalog.Decimal("19"), eurRes.TaxInclusiveAmount)
	require.Len(t, eurRes.Lines, 1)
	require.True(t, eurRes.Lines[0].Inclusive)
	require.Equal(t, billing.TaxTypeVAT, eurRes.Lines[0].TaxType)
	require.Equal(t, 190_000, eurRes.Lines[0].RatePPM)
	require.Equal(t, "vat_line_0", eurRes.Lines[0].ProviderRef)

	jpyRes, err := client.Calculate(context.Background(), billing.TaxCalculationRequest{
		Currency: "JPY",
		Behavior: billing.TaxBehaviorExclusive,
		Address:  &billing.TaxAddress{Country: "JP"},
		Lines: []billing.TaxCalculationLine{
			{Position: 0, ProductKey: "jp-sub", Amount: "10000"},
		},
	})
	require.NoError(t, err)
	require.Equal(t, catalog.Decimal("1000"), jpyRes.TaxAmount)
	require.Equal(t, billing.TaxTypeOther, jpyRes.Lines[0].TaxType)
	require.Equal(t, "line_0", jpyRes.Lines[0].ProviderRef)
}

func TestCalculateExemptAndReverseCharge(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		w.Header().Set("Content-Type", "application/json")

		if body["tax_id"] == "DE123456789" {
			_, hasExempt := body["tax_exempt"]
			require.False(t, hasExempt, "reverse charge with customer tax_id should let Sphere evaluate VAT ID")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"message": "ok",
				"data": map[string]any{
					"sphere_tax_calculation_id": "calc_rc_1",
					"lines": []map[string]any{
						{
							"id":             "line_0",
							"calculation_id": "rc_line_0",
							"tax_amounts": []map[string]any{
								{
									"amount":         0,
									"taxable_amount": 10000,
									"tax_rate": map[string]any{
										"percentage":        0.0,
										"inclusive":         false,
										"display_name":      "EU Reverse Charge",
										"jurisdiction":      "Germany",
										"country":           "DE",
										"tax_type":          "vat",
										"taxability_reason": "reverse_charge",
									},
								},
							},
						},
					},
				},
			})
			return
		}

		require.Equal(t, true, body["tax_exempt"])
		_ = json.NewEncoder(w).Encode(map[string]any{
			"message": "ok",
			"data": map[string]any{
				"sphere_tax_calculation_id": "calc_exempt_1",
				"lines": []map[string]any{
					{
						"id":             "line_0",
						"calculation_id": "exempt_line_0",
						"tax_amounts":    []any{},
					},
				},
			},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv.URL, "sph_test_ex", "prod_saas")

	rcRes, err := client.Calculate(context.Background(), billing.TaxCalculationRequest{
		Currency:      "EUR",
		Behavior:      billing.TaxBehaviorExclusive,
		TaxExempt:     billing.TaxExemptReverse,
		Address:       &billing.TaxAddress{City: "Berlin", PostalCode: "10115", Country: "DE"},
		CustomerTaxID: &billing.TaxID{Type: "eu_vat", Value: "DE123456789"},
		Lines:         []billing.TaxCalculationLine{{Position: 0, ProductKey: "saas", Amount: "100.00"}},
	})
	require.NoError(t, err)
	require.Equal(t, catalog.Decimal("0"), rcRes.TaxAmount)
	require.Len(t, rcRes.Lines, 1)
	require.Equal(t, billing.TaxabilityReverseCharge, rcRes.Lines[0].TaxabilityReason)
	require.Equal(t, "rc_line_0", rcRes.Lines[0].ProviderRef)

	exRes, err := client.Calculate(context.Background(), billing.TaxCalculationRequest{
		Currency:  "USD",
		Behavior:  billing.TaxBehaviorExclusive,
		TaxExempt: billing.TaxExemptExempt,
		Address:   &billing.TaxAddress{State: "NY", PostalCode: "10001", Country: "US"},
		Lines:     []billing.TaxCalculationLine{{Position: 0, ProductKey: "saas", Amount: "100.00"}},
	})
	require.NoError(t, err)
	require.Equal(t, catalog.Decimal("0"), exRes.TaxAmount)
	require.Len(t, exRes.Lines, 1)
	require.Equal(t, billing.TaxabilityExempt, exRes.Lines[0].TaxabilityReason)
	require.Equal(t, "exempt_line_0", exRes.Lines[0].ProviderRef)
}

func TestCommitAndReversalsVoidFullPartial(t *testing.T) {
	const apiKey = "sph_test_commit_rev"
	invID := billing.InvoiceID(uuid.New())
	invLineID := billing.InvoiceLineID(uuid.New())
	custID := billing.CustomerID(uuid.New())

	var requests []struct {
		method string
		path   string
		idemp  string
		body   map[string]any
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, apiKey, r.Header.Get("X-API-KEY"))
		var body map[string]any
		if r.ContentLength != 0 {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}
		requests = append(requests, struct {
			method string
			path   string
			idemp  string
			body   map[string]any
		}{
			method: r.Method,
			path:   r.URL.Path,
			idemp:  r.Header.Get("Idempotency-Key"),
			body:   body,
		})
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/cancel") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"external_id":  invID.String(),
				"status":       "cancelled",
				"cancelled_at": "2026-12-06T16:00:00Z",
			})
			return
		}
		extID, _ := body["external_id"].(string)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"external_id": extID,
			"type":        body["type"],
			"status":      "finalized",
			"currency":    body["currency"],
			"subtotal":    "100.00",
			"tax":         "8.25",
			"total":       "108.25",
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv.URL, apiKey, "prod_default")
	now := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)

	// 1. Commit invoice linked to prior calculation.
	mid := billing.MerchantID(uuid.New())
	commitRes, err := client.Commit(context.Background(), billing.TaxCommitRequest{
		MerchantID:         mid,
		InvoiceID:          invID,
		InvoiceNumber:      42,
		CustomerID:         custID,
		CustomerName:       "Ada Lovelace",
		CustomerEmail:      "ada@example.com",
		Behavior:           billing.TaxBehaviorExclusive,
		CalculationID:      "cfd1e35a-ccb8-4bf1-86ed-49e332be220b",
		Currency:           "USD",
		SettlementCurrency: "SOL",
		Valuation: &billing.TaxValuation{
			SourceCurrency: "SOL",
			TargetCurrency: "USD",
			Rate:           "200",
			Source:         "pyth",
			ValuedAt:       now,
		},
		Subtotal:       "120.00",
		DiscountAmount: "20.00",
		ShippingAmount: "10.00",
		TaxAmount:      "9.08",
		Total:          "119.08",
		Address:        &billing.TaxAddress{Line1: "123 Market St", City: "San Francisco", State: "CA", PostalCode: "94105", Country: "US"},
		CustomerTaxID:  &billing.TaxID{Type: "us_ein", Value: "12-3456789"},
		Lines: []billing.TaxCommitLine{
			{
				Position:       0,
				InvoiceLineID:  invLineID,
				ProductKey:     "pro-plan",
				TaxCode:        "txcd_10103001",
				Description:    "Pro Monthly",
				Quantity:       1,
				Subtotal:       "120.00",
				DiscountAmount: "20.00",
				TaxableAmount:  "100.00",
				TaxAmount:      "8.25",
			},
		},
		CommittedAt: now,
	})
	require.NoError(t, err)
	require.Equal(t, invID.String(), commitRes.TransactionID)
	require.Len(t, requests, 1)
	require.Equal(t, "/transactions", requests[0].path)
	require.Equal(t, "openrails:tax_commit:"+invID.String(), requests[0].idemp)
	require.Equal(t, "debit", requests[0].body["type"])
	require.Equal(t, "finalized", requests[0].body["status"])
	require.Equal(t, "cfd1e35a-ccb8-4bf1-86ed-49e332be220b", requests[0].body["sphere_tax_calculation_id"])
	require.Equal(t, "42", requests[0].body["external_reference_number"])
	commitLines := requests[0].body["line_items"].([]any)
	require.Len(t, commitLines, 2)
	cl0 := commitLines[0].(map[string]any)
	require.Equal(t, invLineID.String(), cl0["external_id"])
	require.Equal(t, "120.00", cl0["amount"])
	require.Equal(t, "20.00", cl0["discount_amount"])
	require.Equal(t, "txcd_10103001", cl0["product_tax_code"])
	meta := requests[0].body["metadata"].(map[string]any)
	require.Equal(t, "SOL", meta["settlement_currency"])
	require.Equal(t, "200", meta["valuation_rate"])

	// 2. Void committed transaction -> POST /transactions/{external_id}/cancel
	voidRes, err := client.Reverse(context.Background(), billing.TaxReversalRequest{
		MerchantID:            mid,
		InvoiceID:             invID,
		CustomerID:            custID,
		ExternalTransactionID: commitRes.TransactionID,
		IsVoid:                true,
		IsFull:                true,
		Reference:             "void:42",
		Currency:              "USD",
		ReversedAt:            now.Add(time.Hour),
	})
	require.NoError(t, err)
	require.Equal(t, invID.String(), voidRes.ReversalID)
	require.Len(t, requests, 2)
	require.Equal(t, "/transactions/"+invID.String()+"/cancel", requests[1].path)
	require.Equal(t, "openrails:tax_reverse_void:"+mid.String()+":"+commitRes.TransactionID, requests[1].idemp)

	// 3. Full credit note with CreditNoteID -> globally unique UUID external_id, Reference in external_reference_number.
	cnID := billing.CreditNoteID(uuid.New())
	cnRes, err := client.Reverse(context.Background(), billing.TaxReversalRequest{
		MerchantID:            mid,
		InvoiceID:             invID,
		CreditNoteID:          &cnID,
		CustomerID:            custID,
		ExternalTransactionID: commitRes.TransactionID,
		IsVoid:                false,
		IsFull:                true,
		Reference:             "CN-2026-0001",
		Currency:              "USD",
		Subtotal:              "100.00",
		Amount:                "108.25",
		TaxAmount:             "8.25",
		Reason:                "customer_requested",
		Lines: []billing.TaxReversalLine{
			{
				Position:      0,
				InvoiceLineID: &invLineID,
				ProductKey:    "pro-plan",
				TaxCode:       "prod_saas",
				Description:   "Pro Monthly Refund",
				Quantity:      1,
				Subtotal:      "100.00",
				TaxAmount:     "8.25",
			},
		},
		ReversedAt: now.Add(2 * time.Hour),
	})
	require.NoError(t, err)
	require.Equal(t, cnID.String(), cnRes.ReversalID)
	require.Len(t, requests, 3)
	require.Equal(t, "/transactions", requests[2].path)
	require.Equal(t, "openrails:tax_reverse:"+mid.String()+":"+commitRes.TransactionID+":"+cnID.String(), requests[2].idemp)
	require.Equal(t, "credit", requests[2].body["type"])
	require.Equal(t, "CN-2026-0001", requests[2].body["external_reference_number"])
	require.Equal(t, commitRes.TransactionID, requests[2].body["original_transaction_id"])
	cnLines := requests[2].body["line_items"].([]any)
	require.Len(t, cnLines, 1)
	require.Equal(t, invLineID.String(), cnLines[0].(map[string]any)["original_transaction_line_item_id"])
	require.Equal(t, "100.00", cnLines[0].(map[string]any)["amount"])
	// prod_-shaped TaxCode is used as product_id, never echoed into product_tax_code.
	require.Equal(t, "prod_saas", cnLines[0].(map[string]any)["product_id"])
	_, hasPTC := cnLines[0].(map[string]any)["product_tax_code"]
	require.False(t, hasPTC)

	// 4. Partial standalone refund (no explicit Lines) -> synthetic credit line
	pmtID := billing.PaymentID(uuid.New())
	partRes, err := client.Reverse(context.Background(), billing.TaxReversalRequest{
		MerchantID:            mid,
		InvoiceID:             invID,
		CustomerID:            custID,
		PaymentID:             &pmtID,
		ExternalTransactionID: commitRes.TransactionID,
		IsVoid:                false,
		IsFull:                false,
		Reference:             pmtID.String(),
		Currency:              "USD",
		Subtotal:              "25.00",
		Amount:                "27.06",
		TaxAmount:             "2.06",
		Reason:                "partial_refund",
		ReversedAt:            now.Add(3 * time.Hour),
	})
	require.NoError(t, err)
	require.Equal(t, pmtID.String(), partRes.ReversalID)
	require.Len(t, requests, 4)
	require.Equal(t, "openrails:tax_reverse:"+mid.String()+":"+commitRes.TransactionID+":"+pmtID.String(), requests[3].idemp)
	require.Equal(t, "credit", requests[3].body["type"])
	require.Equal(t, commitRes.TransactionID, requests[3].body["original_transaction_id"])
	partLines := requests[3].body["line_items"].([]any)
	require.Len(t, partLines, 1)
	require.Equal(t, "prod_default", partLines[0].(map[string]any)["product_id"])
	require.Equal(t, "25.00", partLines[0].(map[string]any)["amount"])
}

func TestErrorClassificationAndZeroSecretLeakage(t *testing.T) {
	const secretKey = "sph_live_secret_do_not_leak_987654"

	cases := []struct {
		name      string
		status    int
		retryable bool
		body      map[string]any
		headers   map[string]string
	}{
		{
			name:      "400 validation error",
			status:    http.StatusBadRequest,
			retryable: false,
			body:      map[string]any{"type": "api_error", "code": "invalid_product_tax_code", "message": "bad key " + secretKey},
		},
		{
			name:      "401 unauthorized",
			status:    http.StatusUnauthorized,
			retryable: false,
			body:      map[string]any{"type": "api_error", "code": "unauthorized_access", "message": "Invalid X-API-KEY " + secretKey},
		},
		{
			name:      "403 forbidden",
			status:    http.StatusForbidden,
			retryable: false,
			body:      map[string]any{"detail": "Forbidden for key " + secretKey},
		},
		{
			name:      "422 unprocessable",
			status:    http.StatusUnprocessableEntity,
			retryable: false,
			body:      map[string]any{"code": "unprocessable", "message": "cannot process " + secretKey},
		},
		{
			name:      "429 rate limited",
			status:    http.StatusTooManyRequests,
			retryable: true,
			headers:   map[string]string{"Retry-After": "3"},
			body: map[string]any{
				"error": map[string]any{
					"code":    "rate_limit_exceeded",
					"message": "limit exceeded for " + secretKey,
				},
			},
		},
		{
			name:      "500 internal error",
			status:    http.StatusInternalServerError,
			retryable: true,
			body:      map[string]any{"type": "api_error", "code": "internal_server_error", "message": "boom " + secretKey},
		},
		{
			name:      "503 unavailable",
			status:    http.StatusServiceUnavailable,
			retryable: true,
			body:      map[string]any{"code": "unavailable", "message": "down"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				for k, v := range tc.headers {
					w.Header().Set(k, v)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_ = json.NewEncoder(w).Encode(tc.body)
			}))
			defer srv.Close()

			client := newTestClient(t, srv.URL, secretKey, "prod_default")
			_, err := client.Calculate(context.Background(), billing.TaxCalculationRequest{
				Currency: "USD",
				Lines:    []billing.TaxCalculationLine{{Position: 0, ProductKey: "pro", Amount: "10.00"}},
			})
			require.Error(t, err)
			require.Equal(t, tc.retryable, taxhttp.IsRetryable(err))
			require.Equal(t, !tc.retryable, taxhttp.IsNonRetryable(err))
			require.NotContains(t, err.Error(), secretKey)

			var te *taxhttp.Error
			require.True(t, errors.As(err, &te))
			require.Equal(t, tc.status, te.StatusCode)
			require.NotContains(t, te.Code, secretKey)
			require.NotContains(t, te.Message, secretKey)
			if tc.status == http.StatusTooManyRequests {
				require.Equal(t, 3*time.Second, te.RetryAfter)
			}
		})
	}

	// Transport failure (closed listener) is retryable and never leaks API key.
	closedSrv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedURL := closedSrv.URL
	closedSrv.Close()

	client := newTestClient(t, closedURL, secretKey, "prod_default")
	_, err := client.Calculate(context.Background(), billing.TaxCalculationRequest{
		Currency: "USD",
		Lines:    []billing.TaxCalculationLine{{Position: 0, ProductKey: "pro", Amount: "10.00"}},
	})
	require.Error(t, err)
	require.True(t, taxhttp.IsRetryable(err))
	require.NotContains(t, err.Error(), secretKey)
}

func TestReverseLongPrefixLineIDTruncationAndDedup(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"external_id": gotBody["external_id"],
			"type":        "credit",
			"status":      "finalized",
			"currency":    "usd",
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv.URL, "sph_test_trunc", "prod_default")
	longRef := strings.Repeat("r", 250)
	_, err := client.Reverse(context.Background(), billing.TaxReversalRequest{
		ExternalTransactionID: "orig_txn_1",
		Reference:             longRef,
		Currency:              "USD",
		Lines: []billing.TaxReversalLine{
			{Position: 0, ProductKey: "a", Subtotal: "10.00"},
			{Position: 1, ProductKey: "b", Subtotal: "20.00"},
			{Position: 1, ProductKey: "c", Subtotal: "30.00"}, // duplicate position
		},
	})
	require.NoError(t, err)
	items := gotBody["line_items"].([]any)
	require.Len(t, items, 3)

	seen := map[string]bool{}
	for _, raw := range items {
		id := raw.(map[string]any)["external_id"].(string)
		require.LessOrEqual(t, len(id), 238)
		require.False(t, seen[id], "line external_id %q must be unique", id)
		seen[id] = true
	}
	require.True(t, strings.HasSuffix(items[0].(map[string]any)["external_id"].(string), ":line_0"))
	require.True(t, strings.HasSuffix(items[1].(map[string]any)["external_id"].(string), ":line_1"))
	require.True(t, strings.HasSuffix(items[2].(map[string]any)["external_id"].(string), ":line_1_2"))
}

func TestConflict409RecoveryAndMismatchPropagation(t *testing.T) {
	invID := billing.InvoiceID(uuid.New())
	cnID := billing.CreditNoteID(uuid.New())
	custID := billing.CustomerID(uuid.New())

	type tc struct {
		name         string
		op           func(c *sphere.Client) (string, error)
		getResp      map[string]any
		expectOK     bool
		expectResult string
	}

	cases := []tc{
		{
			name: "commit 409 recovers matching debit",
			op: func(c *sphere.Client) (string, error) {
				res, err := c.Commit(context.Background(), billing.TaxCommitRequest{
					InvoiceID:  invID,
					CustomerID: custID,
					Currency:   "USD",
					Subtotal:   "50.00",
				})
				return res.TransactionID, err
			},
			getResp:      map[string]any{"external_id": invID.String(), "type": "debit", "status": "finalized", "currency": "usd"},
			expectOK:     true,
			expectResult: invID.String(),
		},
		{
			name: "commit 409 propagates mismatch (wrong type)",
			op: func(c *sphere.Client) (string, error) {
				res, err := c.Commit(context.Background(), billing.TaxCommitRequest{
					InvoiceID:  invID,
					CustomerID: custID,
					Currency:   "USD",
					Subtotal:   "50.00",
				})
				return res.TransactionID, err
			},
			getResp:  map[string]any{"external_id": invID.String(), "type": "credit", "status": "finalized", "currency": "usd"},
			expectOK: false,
		},
		{
			name: "void 409 recovers already cancelled transaction",
			op: func(c *sphere.Client) (string, error) {
				res, err := c.Reverse(context.Background(), billing.TaxReversalRequest{
					InvoiceID:             invID,
					ExternalTransactionID: invID.String(),
					IsVoid:                true,
					Currency:              "USD",
				})
				return res.ReversalID, err
			},
			getResp:      map[string]any{"external_id": invID.String(), "type": "debit", "status": "cancelled", "currency": "usd"},
			expectOK:     true,
			expectResult: invID.String(),
		},
		{
			name: "void 409 propagates mismatch (still finalized)",
			op: func(c *sphere.Client) (string, error) {
				res, err := c.Reverse(context.Background(), billing.TaxReversalRequest{
					InvoiceID:             invID,
					ExternalTransactionID: invID.String(),
					IsVoid:                true,
					Currency:              "USD",
				})
				return res.ReversalID, err
			},
			getResp:  map[string]any{"external_id": invID.String(), "type": "debit", "status": "finalized", "currency": "usd"},
			expectOK: false,
		},
		{
			name: "credit 409 recovers matching credit note",
			op: func(c *sphere.Client) (string, error) {
				res, err := c.Reverse(context.Background(), billing.TaxReversalRequest{
					InvoiceID:             invID,
					CreditNoteID:          &cnID,
					CustomerID:            custID,
					ExternalTransactionID: invID.String(),
					Currency:              "USD",
					Subtotal:              "25.00",
				})
				return res.ReversalID, err
			},
			getResp: map[string]any{
				"external_id":             cnID.String(),
				"type":                    "credit",
				"status":                  "finalized",
				"currency":                "usd",
				"original_transaction_id": invID.String(),
			},
			expectOK:     true,
			expectResult: cnID.String(),
		},
		{
			name: "credit 409 propagates mismatch (different original_transaction_id)",
			op: func(c *sphere.Client) (string, error) {
				res, err := c.Reverse(context.Background(), billing.TaxReversalRequest{
					InvoiceID:             invID,
					CreditNoteID:          &cnID,
					CustomerID:            custID,
					ExternalTransactionID: invID.String(),
					Currency:              "USD",
					Subtotal:              "25.00",
				})
				return res.ReversalID, err
			},
			getResp: map[string]any{
				"external_id":             cnID.String(),
				"type":                    "credit",
				"status":                  "finalized",
				"currency":                "usd",
				"original_transaction_id": "some-other-invoice",
			},
			expectOK: false,
		},
	}

	for _, ccase := range cases {
		t.Run(ccase.name, func(t *testing.T) {
			var sawGet bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodPost {
					w.WriteHeader(http.StatusConflict)
					_ = json.NewEncoder(w).Encode(map[string]any{"code": "conflict", "message": "already exists"})
					return
				}
				if r.Method == http.MethodGet {
					sawGet = true
					_ = json.NewEncoder(w).Encode(ccase.getResp)
					return
				}
				w.WriteHeader(http.StatusMethodNotAllowed)
			}))
			defer srv.Close()

			client := newTestClient(t, srv.URL, "sph_test_409", "prod_default")
			got, err := ccase.op(client)
			require.True(t, sawGet, "409 must trigger GET read-back")
			if ccase.expectOK {
				require.NoError(t, err)
				require.Equal(t, ccase.expectResult, got)
			} else {
				require.Error(t, err)
				var te *taxhttp.Error
				require.True(t, errors.As(err, &te))
				require.Equal(t, http.StatusConflict, te.StatusCode)
			}
		})
	}
}

func TestCommitAndReverseMirrorTaxExemptReverseWithoutTaxID(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		bodies = append(bodies, body)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"external_id": body["external_id"], "type": body["type"], "status": "finalized", "currency": "eur"})
	}))
	defer srv.Close()

	client := newTestClient(t, srv.URL, "sph_test_rev_ex", "prod_default")
	invID := billing.InvoiceID(uuid.New())

	// 1. Commit TaxExemptReverse WITHOUT CustomerTaxID -> customer_tax_exempt: true
	_, err := client.Commit(context.Background(), billing.TaxCommitRequest{
		InvoiceID: invID,
		Currency:  "EUR",
		Subtotal:  "100.00",
		TaxExempt: billing.TaxExemptReverse,
	})
	require.NoError(t, err)
	require.Equal(t, true, bodies[0]["customer_tax_exempt"])

	// 2. Commit TaxExemptReverse WITH CustomerTaxID -> customer_tax_exempt omitted
	_, err = client.Commit(context.Background(), billing.TaxCommitRequest{
		InvoiceID:     invID,
		Currency:      "EUR",
		Subtotal:      "100.00",
		TaxExempt:     billing.TaxExemptReverse,
		CustomerTaxID: &billing.TaxID{Type: "eu_vat", Value: "DE123456789"},
	})
	require.NoError(t, err)
	_, hasExempt := bodies[1]["customer_tax_exempt"]
	require.False(t, hasExempt)

	// 3. Reverse credit TaxExemptReverse WITHOUT CustomerTaxID -> customer_tax_exempt: true
	_, err = client.Reverse(context.Background(), billing.TaxReversalRequest{
		ExternalTransactionID: invID.String(),
		Reference:             "cn_1",
		Currency:              "EUR",
		Subtotal:              "100.00",
		TaxExempt:             billing.TaxExemptReverse,
	})
	require.NoError(t, err)
	require.Equal(t, true, bodies[2]["customer_tax_exempt"])

	// 4. Reverse credit TaxExemptReverse WITH CustomerTaxID -> customer_tax_exempt omitted
	_, err = client.Reverse(context.Background(), billing.TaxReversalRequest{
		ExternalTransactionID: invID.String(),
		Reference:             "cn_2",
		Currency:              "EUR",
		Subtotal:              "100.00",
		TaxExempt:             billing.TaxExemptReverse,
		CustomerTaxID:         &billing.TaxID{Type: "eu_vat", Value: "DE123456789"},
	})
	require.NoError(t, err)
	_, hasExempt = bodies[3]["customer_tax_exempt"]
	require.False(t, hasExempt)
}

func TestReverseRejectsDotSegmentAndControlChars(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := newTestClient(t, srv.URL, "sph_test_dot", "prod_default")
	for _, bad := range []string{".", "..", "txn\x00bad", "txn\nbad", "txn\rbad"} {
		_, err := client.Reverse(context.Background(), billing.TaxReversalRequest{
			ExternalTransactionID: bad,
			IsVoid:                true,
			Currency:              "USD",
		})
		require.Error(t, err, "expected %q to be rejected", bad)
		require.True(t, taxhttp.IsNonRetryable(err))
		var te *taxhttp.Error
		require.True(t, errors.As(err, &te))
		require.Equal(t, "invalid_external_transaction_id", te.Code)
	}
	require.False(t, called, "server must never be contacted for invalid path external IDs")
}

func TestCalculateFailClosedOnUnrecognizedResponseAndStrictLineMapping(t *testing.T) {
	// 1. Empty {} 200 OK when lines were sent -> fail closed with invalid_response.
	emptySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer emptySrv.Close()

	client := newTestClient(t, emptySrv.URL, "sph_test_empty", "prod_default")
	_, err := client.Calculate(context.Background(), billing.TaxCalculationRequest{
		Currency: "USD",
		Lines:    []billing.TaxCalculationLine{{Position: 0, ProductKey: "pro", Amount: "10.00"}},
	})
	require.Error(t, err)
	require.True(t, taxhttp.IsNonRetryable(err))
	var te *taxhttp.Error
	require.True(t, errors.As(err, &te))
	require.Equal(t, "invalid_response", te.Code)

	// 2. Mismatched line count with unrecognized line ID -> fail closed with invalid_response.
	mismatchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"message": "ok",
			"data": map[string]any{
				"sphere_tax_calculation_id": "calc_mismatch",
				"lines": []map[string]any{
					{
						"id": "unknown_line_id",
						"tax_amounts": []map[string]any{
							{
								"amount":         100,
								"taxable_amount": 1000,
								"tax_rate":       map[string]any{"percentage": 10.0, "inclusive": false, "display_name": "Tax"},
							},
						},
					},
				},
			},
		})
	}))
	defer mismatchSrv.Close()

	client2 := newTestClient(t, mismatchSrv.URL, "sph_test_mismatch", "prod_default")
	_, err = client2.Calculate(context.Background(), billing.TaxCalculationRequest{
		Currency: "USD",
		Lines: []billing.TaxCalculationLine{
			{Position: 0, ProductKey: "a", Amount: "10.00"},
			{Position: 1, ProductKey: "b", Amount: "20.00"},
		},
	})
	require.Error(t, err)
	require.True(t, taxhttp.IsNonRetryable(err))
	require.True(t, errors.As(err, &te))
	require.Equal(t, "invalid_response", te.Code)
}

func TestCommitShippingInclusiveAndMalformedAmountsAndTotalFallback(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		bodies = append(bodies, body)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"external_id": body["external_id"], "type": "debit", "status": "finalized", "currency": "usd"})
	}))
	defer srv.Close()

	client := newTestClient(t, srv.URL, "sph_test_amt", "prod_default")
	invID := billing.InvoiceID(uuid.New())

	// Calculate refuses negative or malformed ShippingAmount even when Lines is empty.
	for _, badShip := range []catalog.Decimal{"-5.00", "abc"} {
		_, err := client.Calculate(context.Background(), billing.TaxCalculationRequest{
			Currency:       "USD",
			ShippingAmount: badShip,
		})
		require.Error(t, err)
		require.True(t, taxhttp.IsNonRetryable(err))
	}

	// Commit refuses negative/malformed DiscountAmount and ShippingAmount.
	for _, badVal := range []catalog.Decimal{"-1.00", "abc"} {
		_, err := client.Commit(context.Background(), billing.TaxCommitRequest{
			InvoiceID: invID,
			Currency:  "USD",
			Lines: []billing.TaxCommitLine{
				{Position: 0, ProductKey: "pro", Subtotal: "10.00", DiscountAmount: badVal},
			},
		})
		require.Error(t, err)
		require.True(t, taxhttp.IsNonRetryable(err))

		_, err = client.Commit(context.Background(), billing.TaxCommitRequest{
			InvoiceID:      invID,
			Currency:       "USD",
			Subtotal:       "10.00",
			ShippingAmount: badVal,
		})
		require.Error(t, err)
		require.True(t, taxhttp.IsNonRetryable(err))
	}

	// Commit with TaxInclusiveAmount > 0 marks shipping line tax_inclusive=true even if Behavior is empty.
	_, err := client.Commit(context.Background(), billing.TaxCommitRequest{
		InvoiceID:          invID,
		Currency:           "USD",
		ShippingAmount:     "10.00",
		TaxInclusiveAmount: "5.00",
		Lines: []billing.TaxCommitLine{
			{Position: 0, ProductKey: "pro", TaxCode: "prod_123", Subtotal: "50.00", TaxInclusiveAmount: "4.00"},
		},
	})
	require.NoError(t, err)
	lines0 := bodies[0]["line_items"].([]any)
	require.Len(t, lines0, 2)
	_, hasPTC := lines0[0].(map[string]any)["product_tax_code"]
	require.False(t, hasPTC, "prod_-shaped ID must not be sent as product_tax_code")
	require.Equal(t, true, lines0[1].(map[string]any)["tax_inclusive"])

	// Commit fallback to Total (when Subtotal is empty) omits discount_amount to avoid double-discounting.
	_, err = client.Commit(context.Background(), billing.TaxCommitRequest{
		InvoiceID:      invID,
		Currency:       "USD",
		Total:          "80.00",
		DiscountAmount: "20.00",
	})
	require.NoError(t, err)
	lines1 := bodies[1]["line_items"].([]any)
	require.Len(t, lines1, 1)
	require.Equal(t, "80.00", lines1[0].(map[string]any)["amount"])
	_, hasDisc := lines1[0].(map[string]any)["discount_amount"]
	require.False(t, hasDisc)
}

func TestScrubErrorCatchesXAPIKeyAndTruncatedKeyPrefix(t *testing.T) {
	// Key intentionally contains NO "secret" substring.
	const rawKey = "sph_live_9a8b7c6d5e4f3a2b"

	for _, tc := range []struct {
		name string
		code string
		msg  string
	}{
		{name: "x-api-key header mention", code: "x-api-key_bad", msg: "Invalid X-API-KEY header"},
		{name: "api-key mention", code: "bad_auth", msg: "invalid api-key value"},
		{name: "truncated key prefix echo", code: "bad_key", msg: "rejected key sph_live_9a8b..."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"type":    "api_error",
					"code":    tc.code,
					"message": tc.msg,
				})
			}))
			defer srv.Close()

			client := newTestClient(t, srv.URL, rawKey, "prod_default")
			_, err := client.Calculate(context.Background(), billing.TaxCalculationRequest{
				Currency: "USD",
				Lines:    []billing.TaxCalculationLine{{Position: 0, ProductKey: "pro", Amount: "10.00"}},
			})
			require.Error(t, err)
			var te *taxhttp.Error
			require.True(t, errors.As(err, &te))
			require.Empty(t, te.Message)
			require.NotContains(t, err.Error(), "sph_live")
			require.NotContains(t, strings.ToLower(te.Code), "x-api-key")
		})
	}
}

func TestRejectNonFiatCryptoAndJPYKWDPrecision(t *testing.T) {
	invID := billing.InvoiceID(uuid.New())
	var sawBodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		sawBodies = append(sawBodies, body)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/calculate_tax" {
			cur := body["currency"].(string)
			amt := int64(body["line_items"].([]any)[0].(map[string]any)["amount"].(float64))
			taxAmt := amt / 10
			_ = json.NewEncoder(w).Encode(map[string]any{
				"message": "ok",
				"data": map[string]any{
					"sphere_tax_calculation_id": "calc_" + cur,
					"lines": []map[string]any{
						{
							"id": "line_0",
							"tax_amounts": []map[string]any{
								{
									"amount":         taxAmt,
									"taxable_amount": amt,
									"tax_rate":       map[string]any{"percentage": 10.0, "inclusive": false, "display_name": "Tax", "tax_type": "vat"},
								},
							},
						},
					},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"external_id": body["external_id"], "type": body["type"], "status": "finalized", "currency": body["currency"]})
	}))
	defer srv.Close()

	client := newTestClient(t, srv.URL, "sph_test_cur", "prod_default")

	// Reject non-fiat 3-letter crypto assets.
	for _, crypto := range []catalog.Currency{"SOL", "BTC", "ETH"} {
		_, err := client.Calculate(context.Background(), billing.TaxCalculationRequest{
			Currency: crypto,
			Lines:    []billing.TaxCalculationLine{{Position: 0, ProductKey: "p", Amount: "1"}},
		})
		require.Error(t, err)
		require.True(t, taxhttp.IsNonRetryable(err))

		_, err = client.Commit(context.Background(), billing.TaxCommitRequest{
			InvoiceID: invID,
			Currency:  crypto,
			Subtotal:  "1",
		})
		require.Error(t, err)

		_, err = client.Reverse(context.Background(), billing.TaxReversalRequest{
			ExternalTransactionID: invID.String(),
			Currency:              crypto,
			Subtotal:              "1",
		})
		require.Error(t, err)
	}

	// JPY (0-decimal): Calculate, Commit, Reverse
	jpyCalc, err := client.Calculate(context.Background(), billing.TaxCalculationRequest{
		Currency: "JPY",
		Lines:    []billing.TaxCalculationLine{{Position: 0, ProductKey: "jp", Amount: "1000"}},
	})
	require.NoError(t, err)
	require.Equal(t, catalog.Decimal("100"), jpyCalc.TaxAmount)
	_, err = client.Commit(context.Background(), billing.TaxCommitRequest{
		InvoiceID: invID,
		Currency:  "JPY",
		Lines:     []billing.TaxCommitLine{{Position: 0, ProductKey: "jp", Subtotal: "1000"}},
	})
	require.NoError(t, err)
	_, err = client.Reverse(context.Background(), billing.TaxReversalRequest{
		ExternalTransactionID: invID.String(),
		Reference:             "cn_jpy",
		Currency:              "JPY",
		Lines:                 []billing.TaxReversalLine{{Position: 0, ProductKey: "jp", Subtotal: "500"}},
	})
	require.NoError(t, err)

	// KWD (3-decimal): Calculate, Commit, Reverse
	kwdCalc, err := client.Calculate(context.Background(), billing.TaxCalculationRequest{
		Currency: "KWD",
		Lines:    []billing.TaxCalculationLine{{Position: 0, ProductKey: "kw", Amount: "12.340"}},
	})
	require.NoError(t, err)
	require.Equal(t, catalog.Decimal("1.234"), kwdCalc.TaxAmount)
	_, err = client.Commit(context.Background(), billing.TaxCommitRequest{
		InvoiceID: invID,
		Currency:  "KWD",
		Lines:     []billing.TaxCommitLine{{Position: 0, ProductKey: "kw", Subtotal: "12.345"}},
	})
	require.NoError(t, err)
	_, err = client.Reverse(context.Background(), billing.TaxReversalRequest{
		ExternalTransactionID: invID.String(),
		Reference:             "cn_kwd",
		Currency:              "KWD",
		Lines:                 []billing.TaxReversalLine{{Position: 0, ProductKey: "kw", Subtotal: "2.5"}},
	})
	require.NoError(t, err)

	// Verify wire minor/major formatting for JPY and KWD.
	require.Equal(t, float64(1000), sawBodies[0]["line_items"].([]any)[0].(map[string]any)["amount"])
	require.Equal(t, "1000", sawBodies[1]["line_items"].([]any)[0].(map[string]any)["amount"])
	require.Equal(t, "500", sawBodies[2]["line_items"].([]any)[0].(map[string]any)["amount"])
	require.Equal(t, float64(12340), sawBodies[3]["line_items"].([]any)[0].(map[string]any)["amount"])
	require.Equal(t, "12.345", sawBodies[4]["line_items"].([]any)[0].(map[string]any)["amount"])
	require.Equal(t, "2.500", sawBodies[5]["line_items"].([]any)[0].(map[string]any)["amount"])
}
