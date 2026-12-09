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

type stubValuator struct {
	quote tax.ValuationQuote
	err   error
}

func (s stubValuator) QuoteUSD(_ context.Context, _ string) (tax.ValuationQuote, error) {
	return s.quote, s.err
}

func TestAnrokDescriptorRegistrationAndValidation(t *testing.T) {
	desc, ok := taxproviders.GetDescriptor(string(billing.TaxProviderAnrok))
	require.True(t, ok)
	require.Equal(t, "anrok", desc.Kind)
	require.Equal(t, "Anrok", desc.DisplayName)
	require.Equal(t, []string{"live", "test"}, desc.Environments)

	reg := taxproviders.DefaultRegistry()
	_, ok = reg.Lookup(string(billing.TaxProviderAnrok))
	require.True(t, ok)

	// Valid without optional default_product_id.
	require.NoError(t, taxproviders.ValidateEntry(taxproviders.Entry{
		Key:         "anrok-main",
		Kind:        string(billing.TaxProviderAnrok),
		Environment: "live",
		SecretKeys:  []string{taxproviders.SecretAPIKey},
		Active:      true,
	}))

	// Valid with optional default_product_id.
	require.NoError(t, taxproviders.ValidateEntry(taxproviders.Entry{
		Key:         "anrok-main",
		Kind:        string(billing.TaxProviderAnrok),
		Environment: "test",
		Settings:    map[string]any{taxproviders.SettingDefaultProductID: "saas-default"},
		SecretKeys:  []string{taxproviders.SecretAPIKey},
		Active:      true,
	}))

	// Refuses unknown setting (e.g. endpoint_url belongs to http driver, not anrok).
	require.Error(t, taxproviders.ValidateEntry(taxproviders.Entry{
		Key:         "anrok-bad",
		Kind:        string(billing.TaxProviderAnrok),
		Environment: "test",
		Settings:    map[string]any{taxproviders.SettingEndpointURL: "https://example.com"},
		SecretKeys:  []string{taxproviders.SecretAPIKey},
	}))

	// Refuses missing api_key secret.
	require.Error(t, taxproviders.ValidateEntry(taxproviders.Entry{
		Key:         "anrok-nosecret",
		Kind:        string(billing.TaxProviderAnrok),
		Environment: "test",
	}))
}

func TestConfigProviderEndpointsAnrokAPIURLValidationAndFakes(t *testing.T) {
	ep := billing.ProviderEndpoints{AnrokAPIURL: "http://127.0.0.1:18080"}
	require.NoError(t, config.ValidateProviderEndpoints(ep))
	require.Equal(t, []string{"Deps.ProviderEndpoints.AnrokAPIURL"}, config.ProviderEndpointFakes(ep))

	// Hostname (non-IP literal) must be refused.
	badHost := billing.ProviderEndpoints{AnrokAPIURL: "http://localhost:18080"}
	require.ErrorIs(t, config.ValidateProviderEndpoints(badHost), config.ErrLoopbackEndpoint)

	// Non-loopback destination must be refused.
	badPublic := billing.ProviderEndpoints{AnrokAPIURL: "https://api.anrok.com"}
	require.ErrorIs(t, config.ValidateProviderEndpoints(badPublic), config.ErrLoopbackEndpoint)
}

