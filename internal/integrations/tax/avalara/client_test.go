package avalara

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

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

func newTestClient(t *testing.T, serverURL string, origin *billing.TaxAddress) *Client {
	t.Helper()
	c, err := New(Config{
		Environment:           "sandbox",
		BaseURL:               serverURL,
		AccountID:             "acct_2000123456",
		LicenseKey:            "lic_super_secret_987654",
		CompanyCode:           "ACME-US",
		OriginAddress:         origin,
		ProviderKey:           "avalara-sandbox",
		Policy:                loopbackPolicy(),
		AllowInsecureLoopback: true,
	})
	require.NoError(t, err)
	return c
}

func expectedBasicAuth(accountID, licenseKey string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(accountID+":"+licenseKey))
}

func TestNewValidationAndDefaultURLs(t *testing.T) {
	_, err := New(Config{LicenseKey: "k", CompanyCode: "DEFAULT"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "account_id")

	_, err = New(Config{AccountID: "123", CompanyCode: "DEFAULT"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "license_key")

	_, err = New(Config{AccountID: "123", LicenseKey: "secret_xyz"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "company_code")
	require.NotContains(t, err.Error(), "secret_xyz")

	_, err = New(Config{AccountID: "123:456", LicenseKey: "k", CompanyCode: "DEFAULT"})
	require.Error(t, err)
	require.NotContains(t, err.Error(), "123:456")

	_, err = New(Config{AccountID: "123\n", LicenseKey: "k", CompanyCode: "DEFAULT"})
	require.Error(t, err)

	_, err = New(Config{AccountID: "123", LicenseKey: "bad\r\nkey", CompanyCode: "DEFAULT"})
	require.Error(t, err)
	require.NotContains(t, err.Error(), "bad")

	for _, badCompany := range []string{".", "..", "CO\x001"} {
		_, err = New(Config{AccountID: "123", LicenseKey: "k", CompanyCode: badCompany})
		require.Error(t, err, badCompany)
	}

	_, err = New(Config{Environment: "test", AccountID: "123", LicenseKey: "k", CompanyCode: "DEFAULT"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "unsupported environment")

	liveClient, err := New(Config{Environment: "live", AccountID: "123", LicenseKey: "k", CompanyCode: "DEFAULT"})
	require.NoError(t, err)
	require.NotNil(t, liveClient)

	sandboxClient, err := New(Config{Environment: "sandbox", AccountID: "123", LicenseKey: "k", CompanyCode: "DEFAULT"})
	require.NoError(t, err)
	require.NotNil(t, sandboxClient)
}

func TestCalculateExclusiveUSSalesTaxWithShippingAndOrigin(t *testing.T) {
	const accountID = "acct_2000123456"
	const licenseKey = "lic_super_secret_987654"

	var gotRawBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "/api/v2/transactions/create", r.URL.Path)
		require.Equal(t, expectedBasicAuth(accountID, licenseKey), r.Header.Get("Authorization"))
		require.Equal(t, DefaultClientHeader, r.Header.Get("X-Avalara-Client"))

		dec := json.NewDecoder(r.Body)
		dec.UseNumber()
		require.NoError(t, dec.Decode(&gotRawBody))

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id": 8501234567,
			"code": "SO-2026-0001",
			"totalAmount": 115.49,
			"totalTax": 9.97,
			"totalTaxable": 115.49,
			"lines": [
				{
					"id": 1001,
					"lineNumber": "0",
					"taxIncluded": false,
					"tax": 8.63,
					"taxableAmount": 99.99,
					"details": [
						{
							"id": 9001,
							"country": "US",
							"region": "CA",
							"jurisType": "State",
							"jurisName": "CALIFORNIA",
							"taxName": "CA STATE TAX",
							"taxType": "Sales",
							"rate": 0.06,
							"tax": 6.00,
							"taxableAmount": 99.99
						},
						{
							"id": 9002,
							"country": "US",
							"region": "CA",
							"jurisType": "City",
							"jurisName": "SAN FRANCISCO",
							"taxName": "CA SPECIAL TAX",
							"taxType": "Sales",
							"rate": 0.02625,
							"tax": 2.625,
							"taxCalculated": 2.625,
							"taxableAmount": 99.99
						}
					]
				},
				{
					"id": 1002,
					"lineNumber": "shipping",
					"taxIncluded": false,
					"tax": 1.34,
					"taxableAmount": 15.5,
					"details": [
						{
							"id": 9003,
							"country": "US",
							"region": "CA",
							"jurisType": "State",
							"jurisName": "CALIFORNIA",
							"taxName": "CA SHIPPING TAX",
							"taxType": "Sales",
							"rate": 0.08625,
							"tax": 1.34,
							"taxableAmount": 15.5
						}
					]
				}
			]
		}`))
	}))
	defer srv.Close()

	origin := &billing.TaxAddress{
		Country:    "US",
		State:      "WA",
		PostalCode: "98101",
		City:       "Seattle",
		Line1:      "255 S King St",
	}
	client := newTestClient(t, srv.URL, origin)

	custID := billing.CustomerID(uuid.New())
	res, err := client.Calculate(context.Background(), billing.TaxCalculationRequest{
		MerchantID:     billing.MerchantID(uuid.New()),
		CustomerID:     custID,
		Currency:       "USD",
		CalculatedAt:   time.Date(2026, 12, 6, 15, 30, 0, 0, time.UTC),
		CustomerEmail:  "buyer@example.com",
		Behavior:       billing.TaxBehaviorExclusive,
		TaxExempt:      billing.TaxExemptNone,
		ShippingAmount: "15.5",
		Address: &billing.TaxAddress{
			Country:    "US",
			State:      "CA",
			PostalCode: "94105",
			City:       "San Francisco",
			Line1:      "100 Market St",
		},
		Lines: []billing.TaxCalculationLine{
			{
				Position:    0,
				ProductKey:  "pro-monthly",
				TaxCode:     "SW054000",
				Description: "Pro Plan",
				Quantity:    1,
				Amount:      "99.99",
			},
		},
	})
	require.NoError(t, err)

	// Verify outbound payload shape & exact major-unit decimals.
	require.Equal(t, "SalesOrder", gotRawBody["type"])
	require.Equal(t, false, gotRawBody["commit"])
	require.Equal(t, "ACME-US", gotRawBody["companyCode"])
	require.Equal(t, "2026-12-06", gotRawBody["date"])
	require.Equal(t, custID.String(), gotRawBody["customerCode"])
	require.Equal(t, "USD", gotRawBody["currencyCode"])

	addrs := gotRawBody["addresses"].(map[string]any)
	shipFrom := addrs["shipFrom"].(map[string]any)
	require.Equal(t, "US", shipFrom["country"])
	require.Equal(t, "WA", shipFrom["region"])
	require.Equal(t, "98101", shipFrom["postalCode"])
	shipTo := addrs["shipTo"].(map[string]any)
	require.Equal(t, "CA", shipTo["region"])
	require.Equal(t, "94105", shipTo["postalCode"])

	reqLines := gotRawBody["lines"].([]any)
	require.Len(t, reqLines, 2)
	line0 := reqLines[0].(map[string]any)
	require.Equal(t, json.Number("99.99"), line0["amount"])
	require.Equal(t, "SW054000", line0["taxCode"])
	require.Equal(t, "pro-monthly", line0["itemCode"])
	require.Equal(t, false, line0["taxIncluded"])
	line1 := reqLines[1].(map[string]any)
	require.Equal(t, "shipping", line1["number"])
	require.Equal(t, json.Number("15.5"), line1["amount"])
	require.Equal(t, DefaultShippingTaxCode, line1["taxCode"])

	// Verify parsed result reconciles sub-cent rounding to AvaTax line totals:
	// 6.00 + 2.63 (reconciled to line tax 8.63) + 1.34 = 9.97.
	require.Equal(t, "avalara-sandbox", res.ProviderKey)
	require.Equal(t, "SO-2026-0001", res.CalculationID)
	require.Equal(t, catalog.Decimal("9.97"), res.TaxAmount)
	require.Equal(t, catalog.Decimal("0"), res.TaxInclusiveAmount)
	require.Len(t, res.Lines, 3)

	require.NotNil(t, res.Lines[0].LinePosition)
	require.Equal(t, 0, *res.Lines[0].LinePosition)
	require.Equal(t, "CA STATE TAX", res.Lines[0].DisplayName)
	require.Equal(t, "CALIFORNIA", res.Lines[0].Jurisdiction)
	require.Equal(t, billing.TaxTypeSalesTax, res.Lines[0].TaxType)
	require.Equal(t, 60000, res.Lines[0].RatePPM)
	require.False(t, res.Lines[0].Inclusive)
	require.Equal(t, catalog.Decimal("6"), res.Lines[0].TaxAmount)
	require.Equal(t, "9001", res.Lines[0].ProviderRef)

	require.Equal(t, 26250, res.Lines[1].RatePPM)
	require.Equal(t, catalog.Decimal("2.63"), res.Lines[1].TaxAmount)

	// Shipping tax line has nil LinePosition.
	require.Nil(t, res.Lines[2].LinePosition)
	require.Equal(t, catalog.Decimal("1.34"), res.Lines[2].TaxAmount)
}

func TestCalculateInclusiveVATAndReverseChargeAndExempt(t *testing.T) {
	t.Run("inclusive EU VAT", func(t *testing.T) {
		var gotBody map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"id": 7001,
				"code": "VAT-DE-1",
				"totalTax": 19.00,
				"lines": [{
					"lineNumber": "0",
					"taxIncluded": true,
					"taxableAmount": 100.00,
					"details": [{
						"id": 7101,
						"country": "DE",
						"jurisName": "GERMANY",
						"taxName": "DE STANDARD VAT",
						"taxType": "Output",
						"rate": 0.19,
						"tax": 19.00,
						"taxableAmount": 100.00
					}]
				}]
			}`))
		}))
		defer srv.Close()

		c := newTestClient(t, srv.URL, nil)
		res, err := c.Calculate(context.Background(), billing.TaxCalculationRequest{
			Currency: "EUR",
			Behavior: billing.TaxBehaviorInclusive,
			Address:  &billing.TaxAddress{Country: "DE", PostalCode: "10115", City: "Berlin"},
			Lines:    []billing.TaxCalculationLine{{Position: 0, Description: "SaaS", Quantity: 1, Amount: "119"}},
		})
		require.NoError(t, err)
		reqLines := gotBody["lines"].([]any)
		require.Equal(t, true, reqLines[0].(map[string]any)["taxIncluded"])
		require.Equal(t, catalog.Decimal("0"), res.TaxAmount)
		require.Equal(t, catalog.Decimal("19"), res.TaxInclusiveAmount)
		require.Len(t, res.Lines, 1)
		require.True(t, res.Lines[0].Inclusive)
		require.Equal(t, billing.TaxTypeVAT, res.Lines[0].TaxType)
		require.Equal(t, 190000, res.Lines[0].RatePPM)
	})

	t.Run("reverse charge with VAT ID", func(t *testing.T) {
		var gotBody map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"id": 7002,
				"code": "VAT-RC-1",
				"totalTax": 0,
				"lines": [{
					"lineNumber": "0",
					"taxIncluded": false,
					"details": [{
						"id": 7102,
						"country": "DE",
						"jurisName": "GERMANY",
						"taxName": "DE VAT REVERSE CHARGE",
						"taxType": "VAT",
						"rate": 0,
						"tax": 0,
						"taxableAmount": 100
					}]
				}]
			}`))
		}))
		defer srv.Close()

		c := newTestClient(t, srv.URL, nil)
		res, err := c.Calculate(context.Background(), billing.TaxCalculationRequest{
			Currency:      "EUR",
			Behavior:      billing.TaxBehaviorExclusive,
			TaxExempt:     billing.TaxExemptReverse,
			CustomerTaxID: &billing.TaxID{Type: "eu_vat", Value: "DE123456789"},
			Address:       &billing.TaxAddress{Country: "DE"},
			Lines:         []billing.TaxCalculationLine{{Position: 0, Description: "B2B SaaS", Quantity: 1, Amount: "100"}},
		})
		require.NoError(t, err)
		require.Equal(t, "DE123456789", gotBody["businessIdentificationNo"])
		// EU VAT reverse charge with businessIdentificationNo must NOT set North American entityUseCode.
		_, hasEntityUseCode := gotBody["entityUseCode"]
		require.False(t, hasEntityUseCode)
		_, hasExemptionNo := gotBody["exemptionNo"]
		require.False(t, hasExemptionNo)
		require.Equal(t, catalog.Decimal("0"), res.TaxAmount)
		require.Len(t, res.Lines, 1)
		require.Equal(t, billing.TaxabilityReverseCharge, res.Lines[0].TaxabilityReason)
	})

	t.Run("reverse charge without VAT ID sets fallback exemption", func(t *testing.T) {
		var gotBody map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id": 7004, "code": "VAT-RC-NOID", "totalTax": 0, "lines": []}`))
		}))
		defer srv.Close()

		c := newTestClient(t, srv.URL, nil)
		_, err := c.Calculate(context.Background(), billing.TaxCalculationRequest{
			Currency:  "EUR",
			Behavior:  billing.TaxBehaviorExclusive,
			TaxExempt: billing.TaxExemptReverse,
			Address:   &billing.TaxAddress{Country: "DE"},
			Lines:     []billing.TaxCalculationLine{{Position: 0, Description: "B2B SaaS", Quantity: 1, Amount: "100"}},
		})
		require.NoError(t, err)
		require.Equal(t, "L", gotBody["entityUseCode"])
		require.Equal(t, "REVERSE_CHARGE", gotBody["exemptionNo"])
	})

	t.Run("exempt customer", func(t *testing.T) {
		var gotBody map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"id": 7003,
				"code": "EXEMPT-1",
				"totalTax": 0,
				"lines": [{
					"lineNumber": "0",
					"taxIncluded": false,
					"exemptAmount": 50,
					"details": [{
						"id": 7103,
						"country": "US",
						"region": "TX",
						"jurisName": "TEXAS",
						"taxName": "TX STATE TAX",
						"taxType": "Sales",
						"rate": 0,
						"tax": 0,
						"taxableAmount": 0,
						"exemptAmount": 50
					}]
				}]
			}`))
		}))
		defer srv.Close()

		c := newTestClient(t, srv.URL, nil)
		res, err := c.Calculate(context.Background(), billing.TaxCalculationRequest{
			Currency:  "USD",
			Behavior:  billing.TaxBehaviorExclusive,
			TaxExempt: billing.TaxExemptExempt,
			Address:   &billing.TaxAddress{Country: "US", State: "TX", PostalCode: "78701"},
			Lines:     []billing.TaxCalculationLine{{Position: 0, Description: "Exempt SaaS", Quantity: 1, Amount: "50"}},
		})
		require.NoError(t, err)
		require.Equal(t, "L", gotBody["entityUseCode"])
		require.Equal(t, "EXEMPT", gotBody["exemptionNo"])
		require.Equal(t, catalog.Decimal("0"), res.TaxAmount)
		require.Len(t, res.Lines, 1)
		require.Equal(t, billing.TaxabilityExempt, res.Lines[0].TaxabilityReason)
	})
}

func TestCommitCreateOrAdjustIdempotent(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "/api/v2/transactions/createoradjust", r.URL.Path)
		dec := json.NewDecoder(r.Body)
		dec.UseNumber()
		require.NoError(t, dec.Decode(&gotBody))
		model := gotBody["createTransactionModel"].(map[string]any)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":     99001,
			"code":   model["code"],
			"status": "Committed",
		})
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL, &billing.TaxAddress{Country: "US", State: "WA", PostalCode: "98101"})
	invID := billing.InvoiceID(uuid.New())
	custID := billing.CustomerID(uuid.New())
	res, err := c.Commit(context.Background(), billing.TaxCommitRequest{
		MerchantID:      billing.MerchantID(uuid.New()),
		InvoiceID:       invID,
		InvoiceNumber:   1042,
		CustomerID:      custID,
		Currency:        "USD",
		Behavior:        billing.TaxBehaviorExclusive,
		ShippingAmount:  "10",
		ShippingTaxCode: "FR030000",
		Address:         &billing.TaxAddress{Country: "US", State: "NY", PostalCode: "10001"},
		CommittedAt:     time.Date(2026, 12, 6, 18, 0, 0, 0, time.UTC),
		Lines: []billing.TaxCommitLine{
			{
				Position:      0,
				ProductKey:    "enterprise-seat",
				TaxCode:       "SW054000",
				Description:   "Enterprise Seat",
				Quantity:      2,
				Subtotal:      "200",
				TaxableAmount: "180",
			},
		},
	})
	require.NoError(t, err)
	expectedCode := "inv_" + invID.String()
	require.Equal(t, expectedCode, res.TransactionID)
	require.Equal(t, "Other", gotBody["adjustmentReason"])

	model := gotBody["createTransactionModel"].(map[string]any)
	require.Equal(t, "SalesInvoice", model["type"])
	require.Equal(t, true, model["commit"])
	require.Equal(t, expectedCode, model["code"])
	require.Equal(t, "1042", model["referenceCode"])
	require.Equal(t, "2026-12-06", model["date"])
	lines := model["lines"].([]any)
	require.Len(t, lines, 2)
	require.Equal(t, json.Number("180"), lines[0].(map[string]any)["amount"])
	require.Equal(t, json.Number("10"), lines[1].(map[string]any)["amount"])
	require.Equal(t, "FR030000", lines[1].(map[string]any)["taxCode"])
}

func TestReverseVoidLockedFallbackFullAndPartial(t *testing.T) {
	t.Run("void succeeds with escaped path", func(t *testing.T) {
		var gotPath string
		var gotBody map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.EscapedPath()
			require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id": 100, "code": "inv/special 1", "status": "Cancelled"}`))
		}))
		defer srv.Close()

		c, err := New(Config{
			Environment:           "sandbox",
			BaseURL:               srv.URL,
			AccountID:             "acct",
			LicenseKey:            "lic",
			CompanyCode:           "ACME/US",
			Policy:                loopbackPolicy(),
			AllowInsecureLoopback: true,
		})
		require.NoError(t, err)
		res, err := c.Reverse(context.Background(), billing.TaxReversalRequest{
			InvoiceID:             billing.InvoiceID(uuid.New()),
			ExternalTransactionID: "inv/special 1",
			IsVoid:                true,
			IsFull:                true,
			Reference:             "void:1042",
		})
		require.NoError(t, err)
		require.Equal(t, "/api/v2/companies/ACME%2FUS/transactions/inv%2Fspecial%201/void", gotPath)
		require.Equal(t, "DocVoided", gotBody["code"])
		require.Equal(t, "inv/special 1", res.ReversalID)
	})

	t.Run("void idempotent when already cancelled", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{
				"error": {
					"code": "DocumentStatusError",
					"message": "This document has been cancelled."
				}
			}`))
		}))
		defer srv.Close()

		c := newTestClient(t, srv.URL, nil)
		res, err := c.Reverse(context.Background(), billing.TaxReversalRequest{
			ExternalTransactionID: "inv_already_void",
			IsVoid:                true,
			Reference:             "void:99",
		})
		require.NoError(t, err)
		require.Equal(t, "inv_already_void", res.ReversalID)
	})

	t.Run("void locked period automatically falls back to full refund", func(t *testing.T) {
		var calls atomic.Int32
		var refundBody map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				require.Equal(t, "/api/v2/companies/ACME-US/transactions/inv_locked_1/void", r.URL.Path)
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{
					"error": {
						"code": "CannotModifyLockedTransaction",
						"message": "This document is locked and cannot be modified."
					}
				}`))
				return
			}
			require.Equal(t, "/api/v2/companies/ACME-US/transactions/inv_locked_1/refund", r.URL.Path)
			require.NoError(t, json.NewDecoder(r.Body).Decode(&refundBody))
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":   555,
				"code": refundBody["refundTransactionCode"],
			})
		}))
		defer srv.Close()

		c := newTestClient(t, srv.URL, nil)
		res, err := c.Reverse(context.Background(), billing.TaxReversalRequest{
			InvoiceID:             billing.InvoiceID(uuid.New()),
			ExternalTransactionID: "inv_locked_1",
			IsVoid:                true,
			IsFull:                true,
			Reference:             "void:2001",
			ReversedAt:            time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC),
		})
		require.NoError(t, err)
		require.Equal(t, int32(2), calls.Load())
		require.Equal(t, "Full", refundBody["refundType"])
		require.Equal(t, "2026-12-07", refundBody["refundDate"])
		require.Equal(t, "rev_void:2001", refundBody["refundTransactionCode"])
		require.Equal(t, "void:2001", refundBody["referenceCode"])
		require.Equal(t, "rev_void:2001", res.ReversalID)
	})

	t.Run("full refund", func(t *testing.T) {
		var refundBody map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, "/api/v2/companies/ACME-US/transactions/inv_full_1/refund", r.URL.Path)
			require.NoError(t, json.NewDecoder(r.Body).Decode(&refundBody))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id": 601, "code": "rev_cn_full_1"}`))
		}))
		defer srv.Close()

		c := newTestClient(t, srv.URL, nil)
		res, err := c.Reverse(context.Background(), billing.TaxReversalRequest{
			ExternalTransactionID: "inv_full_1",
			IsFull:                true,
			Reference:             "cn_full_1",
			ReversedAt:            time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC),
		})
		require.NoError(t, err)
		require.Equal(t, "Full", refundBody["refundType"])
		require.Equal(t, "rev_cn_full_1", res.ReversalID)
	})

	t.Run("partial credit note sends ReturnInvoice with negative lines and TaxDate override", func(t *testing.T) {
		var gotBody map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, "/api/v2/transactions/createoradjust", r.URL.Path)
			dec := json.NewDecoder(r.Body)
			dec.UseNumber()
			require.NoError(t, dec.Decode(&gotBody))
			model := gotBody["createTransactionModel"].(map[string]any)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 701, "code": model["code"]})
		}))
		defer srv.Close()

		c := newTestClient(t, srv.URL, nil)
		res, err := c.Reverse(context.Background(), billing.TaxReversalRequest{
			InvoiceID:             billing.InvoiceID(uuid.New()),
			CustomerID:            billing.CustomerID(uuid.New()),
			ExternalTransactionID: "inv_partial_1",
			IsFull:                false,
			Reference:             "CN-2026-042",
			Currency:              "USD",
			Behavior:              billing.TaxBehaviorExclusive,
			OriginalInvoiceDate:   time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC),
			ReversedAt:            time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC),
			Reason:                "Prorated downgrade credit",
			Address:               &billing.TaxAddress{Country: "US", State: "CA", PostalCode: "94105"},
			Lines: []billing.TaxReversalLine{
				{Position: 0, ProductKey: "pro-monthly", TaxCode: "SW054000", Description: "Pro credit", Quantity: 1, Subtotal: "25.5"},
			},
		})
		require.NoError(t, err)
		require.Equal(t, "rev_CN-2026-042", res.ReversalID)

		model := gotBody["createTransactionModel"].(map[string]any)
		require.Equal(t, "ReturnInvoice", model["type"])
		require.Equal(t, true, model["commit"])
		require.Equal(t, "rev_CN-2026-042", model["code"])
		require.Equal(t, "2026-12-07", model["date"])
		override := model["taxOverride"].(map[string]any)
		require.Equal(t, "TaxDate", override["type"])
		require.Equal(t, "2026-11-15", override["taxDate"])
		require.Equal(t, "Prorated downgrade credit", override["reason"])
		lines := model["lines"].([]any)
		require.Len(t, lines, 1)
		require.Equal(t, json.Number("-25.5"), lines[0].(map[string]any)["amount"])
	})
}

