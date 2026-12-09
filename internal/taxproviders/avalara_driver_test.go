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
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/taxproviders"
)

func TestAvalaraDescriptorValidation(t *testing.T) {
	desc, ok := taxproviders.GetDescriptor(string(billing.TaxProviderAvalara))
	require.True(t, ok)
	require.Equal(t, "avalara", desc.Kind)
	require.Equal(t, "Avalara AvaTax", desc.DisplayName)
	require.Equal(t, []string{"live", "sandbox"}, desc.Environments)

	valid := taxproviders.Entry{
		Key:         "avalara-prod",
		Kind:        string(billing.TaxProviderAvalara),
		Environment: "live",
		Settings: map[string]any{
			taxproviders.SettingCompanyCode: "DEFAULT",
			taxproviders.SettingOriginAddress: map[string]any{
				"country":     "US",
				"state":       "WA",
				"postal_code": "98101",
				"city":        "Seattle",
				"line1":       "255 S King St",
			},
		},
		SecretKeys: []string{taxproviders.SecretAccountID, taxproviders.SecretLicenseKey},
		Active:     true,
	}
	require.NoError(t, taxproviders.ValidateEntry(valid))

	// Refuses unsupported environment ("test").
	badEnv := valid
	badEnv.Environment = "test"
	require.Error(t, taxproviders.ValidateEntry(badEnv))

	// Refuses missing company_code.
	noCode := valid
	noCode.Settings = map[string]any{}
	require.Error(t, taxproviders.ValidateEntry(noCode))

	// Refuses missing license_key.
	noLic := valid
	noLic.SecretKeys = []string{taxproviders.SecretAccountID}
	require.Error(t, taxproviders.ValidateEntry(noLic))

	// Refuses invalid origin_address country and unknown field.
	badOriginCountry := valid
	badOriginCountry.Settings = map[string]any{
		taxproviders.SettingCompanyCode:   "DEFAULT",
		taxproviders.SettingOriginAddress: map[string]any{"country": "USA"},
	}
	require.Error(t, taxproviders.ValidateEntry(badOriginCountry))

	badOriginField := valid
	badOriginField.Settings = map[string]any{
		taxproviders.SettingCompanyCode:   "DEFAULT",
		taxproviders.SettingOriginAddress: map[string]any{"country": "US", "bogus": "x"},
	}
	require.Error(t, taxproviders.ValidateEntry(badOriginField))

	// Unknown nil key in origin_address must also be refused.
	badOriginNilField := valid
	badOriginNilField.Settings = map[string]any{
		taxproviders.SettingCompanyCode:   "DEFAULT",
		taxproviders.SettingOriginAddress: map[string]any{"country": "US", "bogus": nil},
	}
	require.Error(t, taxproviders.ValidateEntry(badOriginNilField))

	// Path traversal company_code must be refused.
	for _, badCode := range []string{".", ".."} {
		badCompany := valid
		badCompany.Settings = map[string]any{taxproviders.SettingCompanyCode: badCode}
		require.Error(t, taxproviders.ValidateEntry(badCompany), badCode)
	}

	// Control characters and oversized fields in origin_address must be refused.
	badOriginCtrl := valid
	badOriginCtrl.Settings = map[string]any{
		taxproviders.SettingCompanyCode:   "DEFAULT",
		taxproviders.SettingOriginAddress: map[string]any{"country": "US", "line1": "123 Main\x00St"},
	}
	require.Error(t, taxproviders.ValidateEntry(badOriginCtrl))

	badOriginLongState := valid
	badOriginLongState.Settings = map[string]any{
		taxproviders.SettingCompanyCode:   "DEFAULT",
		taxproviders.SettingOriginAddress: map[string]any{"country": "US", "state": "123456789012345678901234567890123"},
	}
	require.Error(t, taxproviders.ValidateEntry(badOriginLongState))
}

func TestProviderEndpointsAvalaraLoopbackValidation(t *testing.T) {
	ep := billing.ProviderEndpoints{AvalaraAPIURL: "http://127.0.0.1:18080"}
	require.NoError(t, config.ValidateProviderEndpoints(ep))
	require.Equal(t, []string{"Deps.ProviderEndpoints.AvalaraAPIURL"}, config.ProviderEndpointFakes(ep))

	// Non-loopback and hostname destinations must be refused.
	badHost := billing.ProviderEndpoints{AvalaraAPIURL: "http://localhost:18080"}
	require.ErrorIs(t, config.ValidateProviderEndpoints(badHost), config.ErrLoopbackEndpoint)

	badPublic := billing.ProviderEndpoints{AvalaraAPIURL: "https://sandbox-rest.avatax.com"}
	require.ErrorIs(t, config.ValidateProviderEndpoints(badPublic), config.ErrLoopbackEndpoint)
}