func TestMerchantTaxRouterAnrokLoopbackOverrideLiveRefusedTestAllowed(t *testing.T) {
	const apiKey = "anrok_test_router_secret"
	var hitCount int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitCount++
		require.Equal(t, "Bearer "+apiKey, r.Header.Get("Authorization"))
		require.Equal(t, "/v1/seller/transactions/createEphemeral", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id": "eph_router_1",
			"taxAmountToCollect": 825,
			"lineItems": [{
				"id": "line-0",
				"taxAmountToCollect": 825,
				"preTaxAmount": "10000",
				"jurises": [{
					"name": "Texas",
					"taxes": [{
						"taxName": "Sales Tax",
						"taxType": "SALES_TAX",
						"taxableAmount": "10000",
						"taxAmount": "825",
						"taxRate": "0.0825"
					}]
				}]
			}]
		}`))
	}))
	defer srv.Close()

	midLive := billing.MerchantID(uuid.New())
	midEmptyEnv := billing.MerchantID(uuid.New())
	midTest := billing.MerchantID(uuid.New())

	// Note: zero Policy and AllowInsecureLoopback=false on RouterOptions verifies
	// that the router's loopback seam permits the configured loopback override
	// strictly for non-live providers without opening loopback globally.
	router := taxproviders.NewRouter(taxproviders.RouterOptions{
		Registry: taxproviders.DefaultRegistry(),
		Endpoints: map[string]string{
			string(billing.TaxProviderAnrok): srv.URL,
		},
		Config: func(_ context.Context, mid billing.MerchantID) (map[string]taxproviders.ProviderDoc, error) {
			switch mid {
			case midLive:
				return map[string]taxproviders.ProviderDoc{
					"anrok-live": {
						Key:         "anrok-live",
						Kind:        string(billing.TaxProviderAnrok),
						Environment: "live",
						Secrets:     map[string]string{taxproviders.SecretAPIKey: apiKey},
						Active:      true,
						Revision:    1,
					},
				}, nil
			case midEmptyEnv:
				return map[string]taxproviders.ProviderDoc{
					"anrok-default-env": {
						Key:      "anrok-default-env",
						Kind:     string(billing.TaxProviderAnrok),
						Secrets:  map[string]string{taxproviders.SecretAPIKey: apiKey},
						Active:   true,
						Revision: 1,
					},
				}, nil
			case midTest:
				return map[string]taxproviders.ProviderDoc{
					"anrok-test": {
						Key:         "anrok-test",
						Kind:        string(billing.TaxProviderAnrok),
						Environment: "test",
						Settings:    map[string]any{taxproviders.SettingDefaultProductID: "default-saas"},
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

	req := billing.TaxCalculationRequest{
		Currency: "USD",
		Address:  &billing.TaxAddress{Country: "US", State: "TX", PostalCode: "75202"},
		Behavior: billing.TaxBehaviorExclusive,
		Lines:    []billing.TaxCalculationLine{{Position: 0, Amount: "100.00", Quantity: 1}},
	}

	// 1. Live environment refuses loopback override.
	req.MerchantID = midLive
	_, err := router.Calculate(context.Background(), req)
	require.Error(t, err)
	require.Contains(t, err.Error(), "refusing loopback endpoint override for live")
	require.Equal(t, 0, hitCount)

	// 2. Empty environment defaults to live and also refuses loopback override.
	req.MerchantID = midEmptyEnv
	_, err = router.Calculate(context.Background(), req)
	require.Error(t, err)
	require.Contains(t, err.Error(), "refusing loopback endpoint override for live")
	require.Equal(t, 0, hitCount)

	// 3. Test environment routes cleanly to AnrokAPIURL loopback fake.
	req.MerchantID = midTest
	res, err := router.Calculate(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, 1, hitCount)
	require.Equal(t, "anrok-test", res.ProviderKey)
	require.Equal(t, catalog.Decimal("8.25"), res.TaxAmount)
}

func TestHTTPDriverRefusesEndpointOverrideAndRouterPreservesSiblingSSRFIsolation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"taxAmountToCollect":0,"lineItems":[]}`))
	}))
	defer srv.Close()

	// HTTPDriver.New must explicitly refuse non-empty EndpointOverride.
	_, err := (taxproviders.HTTPDriver{}).New(taxproviders.Credentials{
		Key:              "http-override",
		Kind:             string(billing.TaxProviderHTTP),
		Environment:      "test",
		Settings:         map[string]any{taxproviders.SettingEndpointURL: "https://tax.example.com"},
		Secrets:          map[string]string{taxproviders.SecretAPIKey: "sk_test"},
		EndpointOverride: srv.URL,
	})
	require.Error(t, err)
	require.ErrorContains(t, err, "endpoint overrides are not supported")

	// Configuring AnrokAPIURL on MerchantTaxRouter must NOT relax SSRF protection
	// for a sibling "http" provider (nor allow non-test/sandbox environments).
	midHTTP := billing.MerchantID(uuid.New())
	midStagingAnrok := billing.MerchantID(uuid.New())
	router := taxproviders.NewRouter(taxproviders.RouterOptions{
		Registry: taxproviders.DefaultRegistry(),
		Endpoints: map[string]string{
			string(billing.TaxProviderAnrok): srv.URL,
		},
		Config: func(_ context.Context, mid billing.MerchantID) (map[string]taxproviders.ProviderDoc, error) {
			switch mid {
			case midHTTP:
				return map[string]taxproviders.ProviderDoc{
					"sibling-http": {
						Key:         "sibling-http",
						Kind:        string(billing.TaxProviderHTTP),
						Environment: "test",
						Settings:    map[string]any{taxproviders.SettingEndpointURL: srv.URL},
						Secrets:     map[string]string{taxproviders.SecretAPIKey: "sk_test"},
						Active:      true,
						Revision:    1,
					},
				}, nil
			case midStagingAnrok:
				return map[string]taxproviders.ProviderDoc{
					"anrok-staging": {
						Key:         "anrok-staging",
						Kind:        string(billing.TaxProviderAnrok),
						Environment: "staging",
						Secrets:     map[string]string{taxproviders.SecretAPIKey: "ak_staging"},
						Active:      true,
						Revision:    1,
					},
				}, nil
			default:
				return nil, nil
			}
		},
	})

	_, err = router.Calculate(context.Background(), billing.TaxCalculationRequest{
		MerchantID: midHTTP,
		Currency:   "USD",
		Lines:      []billing.TaxCalculationLine{{Position: 0, Amount: "10.00", Quantity: 1}},
	})
	require.Error(t, err, "sibling http provider must stay blocked from loopback when only AnrokAPIURL is set")

	_, err = router.Calculate(context.Background(), billing.TaxCalculationRequest{
		MerchantID: midStagingAnrok,
		Currency:   "USD",
		Lines:      []billing.TaxCalculationLine{{Position: 0, Amount: "10.00", Quantity: 1}},
	})
	require.Error(t, err)
	require.ErrorContains(t, err, "only test or sandbox")
}