func TestErrorClassificationAndZeroSecretLeakage(t *testing.T) {
	const accountID = "acct_secret_99999"
	const licenseKey = "lic_ultra_secret_xyz"
	basicTok := base64.StdEncoding.EncodeToString([]byte(accountID + ":" + licenseKey))

	cases := []struct {
		name      string
		status    int
		body      string
		retryable bool
		wantCode  string
	}{
		{
			name:      "401 auth failure non-retryable",
			status:    http.StatusUnauthorized,
			body:      `{"error":{"code":"AuthenticationException","message":"Authorization Basic ` + basicTok + ` license_key=` + licenseKey + ` failed"}}`,
			retryable: false,
			wantCode:  "AuthenticationException",
		},
		{
			name:      "401 raw Basic token without Authorization keyword",
			status:    http.StatusUnauthorized,
			body:      `{"error":{"code":"AuthenticationException","message":"Basic ` + basicTok + `"}}`,
			retryable: false,
			wantCode:  "AuthenticationException",
		},
		{
			name:      "401 raw accountID without keyword",
			status:    http.StatusUnauthorized,
			body:      `{"error":{"code":"AuthenticationException","message":"rejected ` + accountID + `"}}`,
			retryable: false,
			wantCode:  "AuthenticationException",
		},
		{
			name:      "401 raw licenseKey without keyword",
			status:    http.StatusUnauthorized,
			body:      `{"error":{"code":"AuthenticationException","message":"bad credential ` + licenseKey + `"}}`,
			retryable: false,
			wantCode:  "AuthenticationException",
		},
		{
			name:      "403 forbidden non-retryable",
			status:    http.StatusForbidden,
			body:      `{"error":{"code":"Forbidden","message":"Insufficient permissions"}}`,
			retryable: false,
			wantCode:  "Forbidden",
		},
		{
			name:      "400 bad request non-retryable",
			status:    http.StatusBadRequest,
			body:      `{"error":{"code":"InvalidAddress","message":"Postal code is invalid"}}`,
			retryable: false,
			wantCode:  "InvalidAddress",
		},
		{
			name:      "422 unprocessable non-retryable",
			status:    http.StatusUnprocessableEntity,
			body:      `{"error":{"code":"ValidationError","message":"Invalid tax code"}}`,
			retryable: false,
			wantCode:  "ValidationError",
		},
		{
			name:      "429 rate limited retryable",
			status:    http.StatusTooManyRequests,
			body:      `{"error":{"code":"RateLimitExceeded","message":"Slow down"}}`,
			retryable: true,
			wantCode:  "RateLimitExceeded",
		},
		{
			name:      "503 unavailable retryable",
			status:    http.StatusServiceUnavailable,
			body:      `{"error":{"code":"ServiceUnavailable","message":"Upstream down"}}`,
			retryable: true,
			wantCode:  "ServiceUnavailable",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.status == http.StatusTooManyRequests {
					w.Header().Set("Retry-After", "5")
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			c, err := New(Config{
				Environment:           "sandbox",
				BaseURL:               srv.URL,
				AccountID:             accountID,
				LicenseKey:            licenseKey,
				CompanyCode:           "DEFAULT",
				Policy:                loopbackPolicy(),
				AllowInsecureLoopback: true,
			})
			require.NoError(t, err)

			_, err = c.Calculate(context.Background(), billing.TaxCalculationRequest{
				Currency: "USD",
				Lines:    []billing.TaxCalculationLine{{Position: 0, Description: "Test", Quantity: 1, Amount: "10"}},
			})
			require.Error(t, err)
			require.Equal(t, tc.retryable, taxhttp.IsRetryable(err))
			require.Equal(t, !tc.retryable, taxhttp.IsNonRetryable(err))

			var te *taxhttp.Error
			require.ErrorAs(t, err, &te)
			require.Equal(t, tc.status, te.StatusCode)
			require.Equal(t, tc.wantCode, te.Code)
			if tc.status == http.StatusTooManyRequests {
				require.Equal(t, 5*time.Second, te.RetryAfter)
			}

			// Zero secret leakage in error string or sanitized message.
			combined := err.Error() + " " + te.Message
			require.False(t, strings.Contains(combined, accountID), "account_id leaked in error: %s", combined)
			require.False(t, strings.Contains(combined, licenseKey), "license_key leaked in error: %s", combined)
			require.False(t, strings.Contains(combined, basicTok), "basic auth token leaked in error: %s", combined)
		})
	}
}