func TestAvalaraLoopbackEndpointOverrideLiveVsSandboxAndSolanaFlow(t *testing.T) {
	var lastCurrency string
	var lastAmount json.Number
	var committedCode string
	var reversedPath string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v2/transactions/create":
			var body map[string]any
			dec := json.NewDecoder(r.Body)
			dec.UseNumber()
			require.NoError(t, dec.Decode(&body))
			lastCurrency, _ = body["currencyCode"].(string)
			lines := body["lines"].([]any)
			lastAmount = lines[0].(map[string]any)["amount"].(json.Number)
			// 10% US sales tax on the USD amount.
			switch lastAmount.String() {
			case "150":
				_, _ = w.Write([]byte(`{
					"id": 1001,
					"code": "SO-SOL-1",
					"totalTax": 15.00,
					"lines": [{
						"lineNumber": "0",
						"taxIncluded": false,
						"details": [{
							"id": 2001,
							"country": "US",
							"region": "CA",
							"jurisName": "CALIFORNIA",
							"taxName": "CA SALES TAX",
							"taxType": "Sales",
							"rate": 0.10,
							"tax": 15.00,
							"taxableAmount": 150.00
						}]
					}]
				}`))
			default:
				_, _ = w.Write([]byte(`{
					"id": 1002,
					"code": "SO-USDC-1",
					"totalTax": 5.00,
					"lines": [{
						"lineNumber": "0",
						"taxIncluded": false,
						"details": [{
							"id": 2002,
							"country": "US",
							"region": "CA",
							"jurisName": "CALIFORNIA",
							"taxName": "CA SALES TAX",
							"taxType": "Sales",
							"rate": 0.10,
							"tax": 5.00,
							"taxableAmount": 50.00
						}]
					}]
				}`))
			}
		case "/api/v2/transactions/createoradjust":
			var body map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			model := body["createTransactionModel"].(map[string]any)
			committedCode, _ = model["code"].(string)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 3001, "code": committedCode})
		default:
			reversedPath = r.URL.Path
			_, _ = w.Write([]byte(`{"id": 3002, "code": "rev_ok"}`))
		}
	}))
	defer srv.Close()

	midLive := billing.MerchantID(uuid.New())
	midSandbox := billing.MerchantID(uuid.New())
	archived := false

	router := taxproviders.NewRouter(taxproviders.RouterOptions{
		Registry: taxproviders.DefaultRegistry(),
		Endpoints: map[string]string{
			string(billing.TaxProviderAvalara): srv.URL,
		},
		Config: func(_ context.Context, id billing.MerchantID) (map[string]taxproviders.ProviderDoc, error) {
			if id == midLive {
				return map[string]taxproviders.ProviderDoc{
					"avalara-live": {
						Key:         "avalara-live",
						Kind:        string(billing.TaxProviderAvalara),
						Environment: "live",
						Settings:    map[string]any{taxproviders.SettingCompanyCode: "LIVE-CO"},
						Secrets: map[string]string{
							taxproviders.SecretAccountID:  "acct_live",
							taxproviders.SecretLicenseKey: "lic_live",
						},
						Active:   true,
						Revision: 1,
					},
				}, nil
			}
			if id == midSandbox {
				return map[string]taxproviders.ProviderDoc{
					"avalara-sbx": {
						Key:         "avalara-sbx",
						Kind:        string(billing.TaxProviderAvalara),
						Environment: "sandbox",
						Settings:    map[string]any{taxproviders.SettingCompanyCode: "SBX-CO"},
						Secrets: map[string]string{
							taxproviders.SecretAccountID:  "acct_sbx",
							taxproviders.SecretLicenseKey: "lic_sbx",
						},
						Active:   !archived,
						Archived: archived,
						Revision: 1,
					},
				}, nil
			}
			return nil, nil
		},
	})

	// 1. Live Avalara must refuse loopback EndpointOverride.
	_, err := router.Calculate(context.Background(), billing.TaxCalculationRequest{
		MerchantID: midLive,
		Currency:   "USD",
		Lines:      []billing.TaxCalculationLine{{Position: 0, Description: "Plan", Quantity: 1, Amount: "10"}},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "refusing loopback endpoint override for live")

	// 2. End-to-end tax.Calculate with Solana SOL -> USD valuation ($150/SOL) through MerchantTaxRouter -> Avalara.
	settings := billing.TaxSettings{
		Mode:            billing.TaxModeExternal,
		DefaultBehavior: billing.TaxBehaviorExclusive,
		FallbackOnError: billing.TaxFallbackFailClosed,
	}
	valuator := tax.PythValuator{
		Source: "test_pyth",
		FallbackUSD: func(_ context.Context, symbol string) (float64, error) {
			require.Equal(t, "SOL", symbol)
			return 150.0, nil
		},
	}
	solCalc, err := tax.Calculate(context.Background(), nil, nil, settings, router, tax.Input{
		MerchantID:   midSandbox.UUID(),
		CustomerID:   uuid.New(),
		Currency:     "SOL",
		CalculatedAt: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC),
		Valuator:     valuator,
		Address:      &billing.TaxAddress{Country: "US", State: "CA", PostalCode: "94105"},
		Lines: []tax.LineInput{
			{
				Position:      0,
				ProductID:     uuid.New(),
				ProductKey:    "sol-pass",
				Description:   "1 SOL Pass",
				Quantity:      1,
				TaxableAmount: 1_000_000_000, // 1 SOL in lamports
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t, "USD", lastCurrency)
	require.Equal(t, json.Number("150"), lastAmount)
	require.NotNil(t, solCalc.ProviderKey)
	require.Equal(t, "avalara-sbx", *solCalc.ProviderKey)
	require.NotNil(t, solCalc.Valuation)
	require.Equal(t, "SOL", string(solCalc.Valuation.SourceCurrency))
	require.Equal(t, "USD", string(solCalc.Valuation.TargetCurrency))
	// 10% of 1 SOL = 0.1 SOL = 100,000,000 lamports.
	require.Equal(t, int64(100_000_000), solCalc.TaxAmount)
	require.Len(t, solCalc.Lines, 1)
	require.Equal(t, int64(100_000_000), solCalc.Lines[0].TaxAmount)

	// 3. End-to-end tax.Calculate with Solana USDC (1:1 stablecoin peg) -> $50 -> $5 tax = 5,000,000 micro-USDC.
	usdcCalc, err := tax.Calculate(context.Background(), nil, nil, settings, router, tax.Input{
		MerchantID:   midSandbox.UUID(),
		CustomerID:   uuid.New(),
		Currency:     "USDC",
		CalculatedAt: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC),
		Address:      &billing.TaxAddress{Country: "US", State: "CA", PostalCode: "94105"},
		Lines: []tax.LineInput{
			{
				Position:      0,
				ProductID:     uuid.New(),
				ProductKey:    "usdc-pass",
				Description:   "50 USDC Pass",
				Quantity:      1,
				TaxableAmount: 50_000_000, // 50 USDC (6 decimals)
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t, "USD", lastCurrency)
	require.Equal(t, json.Number("50"), lastAmount)
	require.Equal(t, int64(5_000_000), usdcCalc.TaxAmount)
	require.NotNil(t, usdcCalc.Valuation)
	require.Equal(t, "stablecoin_peg", usdcCalc.Valuation.Source)

	// 4. Commit and Reverse still route via ProviderKey even after archiving the key.
	archived = true
	invID := billing.InvoiceID(uuid.New())
	commitRes, err := router.Commit(context.Background(), billing.TaxCommitRequest{
		MerchantID:  midSandbox,
		InvoiceID:   invID,
		ProviderKey: "avalara-sbx",
		Currency:    "USD",
		CommittedAt: time.Date(2026, 12, 6, 12, 5, 0, 0, time.UTC),
		Lines: []billing.TaxCommitLine{
			{Position: 0, Description: "50 USDC Pass", Quantity: 1, TaxableAmount: "50"},
		},
	})
	require.NoError(t, err)
	require.Equal(t, "inv_"+invID.String(), commitRes.TransactionID)
	require.Equal(t, "inv_"+invID.String(), committedCode)

	revRes, err := router.Reverse(context.Background(), billing.TaxReversalRequest{
		MerchantID:            midSandbox,
		InvoiceID:             invID,
		ProviderKey:           "avalara-sbx",
		ExternalTransactionID: commitRes.TransactionID,
		IsVoid:                true,
		IsFull:                true,
		Reference:             "void:1",
	})
	require.NoError(t, err)
	require.NotEmpty(t, revRes.ReversalID)
	require.Equal(t, "/api/v2/companies/SBX-CO/transactions/inv_"+invID.String()+"/void", reversedPath)
}
