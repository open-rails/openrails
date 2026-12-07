package taxproviders_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/integrations/tax/numeral"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/taxproviders"
)

func TestNumeralDriverDescriptorAndValidation(t *testing.T) {
	reg := taxproviders.DefaultRegistry()
	desc, ok := reg.Descriptor(string(billing.TaxProviderNumeral))
	require.True(t, ok)
	require.Equal(t, "numeral", desc.Kind)
	require.Equal(t, "Numeral", desc.DisplayName)
	require.Equal(t, []string{"live", "sandbox"}, desc.Environments)
	require.True(t, desc.SupportsEnvironment("live"))
	require.True(t, desc.SupportsEnvironment("sandbox"))
	require.False(t, desc.SupportsEnvironment("test"))

	// Valid entries
	for _, ipMode := range []any{nil, "", "off", "lenient", "strict"} {
		settings := map[string]any{}
		if ipMode != nil {
			settings[taxproviders.SettingIPResolution] = ipMode
		}
		err := taxproviders.ValidateEntry(taxproviders.Entry{
			Key:         "numeral-main",
			Kind:        string(billing.TaxProviderNumeral),
			Environment: "sandbox",
			Settings:    settings,
			SecretKeys:  []string{taxproviders.SecretAPIKey},
			Active:      true,
		})
		require.NoError(t, err, "ip_resolution=%v", ipMode)
	}

	// Invalid ip_resolution refused
	err := taxproviders.ValidateEntry(taxproviders.Entry{
		Key:         "numeral-main",
		Kind:        string(billing.TaxProviderNumeral),
		Environment: "sandbox",
		Settings:    map[string]any{taxproviders.SettingIPResolution: "auto"},
		SecretKeys:  []string{taxproviders.SecretAPIKey},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "ip_resolution")

	// Unknown setting refused
	err = taxproviders.ValidateEntry(taxproviders.Entry{
		Key:         "numeral-main",
		Kind:        string(billing.TaxProviderNumeral),
		Environment: "live",
		Settings:    map[string]any{"endpoint_url": "https://example.com"},
		SecretKeys:  []string{taxproviders.SecretAPIKey},
	})
	require.Error(t, err)

	// ValidateSecrets enforces sk_prod_ vs sk_test_ without echoing secret
	require.NotNil(t, desc.ValidateSecrets)
	require.NoError(t, desc.ValidateSecrets("live", map[string]string{taxproviders.SecretAPIKey: "sk_prod_valid_123"}))
	require.NoError(t, desc.ValidateSecrets("sandbox", map[string]string{taxproviders.SecretAPIKey: "sk_test_valid_123"}))
	badErr := desc.ValidateSecrets("live", map[string]string{taxproviders.SecretAPIKey: "sk_test_wrong_env_secret"})
	require.Error(t, badErr)
	require.NotContains(t, badErr.Error(), "sk_test_wrong_env_secret")
}

func TestMerchantTaxRouterLoopbackOverrideLiveRefusalAndSandboxAllowed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, numeral.APIVersion, r.Header.Get("X-API-Version"))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":                     "calc_loopback_ok",
			"customer_currency_code": "USD",
			"tax_included_in_amount": false,
			"total_tax_amount":       80,
			"line_items": []map[string]any{
				{
					"line_item_id": "li_0",
					"tax_amount":   80,
					"product":      map[string]any{"reference_line_item_id": "line_0"},
					"tax_jurisdictions": []map[string]any{
						{"jurisdiction_name": "Texas", "rate_type": "STATE SALES TAX", "tax_rate": 0.08},
					},
				},
			},
		})
	}))
	defer srv.Close()

	liveMid := billing.MerchantID(uuid.New())
	sandboxMid := billing.MerchantID(uuid.New())

	// Note: strict default httpx.Policy{} (zero value) — router must still route
	// overridden non-live Numeral to the loopback fake while refusing live!
	router := taxproviders.NewRouter(taxproviders.RouterOptions{
		Registry: taxproviders.DefaultRegistry(),
		Endpoints: map[string]string{
			string(billing.TaxProviderNumeral): srv.URL,
		},
		Config: func(_ context.Context, mid billing.MerchantID) (map[string]taxproviders.ProviderDoc, error) {
			switch mid {
			case liveMid:
				return map[string]taxproviders.ProviderDoc{
					"numeral-live": {
						Key:         "numeral-live",
						Kind:        string(billing.TaxProviderNumeral),
						Environment: "live",
						Secrets:     map[string]string{taxproviders.SecretAPIKey: "sk_prod_live_999"},
						Active:      true,
						Revision:    1,
					},
				}, nil
			case sandboxMid:
				return map[string]taxproviders.ProviderDoc{
					"numeral-sbx": {
						Key:         "numeral-sbx",
						Kind:        string(billing.TaxProviderNumeral),
						Environment: "sandbox",
						Settings:    map[string]any{taxproviders.SettingIPResolution: "lenient"},
						Secrets:     map[string]string{taxproviders.SecretAPIKey: "sk_test_sbx_999"},
						Active:      true,
						Revision:    1,
					},
				}, nil
			default:
				return nil, nil
			}
		},
	})

	// Live merchant MUST be refused when loopback endpoint override is wired.
	_, err := router.Calculate(context.Background(), billing.TaxCalculationRequest{
		MerchantID: liveMid,
		Currency:   "USD",
		Behavior:   billing.TaxBehaviorExclusive,
		Lines:      []billing.TaxCalculationLine{{Position: 0, Description: "Plan", Quantity: 1, Amount: "10.00"}},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "test or sandbox")

	// HTTPDriver must refuse non-empty EndpointOverride.
	_, err = (taxproviders.HTTPDriver{}).New(taxproviders.Credentials{
		Key:              "http-1",
		Kind:             string(billing.TaxProviderHTTP),
		Environment:      "test",
		Settings:         map[string]any{taxproviders.SettingEndpointURL: "https://tax.example.com"},
		Secrets:          map[string]string{taxproviders.SecretAPIKey: "sk_test_http"},
		EndpointOverride: srv.URL,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "endpoint override")

	// Sandbox merchant succeeds cleanly through the loopback fake and stamps provider key.
	res, err := router.Calculate(context.Background(), billing.TaxCalculationRequest{
		MerchantID: sandboxMid,
		Currency:   "USD",
		Behavior:   billing.TaxBehaviorExclusive,
		Address:    &billing.TaxAddress{Country: "US", State: "TX", PostalCode: "78701"},
		Lines:      []billing.TaxCalculationLine{{Position: 0, Description: "Plan", Quantity: 1, Amount: "10.00"}},
	})
	require.NoError(t, err)
	require.Equal(t, "numeral-sbx", res.ProviderKey)
	require.Equal(t, "calc_loopback_ok", res.CalculationID)
	require.Equal(t, "0.8", string(res.TaxAmount))
}

func TestEndToEndNumeralWithTaxEngineSolanaSOLAndUSDCFlows(t *testing.T) {
	var lastCalcCurrency string
	var lastCalcAmount int64
	var lastCalcInclusive bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, numeral.APIVersion, r.Header.Get("X-API-Version"))
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/tax/calculations":
			var body struct {
				OrderDetails struct {
					CustomerCurrencyCode string `json:"customer_currency_code"`
					TaxIncludedInAmount  bool   `json:"tax_included_in_amount"`
					LineItems            []struct {
						Amount int64 `json:"amount"`
					} `json:"line_items"`
				} `json:"order_details"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			lastCalcCurrency = body.OrderDetails.CustomerCurrencyCode
			lastCalcInclusive = body.OrderDetails.TaxIncludedInAmount
			lastCalcAmount = body.OrderDetails.LineItems[0].Amount

			if body.OrderDetails.TaxIncludedInAmount {
				// Inclusive 20% VAT on $12.00 USDC -> $2.00 inclusive tax (200 cents)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":                     "calc_usdc_vat_1",
					"customer_currency_code": "USD",
					"tax_included_in_amount": true,
					"total_tax_amount":       200,
					"line_items": []map[string]any{
						{
							"line_item_id": "li_usdc_0",
							"tax_amount":   200,
							"product":      map[string]any{"reference_line_item_id": "line_0"},
							"tax_jurisdictions": []map[string]any{
								{"jurisdiction_name": "United Kingdom", "rate_type": "VAT", "tax_rate": 0.20},
							},
						},
					},
				})
				return
			}
			// Exclusive 10% US sales tax on 1 SOL valued at $150.00 -> $15.00 tax (1500 cents)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                     "calc_sol_us_1",
				"customer_currency_code": "USD",
				"tax_included_in_amount": false,
				"total_tax_amount":       1500,
				"line_items": []map[string]any{
					{
						"line_item_id": "li_sol_0",
						"tax_amount":   1500,
						"product":      map[string]any{"reference_line_item_id": "line_0"},
						"tax_jurisdictions": []map[string]any{
							{"jurisdiction_name": "California", "rate_type": "STATE SALES TAX", "tax_rate": 0.10},
						},
					},
				},
			})
		case "/tax/transactions":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "tr_sol_1"})
		case "/tax/refunds":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "ref_sol_1"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	mid := uuid.New()
	router := taxproviders.NewRouter(taxproviders.RouterOptions{
		Registry: taxproviders.DefaultRegistry(),
		Endpoints: map[string]string{
			string(billing.TaxProviderNumeral): srv.URL,
		},
		Config: func(_ context.Context, id billing.MerchantID) (map[string]taxproviders.ProviderDoc, error) {
			if id != billing.MerchantID(mid) {
				return nil, nil
			}
			return map[string]taxproviders.ProviderDoc{
				"numeral-sbx": {
					Key:         "numeral-sbx",
					Kind:        string(billing.TaxProviderNumeral),
					Environment: "sandbox",
					Secrets:     map[string]string{taxproviders.SecretAPIKey: "sk_test_solana_e2e"},
					Active:      true,
					Revision:    1,
				},
			}, nil
		},
	})

	settings := billing.TaxSettings{
		Mode:            billing.TaxModeExternal,
		DefaultBehavior: billing.TaxBehaviorExclusive,
		FallbackOnError: billing.TaxFallbackFailClosed,
	}

	// 1. Solana SOL -> USD valuation ($150/SOL): 1 SOL (1_000_000_000 lamports) -> $150.00 -> $15.00 tax -> 0.1 SOL (100_000_000 lamports)
	solValuator := tax.PythValuator{
		FallbackUSD: func(_ context.Context, sym string) (float64, error) {
			require.Equal(t, "SOL", sym)
			return 150.0, nil
		},
		Source: "pyth",
	}
	solCalc, err := tax.Calculate(context.Background(), nil, nil, settings, router, tax.Input{
		MerchantID:   mid,
		CustomerID:   uuid.New(),
		Currency:     "SOL",
		CalculatedAt: time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC),
		Valuator:     solValuator,
		Address:      &billing.TaxAddress{Country: "US", State: "CA", PostalCode: "94107"},
		Lines: []tax.LineInput{
			{Position: 0, ProductID: uuid.New(), ProductKey: "pro", Description: "Pro Annual", Quantity: 1, TaxableAmount: 1_000_000_000},
		},
	})
	require.NoError(t, err)
	require.Equal(t, "USD", lastCalcCurrency)
	require.Equal(t, int64(15000), lastCalcAmount)
	require.False(t, lastCalcInclusive)
	require.NotNil(t, solCalc.ProviderKey)
	require.Equal(t, "numeral-sbx", *solCalc.ProviderKey)
	require.NotNil(t, solCalc.CalculationID)
	require.Equal(t, "calc_sol_us_1", *solCalc.CalculationID)
	require.NotNil(t, solCalc.Valuation)
	require.Equal(t, "SOL", string(solCalc.Valuation.SourceCurrency))
	require.Equal(t, "USD", string(solCalc.Valuation.TargetCurrency))
	require.Equal(t, "150", string(solCalc.Valuation.Rate))
	require.Equal(t, int64(100_000_000), solCalc.TaxAmount, "10%% of 1 SOL = 0.1 SOL in lamports")
	require.Equal(t, int64(0), solCalc.TaxInclusiveAmount)

	// 2. Solana USDC 1:1 peg flow with RequireInclusiveOnly (fixed-pull recurring renewal):
	//    12 USDC (12_000_000 micro-units) -> $12.00 USD inclusive -> $2.00 VAT -> 2_000_000 micro-USDC inclusive tax
	usdcCalc, err := tax.Calculate(context.Background(), nil, nil, settings, router, tax.Input{
		MerchantID:           mid,
		CustomerID:           uuid.New(),
		Currency:             "USDC",
		BehaviorOverride:     billing.TaxBehaviorInclusive,
		RequireInclusiveOnly: true,
		CalculatedAt:         time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC),
		Address:              &billing.TaxAddress{Country: "GB", PostalCode: "SW1A 1AA"},
		Lines: []tax.LineInput{
			{Position: 0, ProductID: uuid.New(), ProductKey: "monthly", Description: "Monthly Sub", Quantity: 1, TaxableAmount: 12_000_000},
		},
	})
	require.NoError(t, err)
	require.Equal(t, "USD", lastCalcCurrency)
	require.Equal(t, int64(1200), lastCalcAmount)
	require.True(t, lastCalcInclusive)
	require.NotNil(t, usdcCalc.Valuation)
	require.Equal(t, "stablecoin_peg", usdcCalc.Valuation.Source)
	require.Equal(t, int64(0), usdcCalc.TaxAmount)
	require.Equal(t, int64(2_000_000), usdcCalc.TaxInclusiveAmount, "$2.00 VAT in USDC micro-units")

	// 3. Commit & Reverse round-trip through MerchantTaxRouter
	invID := billing.InvoiceID(uuid.New())
	commitRes, err := router.Commit(context.Background(), billing.TaxCommitRequest{
		MerchantID:    billing.MerchantID(mid),
		InvoiceID:     invID,
		ProviderKey:   "numeral-sbx",
		CalculationID: "calc_sol_us_1",
		Currency:      "USD",
		CommittedAt:   time.Date(2026, 12, 7, 12, 5, 0, 0, time.UTC),
	})
	require.NoError(t, err)
	require.Equal(t, "tr_sol_1", commitRes.TransactionID)

	revRes, err := router.Reverse(context.Background(), billing.TaxReversalRequest{
		MerchantID:            billing.MerchantID(mid),
		InvoiceID:             invID,
		ProviderKey:           "numeral-sbx",
		ExternalTransactionID: "tr_sol_1",
		IsFull:                true,
		Reference:             "cn_sol_1",
		Currency:              "USD",
		Amount:                "165.00",
		TaxAmount:             "15.00",
		ReversedAt:            time.Date(2026, 12, 7, 13, 0, 0, 0, time.UTC),
	})
	require.NoError(t, err)
	require.Equal(t, "ref_sol_1", revRes.ReversalID)
}