func TestCalculateSubCentMultiJurisdictionRoundingReconciliation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id": 90001,
			"code": "SO-ROUND-1",
			"totalTax": 1.00,
			"lines": [{
				"lineNumber": "0",
				"taxIncluded": false,
				"tax": 1.00,
				"taxableAmount": 10.00,
				"details": [
					{"id": 1, "jurisName": "STATE", "taxName": "STATE TAX", "taxType": "Sales", "rate": 0.0334, "tax": 0.334, "taxableAmount": 10.00},
					{"id": 2, "jurisName": "COUNTY", "taxName": "COUNTY TAX", "taxType": "Sales", "rate": 0.0334, "tax": 0.334, "taxableAmount": 10.00},
					{"id": 3, "jurisName": "CITY", "taxName": "CITY TAX", "taxType": "Sales", "rate": 0.0334, "tax": 0.334, "taxableAmount": 10.00}
				]
			}]
		}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL, nil)
	res, err := c.Calculate(context.Background(), billing.TaxCalculationRequest{
		Currency: "USD",
		Behavior: billing.TaxBehaviorExclusive,
		Lines:    []billing.TaxCalculationLine{{Position: 0, Description: "Widget", Quantity: 1, Amount: "10"}},
	})
	require.NoError(t, err)
	require.Equal(t, catalog.Decimal("1"), res.TaxAmount)
	require.Len(t, res.Lines, 3)
	require.Equal(t, catalog.Decimal("0.34"), res.Lines[0].TaxAmount)
	require.Equal(t, catalog.Decimal("0.33"), res.Lines[1].TaxAmount)
	require.Equal(t, catalog.Decimal("0.33"), res.Lines[2].TaxAmount)
}