func TestEndToEndMerchantTaxRouterAndEngineSolanaSOLAndUSDC(t *testing.T) {
	const apiKey = "anrok_test_solana_e2e"
	var lastReq map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "Bearer "+apiKey, r.Header.Get("Authorization"))
		require.NoError(t, json.NewDecoder(r.Body).Decode(&lastReq))
		w.Header().Set("Content-Type", "application/json")

		lineItems := lastReq["lineItems"].([]any)
		l0 := lineItems[0].(map[string]any)
		amt := int64(l0["amount"].(float64))
		incl := l0["isTaxIncludedInAmount"].(bool)

		if incl {
			// 20% inclusive VAT on $120.00 -> $20.00 VAT, $100.00 pre-tax.
			_, _ = w.Write([]byte(`{
				"id": "eph_sol_incl",
				"taxAmountToCollect": 2000,
				"lineItems": [{
					"id": "line-0",
					"taxAmountToCollect": 2000,
					"preTaxAmount": "10000",
					"jurises": [{
						"name": "United Kingdom",
						"taxes": [{
							"taxName": "VAT",
							"taxType": "VAT",
							"taxableAmount": "10000",
							"taxAmount": "2000",
							"taxRate": "0.20"
						}]
					}]
				}]
			}`))
			return
		}
		// 10% exclusive US sales tax.
		taxMinor := amt / 10
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":                 "eph_sol_excl",
			"taxAmountToCollect": taxMinor,
			"lineItems": []map[string]any{{
				"id":                 "line-0",
				"taxAmountToCollect": taxMinor,
				"preTaxAmount":       amt,
				"jurises": []map[string]any{{
					"name": "California",
					"taxes": []map[string]any{{
						"taxName":       "Sales Tax",
						"taxType":       "SALES_TAX",
						"taxableAmount": amt,
						"taxAmount":     taxMinor,
						"taxRate":       "0.10",
					}},
				}},
			}},
		})
	}))
	defer srv.Close()

	mid := uuid.New()
	cid := uuid.New()
	router := taxproviders.NewRouter(taxproviders.RouterOptions{
		Registry: taxproviders.DefaultRegistry(),
		Endpoints: map[string]string{
			string(billing.TaxProviderAnrok): srv.URL,
		},
		Config: func(_ context.Context, m billing.MerchantID) (map[string]taxproviders.ProviderDoc, error) {
			if m != billing.MerchantID(mid) {
				return nil, nil
			}
			return map[string]taxproviders.ProviderDoc{
				"anrok-sol": {
					Key:         "anrok-sol",
					Kind:        string(billing.TaxProviderAnrok),
					Environment: "test",
					Settings:    map[string]any{taxproviders.SettingDefaultProductID: "crypto-saas"},
					Secrets:     map[string]string{taxproviders.SecretAPIKey: apiKey},
					Active:      true,
					Revision:    1,
				},
			}, nil
		},
	})

	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	settings := billing.TaxSettings{
		Mode:            billing.TaxModeExternal,
		DefaultBehavior: billing.TaxBehaviorExclusive,
		FallbackOnError: billing.TaxFallbackFailClosed,
	}

	// 1. Solana SOL -> USD valuation ($150.00/SOL) for 1.0 SOL (1_000_000_000 lamports):
	//    Anrok calculates 10% US sales tax = $15.00 USD -> converts back to 0.1 SOL (100_000_000 lamports).
	solCalc, err := tax.Calculate(context.Background(), nil, nil, settings, router, tax.Input{
		MerchantID:   mid,
		CustomerID:   cid,
		Currency:     "SOL",
		CalculatedAt: now,
		Valuator: stubValuator{quote: tax.ValuationQuote{
			Symbol: "SOL",
			USD:    150.0,
			Source: "pyth_stub",
			FeedID: "sol-usd-feed",
		}},
		Address: &billing.TaxAddress{Country: "US", State: "CA", PostalCode: "94104"},
		Lines: []tax.LineInput{
			{Position: 0, ProductID: uuid.New(), ProductKey: "pro-sol", Description: "Pro SOL", Quantity: 1, TaxableAmount: 1_000_000_000},
		},
	})
	require.NoError(t, err)
	require.Equal(t, "USD", lastReq["currencyCode"])
	require.NotNil(t, solCalc.ProviderKey)
	require.Equal(t, "anrok-sol", *solCalc.ProviderKey)
	require.NotNil(t, solCalc.Valuation)
	require.Equal(t, catalog.Currency("SOL"), solCalc.Valuation.SourceCurrency)
	require.Equal(t, catalog.Currency("USD"), solCalc.Valuation.TargetCurrency)
	require.Equal(t, catalog.Decimal("150"), solCalc.Valuation.Rate)
	require.Equal(t, int64(100_000_000), solCalc.TaxAmount, "0.1 SOL in lamports")
	require.Equal(t, int64(0), solCalc.TaxInclusiveAmount)
	require.Len(t, solCalc.Lines, 1)
	require.Equal(t, int64(1_000_000_000), solCalc.Lines[0].TaxableAmount)
	require.Equal(t, int64(100_000_000), solCalc.Lines[0].TaxAmount)

	// 2. Solana USDC exclusive flow (1:1 stablecoin peg): 100.00 USDC (100_000_000 micro-USDC) -> 10.00 USDC tax.
	usdcExcl, err := tax.Calculate(context.Background(), nil, nil, settings, router, tax.Input{
		MerchantID:   mid,
		CustomerID:   cid,
		Currency:     "USDC",
		CalculatedAt: now,
		Address:      &billing.TaxAddress{Country: "US", State: "CA", PostalCode: "94104"},
		Lines: []tax.LineInput{
			{Position: 0, ProductID: uuid.New(), ProductKey: "pro-usdc", Description: "Pro USDC", Quantity: 1, TaxableAmount: 100_000_000},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, usdcExcl.Valuation)
	require.Equal(t, "stablecoin_peg", usdcExcl.Valuation.Source)
	require.Equal(t, int64(10_000_000), usdcExcl.TaxAmount, "10.00 USDC in micro-units")
	require.Equal(t, int64(0), usdcExcl.TaxInclusiveAmount)

	// 3. Solana USDC inclusive fixed-pull recurring renewal (RequireInclusiveOnly=true):
	//    120.00 USDC inclusive -> 20.00 USDC inclusive UK VAT, 0 exclusive tax.
	usdcIncl, err := tax.Calculate(context.Background(), nil, nil, settings, router, tax.Input{
		MerchantID:           mid,
		CustomerID:           cid,
		Currency:             "USDC",
		CalculatedAt:         now,
		BehaviorOverride:     billing.TaxBehaviorInclusive,
		RequireInclusiveOnly: true,
		Address:              &billing.TaxAddress{Country: "GB", City: "London", PostalCode: "SW1A 1AA"},
		Lines: []tax.LineInput{
			{Position: 0, ProductID: uuid.New(), ProductKey: "pro-usdc", Description: "Pro USDC Renewal", Quantity: 1, TaxableAmount: 120_000_000},
		},
	})
	require.NoError(t, err)
	require.Equal(t, int64(0), usdcIncl.TaxAmount)
	require.Equal(t, int64(20_000_000), usdcIncl.TaxInclusiveAmount, "20.00 USDC inclusive VAT")
	require.Len(t, usdcIncl.Lines, 1)
	require.True(t, usdcIncl.Lines[0].Inclusive)
	require.Equal(t, billing.TaxTypeVAT, usdcIncl.Lines[0].TaxType)
	require.Equal(t, 200000, usdcIncl.Lines[0].RatePPM)
}
