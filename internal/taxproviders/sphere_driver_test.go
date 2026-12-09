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
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/taxproviders"
)

type staticValuator struct {
	quote tax.ValuationQuote
}

func (s staticValuator) QuoteUSD(_ context.Context, _ string) (tax.ValuationQuote, error) {
	return s.quote, nil
}

func TestSphereDescriptorRegistrationAndValidation(t *testing.T) {
	desc, ok := taxproviders.GetDescriptor(string(billing.TaxProviderSphere))
	require.True(t, ok)
	require.Equal(t, "sphere", desc.Kind)
	require.Equal(t, "Sphere", desc.DisplayName)
	require.Equal(t, []string{"live", "test"}, desc.Environments)

	// Valid Sphere entry with optional default_product_id.
	require.NoError(t, taxproviders.ValidateEntry(taxproviders.Entry{
		Key:         "sphere-main",
		Kind:        string(billing.TaxProviderSphere),
		Environment: "live",
		Settings:    map[string]any{taxproviders.SettingDefaultProductID: "prod_default"},
		SecretKeys:  []string{taxproviders.SecretAPIKey},
		Active:      true,
	}))

	// Valid Sphere entry with empty settings.
	require.NoError(t, taxproviders.ValidateEntry(taxproviders.Entry{
		Key:         "sphere-test",
		Kind:        string(billing.TaxProviderSphere),
		Environment: "test",
		SecretKeys:  []string{taxproviders.SecretAPIKey},
		Active:      true,
	}))

	// Missing api_key secret is refused.
	err := taxproviders.ValidateEntry(taxproviders.Entry{
		Key:         "sphere-no-key",
		Kind:        string(billing.TaxProviderSphere),
		Environment: "test",
		Active:      true,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "api_key")

	// Unknown setting (e.g. endpoint_url) is refused for Sphere.
	err = taxproviders.ValidateEntry(taxproviders.Entry{
		Key:         "sphere-bad-setting",
		Kind:        string(billing.TaxProviderSphere),
		Environment: "test",
		Settings:    map[string]any{taxproviders.SettingEndpointURL: "https://example.com"},
		SecretKeys:  []string{taxproviders.SecretAPIKey},
		Active:      true,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "endpoint_url")

	// Control characters in default_product_id are refused.
	err = taxproviders.ValidateEntry(taxproviders.Entry{
		Key:         "sphere-ctrl",
		Kind:        string(billing.TaxProviderSphere),
		Environment: "test",
		Settings:    map[string]any{taxproviders.SettingDefaultProductID: "prod_bad\nline"},
		SecretKeys:  []string{taxproviders.SecretAPIKey},
		Active:      true,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "control characters")
}

func TestProviderEndpointsSphereValidationAndFakes(t *testing.T) {
	ep := billing.ProviderEndpoints{SphereAPIURL: "http://127.0.0.1:18080"}
	require.NoError(t, config.ValidateProviderEndpoints(ep))
	require.Equal(t, []string{"Deps.ProviderEndpoints.SphereAPIURL"}, config.ProviderEndpointFakes(ep))

	badHost := billing.ProviderEndpoints{SphereAPIURL: "https://api.getsphere.com/v1"}
	require.ErrorIs(t, config.ValidateProviderEndpoints(badHost), config.ErrLoopbackEndpoint)

	nonLoopbackIP := billing.ProviderEndpoints{SphereAPIURL: "http://10.0.0.1:8080"}
	require.ErrorIs(t, config.ValidateProviderEndpoints(nonLoopbackIP), config.ErrLoopbackEndpoint)
}

func TestMerchantTaxRouterSphereLiveVsTestLoopbackEnforcement(t *testing.T) {
	const apiKey = "sph_test_router_loopback"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, apiKey, r.Header.Get("X-API-KEY"))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"message": "ok",
			"data": map[string]any{
				"sphere_tax_calculation_id": "calc_router_1",
				"lines": []map[string]any{
					{
						"id":             "line_0",
						"calculation_id": "line_calc_0",
						"tax_amounts": []map[string]any{
							{
								"amount":         825,
								"taxable_amount": 10000,
								"tax_rate": map[string]any{
									"percentage":        8.25,
									"inclusive":         false,
									"display_name":      "CA Sales Tax",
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

	liveMid := billing.MerchantID(uuid.New())
	testMid := billing.MerchantID(uuid.New())
	emptyEnvMid := billing.MerchantID(uuid.New())

	router := taxproviders.NewRouter(taxproviders.RouterOptions{
		Registry: taxproviders.DefaultRegistry(),
		Endpoints: map[string]string{
			string(billing.TaxProviderSphere): srv.URL,
		},
		Config: func(_ context.Context, mid billing.MerchantID) (map[string]taxproviders.ProviderDoc, error) {
			switch mid {
			case liveMid:
				return map[string]taxproviders.ProviderDoc{
					"sphere-live": {
						Key:         "sphere-live",
						Kind:        string(billing.TaxProviderSphere),
						Environment: "live",
						Secrets:     map[string]string{taxproviders.SecretAPIKey: apiKey},
						Active:      true,
						Revision:    1,
					},
				}, nil
			case emptyEnvMid:
				return map[string]taxproviders.ProviderDoc{
					"sphere-default-env": {
						Key:      "sphere-default-env",
						Kind:     string(billing.TaxProviderSphere),
						Secrets:  map[string]string{taxproviders.SecretAPIKey: apiKey},
						Active:   true,
						Revision: 1,
					},
				}, nil
			case testMid:
				return map[string]taxproviders.ProviderDoc{
					"sphere-test": {
						Key:         "sphere-test",
						Kind:        string(billing.TaxProviderSphere),
						Environment: "test",
						Settings:    map[string]any{taxproviders.SettingDefaultProductID: "prod_test"},
						Secrets:     map[string]string{taxproviders.SecretAPIKey: apiKey},
						Active:      true,
						Revision:    1,
					},
				}, nil
			default:
				return nil, nil
			}
		},
	})

	// Live Sphere provider must refuse loopback override explicitly.
	_, err := router.Calculate(context.Background(), billing.TaxCalculationRequest{
		MerchantID: liveMid,
		Currency:   "USD",
		Lines:      []billing.TaxCalculationLine{{Position: 0, ProductKey: "pro", Amount: "100.00"}},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "loopback")
	require.Contains(t, err.Error(), "live")

	// Omitted environment defaults to live and must also refuse loopback override.
	_, err = router.Calculate(context.Background(), billing.TaxCalculationRequest{
		MerchantID: emptyEnvMid,
		Currency:   "USD",
		Lines:      []billing.TaxCalculationLine{{Position: 0, ProductKey: "pro", Amount: "100.00"}},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "loopback")

	// Test Sphere provider routes through loopback override and stamps ProviderKey.
	res, err := router.Calculate(context.Background(), billing.TaxCalculationRequest{
		MerchantID: testMid,
		Currency:   "USD",
		Lines:      []billing.TaxCalculationLine{{Position: 0, Amount: "100.00"}},
	})
	require.NoError(t, err)
	require.Equal(t, "sphere-test", res.ProviderKey)
	require.Equal(t, "calc_router_1", res.CalculationID)
	require.Equal(t, catalog.Decimal("8.25"), res.TaxAmount)
}

func TestEndToEndMerchantTaxRouterAndTaxEngineSolanaSOLAndUSDC(t *testing.T) {
	const apiKey = "sph_test_solana_e2e"
	var sawCalcAmounts []int64
	var sawCommitBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, apiKey, r.Header.Get("X-API-KEY"))
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/calculate_tax":
			var req struct {
				Currency  string `json:"currency"`
				LineItems []struct {
					ID           string `json:"id"`
					Amount       int64  `json:"amount"`
					TaxInclusive bool   `json:"tax_inclusive"`
				} `json:"line_items"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			require.Equal(t, "usd", req.Currency)
			amt := req.LineItems[0].Amount
			sawCalcAmounts = append(sawCalcAmounts, amt)

			if req.LineItems[0].TaxInclusive {
				// 10% inclusive on $55.00 (5500 cents) -> $5.00 tax (500 cents) on $50.00 base (5000 cents).
				_ = json.NewEncoder(w).Encode(map[string]any{
					"message": "ok",
					"data": map[string]any{
						"sphere_tax_calculation_id": "calc_usdc_incl_1",
						"lines": []map[string]any{
							{
								"id":             "line_0",
								"calculation_id": "usdc_line_0",
								"tax_amounts": []map[string]any{
									{
										"amount":         500,
										"taxable_amount": 5000,
										"tax_rate": map[string]any{
											"percentage":        10.0,
											"inclusive":         true,
											"display_name":      "VAT 10%",
											"jurisdiction":      "Australia",
											"country":           "AU",
											"tax_type":          "gst",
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

			// 10% exclusive on $200.00 (20000 cents) -> $20.00 tax (2000 cents).
			_ = json.NewEncoder(w).Encode(map[string]any{
				"message": "ok",
				"data": map[string]any{
					"sphere_tax_calculation_id": "calc_sol_excl_1",
					"lines": []map[string]any{
						{
							"id":             "line_0",
							"calculation_id": "sol_line_0",
							"tax_amounts": []map[string]any{
								{
									"amount":         2000,
									"taxable_amount": 20000,
									"tax_rate": map[string]any{
										"percentage":        10.0,
										"inclusive":         false,
										"display_name":      "CA Sales Tax",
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

		case "/transactions":
			require.NoError(t, json.NewDecoder(r.Body).Decode(&sawCommitBody))
			_ = json.NewEncoder(w).Encode(map[string]any{
				"external_id": sawCommitBody["external_id"],
				"type":        sawCommitBody["type"],
				"status":      "finalized",
				"currency":    "usd",
			})

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	mid := uuid.New()
	cid := uuid.New()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	pub := now.Add(-10 * time.Second)

	router := taxproviders.NewRouter(taxproviders.RouterOptions{
		Registry: taxproviders.DefaultRegistry(),
		Endpoints: map[string]string{
			string(billing.TaxProviderSphere): srv.URL,
		},
		Config: func(_ context.Context, m billing.MerchantID) (map[string]taxproviders.ProviderDoc, error) {
			if m.UUID() != mid {
				return nil, nil
			}
			return map[string]taxproviders.ProviderDoc{
				"sphere-solana": {
					Key:         "sphere-solana",
					Kind:        string(billing.TaxProviderSphere),
					Environment: "test",
					Settings:    map[string]any{taxproviders.SettingDefaultProductID: "prod_sol_sub"},
					Secrets:     map[string]string{taxproviders.SecretAPIKey: apiKey},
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

	// 1. SOL -> USD valuation ($200/SOL): 1.0 SOL (1_000_000_000 lamports) -> $200.00 -> 10% tax = $20.00 -> 0.1 SOL (100_000_000 lamports).
	solCalc, err := tax.Calculate(context.Background(), nil, nil, settings, router, tax.Input{
		MerchantID:   mid,
		CustomerID:   cid,
		Currency:     "SOL",
		CalculatedAt: now,
		Valuator: staticValuator{
			quote: tax.ValuationQuote{
				Symbol:        "SOL",
				USD:           200.0,
				Source:        "pyth",
				FeedID:        "ef0d8b6fda2ceba41da15d4095d1da392a0d2f8ed0c6c7bc0f4cfac8c280b56d",
				ConfidenceBPS: 5.0,
				PublishedAt:   &pub,
			},
		},
		Address: &billing.TaxAddress{City: "San Francisco", State: "CA", PostalCode: "94105", Country: "US"},
		Lines: []tax.LineInput{
			{Position: 0, ProductID: uuid.New(), ProductKey: "sol-pass", Description: "Solana Pass", Quantity: 1, TaxableAmount: 1_000_000_000},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, solCalc.ProviderKey)
	require.Equal(t, "sphere-solana", *solCalc.ProviderKey)
	require.NotNil(t, solCalc.CalculationID)
	require.Equal(t, "calc_sol_excl_1", *solCalc.CalculationID)
	require.NotNil(t, solCalc.Valuation)
	require.Equal(t, catalog.Currency("SOL"), solCalc.Valuation.SourceCurrency)
	require.Equal(t, catalog.Currency("USD"), solCalc.Valuation.TargetCurrency)
	require.Equal(t, catalog.Decimal("200"), solCalc.Valuation.Rate)
	require.Equal(t, int64(100_000_000), solCalc.TaxAmount)
	require.Equal(t, int64(0), solCalc.TaxInclusiveAmount)
	require.Len(t, solCalc.Lines, 1)
	require.NotNil(t, solCalc.Lines[0].ProviderRef)
	require.Equal(t, "sol_line_0", *solCalc.Lines[0].ProviderRef)

	// 2. USDC 1:1 peg with inclusive-only Solana recurring renewal constraint.
	usdcCalc, err := tax.Calculate(context.Background(), nil, nil, settings, router, tax.Input{
		MerchantID:           mid,
		CustomerID:           cid,
		Currency:             "USDC",
		CalculatedAt:         now,
		BehaviorOverride:     billing.TaxBehaviorInclusive,
		RequireInclusiveOnly: true,
		Address:              &billing.TaxAddress{City: "Sydney", State: "NSW", PostalCode: "2000", Country: "AU"},
		Lines: []tax.LineInput{
			{Position: 0, ProductID: uuid.New(), ProductKey: "usdc-pro", Description: "USDC Pro", Quantity: 1, TaxableAmount: 55_000_000},
		},
	})
	require.NoError(t, err)
	require.Equal(t, "sphere-solana", *usdcCalc.ProviderKey)
	require.Equal(t, "calc_usdc_incl_1", *usdcCalc.CalculationID)
	require.NotNil(t, usdcCalc.Valuation)
	require.Equal(t, "stablecoin_peg", usdcCalc.Valuation.Source)
	require.Equal(t, int64(0), usdcCalc.TaxAmount)
	require.Equal(t, int64(5_000_000), usdcCalc.TaxInclusiveAmount)
	require.Equal(t, billing.TaxTypeGST, usdcCalc.Lines[0].TaxType)
	require.Equal(t, []int64{20000, 5500}, sawCalcAmounts)

	// 3. Commit SOL-settled invoice in fiat USD via MerchantTaxRouter.
	invID := billing.InvoiceID(uuid.New())
	commitRes, err := router.Commit(context.Background(), billing.TaxCommitRequest{
		MerchantID:         billing.MerchantID(mid),
		InvoiceID:          invID,
		CustomerID:         billing.CustomerID(cid),
		ProviderKey:        *solCalc.ProviderKey,
		CalculationID:      *solCalc.CalculationID,
		Currency:           "USD",
		SettlementCurrency: "SOL",
		Valuation:          solCalc.Valuation,
		Subtotal:           "200.00",
		TaxAmount:          "20.00",
		Total:              "220.00",
		Lines: []billing.TaxCommitLine{
			{Position: 0, ProductKey: "sol-pass", Quantity: 1, Subtotal: "200.00", TaxableAmount: "200.00", TaxAmount: "20.00"},
		},
		CommittedAt: now,
	})
	require.NoError(t, err)
	require.Equal(t, invID.String(), commitRes.TransactionID)
	require.Equal(t, "calc_sol_excl_1", sawCommitBody["sphere_tax_calculation_id"])
	require.Equal(t, "SOL", sawCommitBody["metadata"].(map[string]any)["settlement_currency"])
}

func TestMerchantTaxRouterLoopbackOverrideAllowlistAndHTTPIsolation(t *testing.T) {
	const apiKey = "sph_test_isolation"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"message": "ok",
			"data": map[string]any{
				"sphere_tax_calculation_id": "calc_sandbox_1",
				"lines":                     []any{},
			},
		})
	}))
	defer srv.Close()

	// 1. Non-test/non-sandbox environments (mainnet, live, empty) must all be refused.
	mainnetMid := billing.MerchantID(uuid.New())
	sandboxMid := billing.MerchantID(uuid.New())
	httpLoopbackMid := billing.MerchantID(uuid.New())

	router := taxproviders.NewRouter(taxproviders.RouterOptions{
		Registry: taxproviders.DefaultRegistry(),
		Endpoints: map[string]string{
			string(billing.TaxProviderSphere): srv.URL,
		},
		Config: func(_ context.Context, mid billing.MerchantID) (map[string]taxproviders.ProviderDoc, error) {
			switch mid {
			case mainnetMid:
				return map[string]taxproviders.ProviderDoc{
					"sphere-mainnet": {
						Key:         "sphere-mainnet",
						Kind:        string(billing.TaxProviderSphere),
						Environment: "mainnet",
						Secrets:     map[string]string{taxproviders.SecretAPIKey: apiKey},
						Active:      true,
						Revision:    1,
					},
				}, nil
			case sandboxMid:
				return map[string]taxproviders.ProviderDoc{
					"sphere-sandbox": {
						Key:         "sphere-sandbox",
						Kind:        string(billing.TaxProviderSphere),
						Environment: "sandbox",
						Secrets:     map[string]string{taxproviders.SecretAPIKey: apiKey},
						Active:      true,
						Revision:    1,
					},
				}, nil
			case httpLoopbackMid:
				return map[string]taxproviders.ProviderDoc{
					"http-loopback": {
						Key:         "http-loopback",
						Kind:        string(billing.TaxProviderHTTP),
						Environment: "test",
						Settings:    map[string]any{taxproviders.SettingEndpointURL: srv.URL},
						Secrets:     map[string]string{taxproviders.SecretAPIKey: "sk_test"},
						Active:      true,
						Revision:    1,
					},
				}, nil
			default:
				return nil, nil
			}
		},
	})

	_, err := router.Calculate(context.Background(), billing.TaxCalculationRequest{
		MerchantID: mainnetMid,
		Currency:   "USD",
		Lines:      []billing.TaxCalculationLine{{Position: 0, ProductKey: "pro", Amount: "10.00"}},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "loopback")

	// Sandbox environment is allowed on loopback override.
	res, err := router.Calculate(context.Background(), billing.TaxCalculationRequest{
		MerchantID: sandboxMid,
		Currency:   "USD",
		Lines:      []billing.TaxCalculationLine{{Position: 0, ProductKey: "pro", Amount: "10.00"}},
	})
	require.NoError(t, err)
	require.Equal(t, "sphere-sandbox", res.ProviderKey)

	// Isolation: an "http" provider on the SAME router with Endpoints["sphere"] must still reject loopback URLs.
	_, err = router.Calculate(context.Background(), billing.TaxCalculationRequest{
		MerchantID: httpLoopbackMid,
		Currency:   "USD",
		Lines:      []billing.TaxCalculationLine{{Position: 0, ProductKey: "pro", Amount: "10.00"}},
	})
	require.Error(t, err)

	// 2. Non-loopback URLs in RouterOptions.Endpoints are refused explicitly.
	for _, badEndpoint := range []string{
		"https://api.getsphere.com/v1",
		"http://10.0.0.1:8080",
		"http://localhost:8080",
		"http://127.0.0.1:8080?foo=bar",
	} {
		badRouter := taxproviders.NewRouter(taxproviders.RouterOptions{
			Registry: taxproviders.DefaultRegistry(),
			Endpoints: map[string]string{
				string(billing.TaxProviderSphere): badEndpoint,
			},
			Config: func(_ context.Context, _ billing.MerchantID) (map[string]taxproviders.ProviderDoc, error) {
				return map[string]taxproviders.ProviderDoc{
					"sphere-test": {
						Key:         "sphere-test",
						Kind:        string(billing.TaxProviderSphere),
						Environment: "test",
						Secrets:     map[string]string{taxproviders.SecretAPIKey: apiKey},
						Active:      true,
						Revision:    1,
					},
				}, nil
			},
		})
		_, err := badRouter.Calculate(context.Background(), billing.TaxCalculationRequest{
			MerchantID: sandboxMid,
			Currency:   "USD",
			Lines:      []billing.TaxCalculationLine{{Position: 0, ProductKey: "pro", Amount: "10.00"}},
		})
		require.Error(t, err, "expected non-loopback endpoint %q to be refused", badEndpoint)
		require.Contains(t, err.Error(), "loopback")
	}

	// 3. HTTPDriver.New explicitly refuses non-empty EndpointOverride.
	_, err = (taxproviders.HTTPDriver{}).New(taxproviders.Credentials{
		Key:              "http-override",
		Kind:             string(billing.TaxProviderHTTP),
		Environment:      "test",
		EndpointOverride: srv.URL,
		Settings:         map[string]any{taxproviders.SettingEndpointURL: "https://tax.example.com"},
		Secrets:          map[string]string{taxproviders.SecretAPIKey: "sk_test"},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "endpoint overrides are not supported")
}