func TestCalculateEmptyDetailsFallsBackToLineTax(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id": 90002,
			"code": "SO-NODETAILS",
			"totalTax": 7.50,
			"lines": [{
				"lineNumber": "0",
				"taxIncluded": false,
				"tax": 7.50,
				"taxableAmount": 100.00,
				"details": []
			}]
		}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL, nil)
	res, err := c.Calculate(context.Background(), billing.TaxCalculationRequest{
		Currency: "USD",
		Behavior: billing.TaxBehaviorExclusive,
		Lines:    []billing.TaxCalculationLine{{Position: 0, Description: "Plan", Quantity: 1, Amount: "100"}},
	})
	require.NoError(t, err)
	require.Equal(t, catalog.Decimal("7.5"), res.TaxAmount)
	require.Len(t, res.Lines, 1)
	require.NotNil(t, res.Lines[0].LinePosition)
	require.Equal(t, 0, *res.Lines[0].LinePosition)
	require.Equal(t, catalog.Decimal("7.5"), res.Lines[0].TaxAmount)
}

func TestCalculateZeroAndThreeDecimalISO4217Currencies(t *testing.T) {
	t.Run("JPY zero-decimal currency", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"id": 90010,
				"code": "SO-JPY",
				"totalTax": 100,
				"lines": [{
					"lineNumber": "0",
					"taxIncluded": false,
					"tax": 100,
					"taxableAmount": 1000,
					"details": [{
						"id": 10,
						"country": "JP",
						"jurisName": "JAPAN",
						"taxName": "JP CONSUMPTION TAX",
						"taxType": "VAT",
						"rate": 0.10,
						"tax": 100,
						"taxableAmount": 1000
					}]
				}]
			}`))
		}))
		defer srv.Close()

		c := newTestClient(t, srv.URL, nil)
		res, err := c.Calculate(context.Background(), billing.TaxCalculationRequest{
			Currency: "JPY",
			Behavior: billing.TaxBehaviorExclusive,
			Lines:    []billing.TaxCalculationLine{{Position: 0, Description: "Plan", Quantity: 1, Amount: "1000"}},
		})
		require.NoError(t, err)
		require.Equal(t, catalog.Decimal("100"), res.TaxAmount)
		require.Len(t, res.Lines, 1)
		require.Equal(t, catalog.Decimal("100"), res.Lines[0].TaxAmount)
		require.Equal(t, catalog.Decimal("1000"), res.Lines[0].TaxableAmount)
	})

	t.Run("KWD three-decimal currency", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"id": 90011,
				"code": "SO-KWD",
				"totalTax": 0.525,
				"lines": [{
					"lineNumber": "0",
					"taxIncluded": false,
					"tax": 0.525,
					"taxableAmount": 10.500,
					"details": [{
						"id": 11,
						"country": "KW",
						"jurisName": "KUWAIT",
						"taxName": "KW VAT",
						"taxType": "VAT",
						"rate": 0.05,
						"tax": 0.525,
						"taxableAmount": 10.500
					}]
				}]
			}`))
		}))
		defer srv.Close()

		c := newTestClient(t, srv.URL, nil)
		res, err := c.Calculate(context.Background(), billing.TaxCalculationRequest{
			Currency: "KWD",
			Behavior: billing.TaxBehaviorExclusive,
			Lines:    []billing.TaxCalculationLine{{Position: 0, Description: "Plan", Quantity: 1, Amount: "10.5"}},
		})
		require.NoError(t, err)
		require.Equal(t, catalog.Decimal("0.525"), res.TaxAmount)
		require.Len(t, res.Lines, 1)
		require.Equal(t, catalog.Decimal("0.525"), res.Lines[0].TaxAmount)
		require.Equal(t, catalog.Decimal("10.5"), res.Lines[0].TaxableAmount)
	})
}

func TestBoundFiftyCharFields(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id": 90020, "code": "SO-BOUND", "totalTax": 0, "lines": []}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL, nil)
	longEmail := strings.Repeat("user-email-", 8) + "@example.com"
	longProduct := strings.Repeat("prod-é-", 15)
	_, err := c.Calculate(context.Background(), billing.TaxCalculationRequest{
		Currency:      "USD",
		CustomerEmail: longEmail,
		Lines: []billing.TaxCalculationLine{
			{Position: 0, ProductKey: longProduct, Description: "Test", Quantity: 1, Amount: "10"},
		},
	})
	require.NoError(t, err)

	custCode := gotBody["customerCode"].(string)
	require.LessOrEqual(t, len(custCode), maxTransactionCodeLen)
	require.True(t, utf8.ValidString(custCode))

	reqLines := gotBody["lines"].([]any)
	itemCode := reqLines[0].(map[string]any)["itemCode"].(string)
	require.LessOrEqual(t, len(itemCode), maxTransactionCodeLen)
	require.True(t, utf8.ValidString(itemCode))
}

func TestReverseVoidClassificationAndIdempotentRefundRetry(t *testing.T) {
	t.Run("TransactionAlreadyCancelled is idempotent without calling refund", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			require.True(t, strings.HasSuffix(r.URL.Path, "/void"))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{
				"error": {
					"code": "TransactionAlreadyCancelled",
					"message": "Document status invalid."
				}
			}`))
		}))
		defer srv.Close()

		c := newTestClient(t, srv.URL, nil)
		res, err := c.Reverse(context.Background(), billing.TaxReversalRequest{
			ExternalTransactionID: "inv_cancelled_code",
			IsVoid:                true,
			Reference:             "void:300",
		})
		require.NoError(t, err)
		require.Equal(t, int32(1), calls.Load())
		require.Equal(t, "inv_cancelled_code", res.ReversalID)
	})

	t.Run("generic DocumentStatusError must NOT falsely trigger refund fallback", func(t *testing.T) {
		for _, body := range []string{
			`{"error":{"code":"DocumentStatusError","message":""}}`,
			`{"error":{"code":"DocumentStatusError","message":"Document is in Saved status and cannot be voided."}}`,
		} {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				require.True(t, strings.HasSuffix(r.URL.Path, "/void"))
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(body))
			}))

			c := newTestClient(t, srv.URL, nil)
			_, err := c.Reverse(context.Background(), billing.TaxReversalRequest{
				ExternalTransactionID: "inv_saved_status",
				IsVoid:                true,
				Reference:             "void:301",
			})
			srv.Close()
			require.Error(t, err)
			require.True(t, taxhttp.IsNonRetryable(err))
			require.Equal(t, int32(1), calls.Load(), "must not fall back to /refund on generic DocumentStatusError")
		}
	})

	t.Run("DocumentStatusError with locked detail triggers refund fallback", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{
					"error": {
						"code": "DocumentStatusError",
						"message": "Document cannot be modified",
						"details": [{
							"code": "CannotModifyLockedTransaction",
							"description": "This document is locked because it has already been filed."
						}]
					}
				}`))
				return
			}
			require.True(t, strings.HasSuffix(r.URL.Path, "/refund"))
			_, _ = w.Write([]byte(`{"id": 777, "code": "rev_void:302"}`))
		}))
		defer srv.Close()

		c := newTestClient(t, srv.URL, nil)
		res, err := c.Reverse(context.Background(), billing.TaxReversalRequest{
			ExternalTransactionID: "inv_detail_locked",
			IsVoid:                true,
			Reference:             "void:302",
			ReversedAt:            time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC),
		})
		require.NoError(t, err)
		require.Equal(t, int32(2), calls.Load())
		require.Equal(t, "rev_void:302", res.ReversalID)
	})

	t.Run("refundFull retry verifies existing ReturnInvoice idempotently", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				require.Equal(t, http.MethodPost, r.Method)
				require.Equal(t, "/api/v2/companies/ACME-US/transactions/inv_retry_1/refund", r.URL.Path)
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{
					"error": {
						"code": "TransactionAlreadyExists",
						"message": "Transaction rev_cn_retry_1 already exists."
					}
				}`))
				return
			}
			require.Equal(t, http.MethodGet, r.Method)
			require.Equal(t, "/api/v2/companies/ACME-US/transactions/rev_cn_retry_1", r.URL.Path)
			require.Equal(t, "ReturnInvoice", r.URL.Query().Get("documentType"))
			_, _ = w.Write([]byte(`{"id": 888, "code": "rev_cn_retry_1", "status": "Committed"}`))
		}))
		defer srv.Close()

		c := newTestClient(t, srv.URL, nil)
		res, err := c.Reverse(context.Background(), billing.TaxReversalRequest{
			ExternalTransactionID: "inv_retry_1",
			IsFull:                true,
			Reference:             "cn_retry_1",
			ReversedAt:            time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC),
		})
		require.NoError(t, err)
		require.Equal(t, int32(2), calls.Load())
		require.Equal(t, "rev_cn_retry_1", res.ReversalID)
	})

	t.Run("refundFull retry rejects cancelled existing ReturnInvoice", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"code":"DocumentCodeConflict","message":"Code already used"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"id": 889, "code": "rev_cn_retry_2", "status": "Cancelled"}`))
		}))
		defer srv.Close()

		c := newTestClient(t, srv.URL, nil)
		_, err := c.Reverse(context.Background(), billing.TaxReversalRequest{
			ExternalTransactionID: "inv_retry_2",
			IsFull:                true,
			Reference:             "cn_retry_2",
		})
		require.Error(t, err)
		require.Equal(t, int32(2), calls.Load())
	})

	t.Run("reverse rejects path traversal transaction codes", func(t *testing.T) {
		c := newTestClient(t, "http://127.0.0.1:9999", nil)
		for _, badCode := range []string{".", "..", "inv\x00bad"} {
			_, err := c.Reverse(context.Background(), billing.TaxReversalRequest{
				ExternalTransactionID: badCode,
				IsVoid:                true,
				Reference:             "void:bad",
			})
			require.Error(t, err, badCode)
		}
	})
}
