//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/stripemock"
)

type mockExternalTaxCalculator struct {
	mu           sync.Mutex
	failCalc     atomic.Bool
	calcCalls    atomic.Int32
	commitCalls  atomic.Int32
	reverseCalls atomic.Int32
	lastCommit   billing.TaxCommitRequest
	reversals    []billing.TaxReversalRequest
	ratePPM      int
	onCalc       func(ctx context.Context, req billing.TaxCalculationRequest) error
}

func (m *mockExternalTaxCalculator) Calculate(ctx context.Context, req billing.TaxCalculationRequest) (billing.TaxCalculationResult, error) {
	m.calcCalls.Add(1)
	if m.onCalc != nil {
		if err := m.onCalc(ctx, req); err != nil {
			return billing.TaxCalculationResult{}, err
		}
	}
	if m.failCalc.Load() {
		return billing.TaxCalculationResult{}, errors.New("tax provider unreachable")
	}
	rate := m.ratePPM
	if rate == 0 {
		rate = 100_000 // 10%
	}
	lines := make([]billing.TaxCalculatedLine, 0, len(req.Lines))
	var totalTax string = "0"
	for _, l := range req.Lines {
		if req.TaxExempt == billing.TaxExemptExempt || req.TaxExempt == billing.TaxExemptReverse {
			pos := l.Position
			reason := billing.TaxabilityExempt
			if req.TaxExempt == billing.TaxExemptReverse {
				reason = billing.TaxabilityReverseCharge
			}
			lines = append(lines, billing.TaxCalculatedLine{
				LinePosition:     &pos,
				DisplayName:      "External Sales Tax",
				Jurisdiction:     "US-NY",
				TaxType:          billing.TaxTypeSalesTax,
				RatePPM:          0,
				Inclusive:        false,
				TaxableAmount:    l.Amount,
				TaxAmount:        "0",
				TaxabilityReason: reason,
				ProviderRef:      "ext_line_" + l.PriceID.String(),
			})
			continue
		}
		// Simple 10% calculation in USD major decimals for test verification.
		var taxAmt catalog.Decimal
		switch string(l.Amount) {
		case "100":
			taxAmt = "10"
		case "80":
			taxAmt = "8"
		case "50":
			taxAmt = "5"
		default:
			taxAmt = "1"
		}
		totalTax = string(taxAmt)
		pos := l.Position
		lines = append(lines, billing.TaxCalculatedLine{
			LinePosition:     &pos,
			DisplayName:      "External Sales Tax",
			Jurisdiction:     "US-NY",
			TaxType:          billing.TaxTypeSalesTax,
			RatePPM:          rate,
			Inclusive:        false,
			TaxableAmount:    l.Amount,
			TaxAmount:        taxAmt,
			TaxabilityReason: billing.TaxabilityStandard,
			ProviderRef:      "ext_line_" + l.PriceID.String(),
		})
	}
	return billing.TaxCalculationResult{
		CalculationID:      "ext_calc_" + uuid.NewString()[:8],
		TaxAmount:          catalog.Decimal(totalTax),
		TaxInclusiveAmount: "0",
		Lines:              lines,
	}, nil
}

func (m *mockExternalTaxCalculator) Commit(_ context.Context, req billing.TaxCommitRequest) (billing.TaxCommitResult, error) {
	m.commitCalls.Add(1)
	m.mu.Lock()
	m.lastCommit = req
	m.mu.Unlock()
	return billing.TaxCommitResult{TransactionID: "ext_txn_" + req.InvoiceID.String()}, nil
}

func (m *mockExternalTaxCalculator) Reverse(_ context.Context, req billing.TaxReversalRequest) (billing.TaxReversalResult, error) {
	m.reverseCalls.Add(1)
	m.mu.Lock()
	m.reversals = append(m.reversals, req)
	m.mu.Unlock()
	return billing.TaxReversalResult{ReversalID: "ext_rev_" + uuid.NewString()[:8]}, nil
}

func TestTax(t *testing.T) {
	t.Run("OR-J08-S130/zero-overhead-default-mode-none", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		_, price := publicSale(t, a, "tax-none-item", amount("40 USD"), nil)

		// Preview with default mode=none requires no address and returns 0 tax + empty [].
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions/preview", a.aliceToken, billing.PreviewMyCheckoutSessionParams{
			Lines: []billing.LineParams{{PriceID: price.ID}},
		}, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Contains(t, string(raw), `"tax_lines":[]`)
		var prev billing.Preview
		require.NoError(t, json.Unmarshal(raw, &prev))
		require.Equal(t, decUSD(40_000_000), prev.Subtotal)
		require.Equal(t, decUSD(0), prev.TaxAmount)
		require.Equal(t, decUSD(0), prev.TaxInclusiveAmount)
		require.Equal(t, decUSD(40_000_000), prev.Total)
		require.NotNil(t, prev.TaxLines)
		require.Empty(t, prev.TaxLines)

		// Complete checkout without any tax address.
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: price.ID}},
			ExpectedTotal: ptr(decUSD(40_000_000)),
			Payment:       ptr(newCard(p)),
		}, map[string]string{"Idempotency-Key": "tax-none-checkout"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		sess := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, sess.Status)
		require.Equal(t, decUSD(0), sess.TaxAmount)
		require.Equal(t, decUSD(0), sess.TaxInclusiveAmount)
		require.NotNil(t, sess.TaxLines)
		require.Empty(t, sess.TaxLines)
		require.NotNil(t, sess.InvoiceID)

		inv, err := a.alphaRemote.Invoices().Get(t.Context(), *sess.InvoiceID)
		require.NoError(t, err)
		require.Equal(t, decUSD(0), inv.TaxAmount)
		require.Equal(t, decUSD(0), inv.TaxInclusiveAmount)
		require.Equal(t, billing.TaxExemptNone, inv.TaxExempt)
		require.NotNil(t, inv.TaxLines)
		require.Empty(t, inv.TaxLines)
	})

	t.Run("OR-J08-S131/manual-tax-rate-crud-specificity-draft-address-and-exemptions", func(t *testing.T) {
		a, p := newPaymentWorld(t, func(w *world) {
			w.cfg.Merchants[0].Tax = &billing.TaxSettings{
				Mode:           billing.TaxModeManual,
				RequireAddress: true,
			}
		})
		_, price := publicSale(t, a, "tax-manual-item", amount("100 USD"), nil)
		aliceID, err := billing.ParseCustomerID(a.alice.ID)
		require.NoError(t, err)

		// Create country-wide (5%), state NY (8%), and postal prefix 100 (8.875%) rates.
		usRate, err := a.alphaRemote.TaxRates().Create(t.Context(), billing.CreateTaxRateParams{
			DisplayName:  "US Base Tax",
			Jurisdiction: ptr("US"),
			Country:      "us",
			TaxType:      billing.TaxTypeSalesTax,
			RatePPM:      50_000,
		})
		require.NoError(t, err)
		require.Equal(t, "US", usRate.Country)
		require.Equal(t, 50_000, usRate.RatePPM)
		require.True(t, usRate.Active)

		nyRate, err := a.alphaRemote.TaxRates().Create(t.Context(), billing.CreateTaxRateParams{
			DisplayName:  "NY State Sales Tax",
			Jurisdiction: ptr("US-NY"),
			Country:      "US",
			State:        ptr("ny"),
			TaxType:      billing.TaxTypeSalesTax,
			RatePPM:      80_000,
		})
		require.NoError(t, err)
		require.Equal(t, ptr("NY"), nyRate.State)

		nycRate, err := a.alphaRemote.TaxRates().Create(t.Context(), billing.CreateTaxRateParams{
			DisplayName:      "NYC Sales Tax",
			Jurisdiction:     ptr("US-NY-NYC"),
			Country:          "US",
			State:            ptr("NY"),
			PostalCodePrefix: ptr("100"),
			TaxType:          billing.TaxTypeSalesTax,
			RatePPM:          88_750,
		})
		require.NoError(t, err)
		require.Equal(t, ptr("100"), nycRate.PostalCodePrefix)

		// Duplicate active scope must fail with 409 tax_rate_conflict.
		_, err = a.alphaRemote.TaxRates().Create(t.Context(), billing.CreateTaxRateParams{
			DisplayName:      "Duplicate NYC",
			Country:          "US",
			State:            ptr("NY"),
			PostalCodePrefix: ptr("100"),
			TaxType:          billing.TaxTypeSalesTax,
			RatePPM:          90_000,
		})
		require.Error(t, err)
		code, ok := billing.ErrorCodeFrom(err)
		require.True(t, ok)
		require.Equal(t, billing.CodeTaxRateConflict, code)

		// Get, List, and Update display_name.
		got, err := a.alphaRemote.TaxRates().Get(t.Context(), nycRate.ID)
		require.NoError(t, err)
		require.Equal(t, nycRate.ID, got.ID)

		var listed []billing.TaxRate
		for r, err := range a.alphaRemote.TaxRates().List(t.Context(), billing.TaxRateListParams{Country: "US", Active: ptr(true)}) {
			require.NoError(t, err)
			listed = append(listed, r)
		}
		require.Len(t, listed, 3)

		renamed, err := a.alphaRemote.TaxRates().Update(t.Context(), nycRate.ID, billing.UpdateTaxRateParams{
			DisplayName: ptr("New York City Sales Tax"),
		})
		require.NoError(t, err)
		require.Equal(t, "New York City Sales Tax", renamed.DisplayName)

		// RequireAddress=true refuses preview without an address.
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions/preview", a.aliceToken, billing.PreviewMyCheckoutSessionParams{
			Lines: []billing.LineParams{{PriceID: price.ID}},
		}, nil)
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), string(billing.CodeTaxAddressRequired))

		// Specificity resolution: NYC postal 10001 -> 8.875% ($8.88), Albany 12207 -> 8% ($8), Beverly Hills 90210 -> 5% ($5).
		for _, tc := range []struct {
			name     string
			addr     billing.TaxAddress
			wantTax  catalog.Decimal
			wantRate int
		}{
			{"postal-prefix", billing.TaxAddress{Country: "US", State: "NY", PostalCode: "10001"}, decUSD(8_880_000), 88_750},
			{"state", billing.TaxAddress{Country: "US", State: "NY", PostalCode: "12207"}, decUSD(8_000_000), 80_000},
			{"country", billing.TaxAddress{Country: "US", State: "CA", PostalCode: "90210"}, decUSD(5_000_000), 50_000},
		} {
			status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/preview", a.aliceToken, billing.PreviewMyCheckoutSessionParams{
				Lines:      []billing.LineParams{{PriceID: price.ID}},
				TaxAddress: &tc.addr,
			}, nil)
			require.Equal(t, http.StatusOK, status, "%s: %s", tc.name, string(raw))
			var prev billing.Preview
			require.NoError(t, json.Unmarshal(raw, &prev))
			require.Equal(t, tc.wantTax, prev.TaxAmount, tc.name)
			require.Len(t, prev.TaxLines, 1, tc.name)
			require.Equal(t, tc.wantRate, prev.TaxLines[0].RatePPM, tc.name)
		}

		// Give customer a default address first so draft view can render, then override via draft tax-address endpoint!
		_, err = a.alphaRemote.Customers().Update(t.Context(), aliceID, billing.UpdateCustomerParams{
			TaxAddress: catalog.Value(billing.TaxAddress{Country: "US", State: "CA", PostalCode: "90210"}),
		})
		require.NoError(t, err)

		status, raw = a.request(t, http.MethodPut, "/v1/me/checkout-sessions/draft/lines/"+price.ID.String(), a.aliceToken, billing.SetDraftLineParams{}, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		draft := readCheckout(t, raw)
		require.Equal(t, decUSD(5_000_000), draft.TaxAmount)

		status, raw = a.request(t, http.MethodPut, "/v1/me/checkout-sessions/draft/tax-address", a.aliceToken, billing.TaxAddress{
			Country: "US", State: "NY", PostalCode: "10001",
		}, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		draft = readCheckout(t, raw)
		require.Equal(t, decUSD(8_880_000), draft.TaxAmount)
		require.Equal(t, decUSD(108_880_000), draft.Total)

		status, raw = a.request(t, http.MethodDelete, "/v1/me/checkout-sessions/draft/tax-address", a.aliceToken, nil, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		draft = readCheckout(t, raw)
		require.Equal(t, decUSD(5_000_000), draft.TaxAmount)

		// Customer tax_exempt = "exempt" produces 0 tax with taxability_reason = "exempt".
		_, err = a.alphaRemote.Customers().Update(t.Context(), aliceID, billing.UpdateCustomerParams{
			TaxExempt: ptr(billing.TaxExemptExempt),
			TaxID:     catalog.Value(billing.TaxID{Type: "us_ein", Value: "12-3456789"}),
		})
		require.NoError(t, err)
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/preview", a.aliceToken, billing.PreviewMyCheckoutSessionParams{
			Lines:      []billing.LineParams{{PriceID: price.ID}},
			TaxAddress: &billing.TaxAddress{Country: "US", State: "NY", PostalCode: "10001"},
		}, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var exemptPrev billing.Preview
		require.NoError(t, json.Unmarshal(raw, &exemptPrev))
		require.Equal(t, decUSD(0), exemptPrev.TaxAmount)
		require.Equal(t, decUSD(100_000_000), exemptPrev.Total)
		require.Len(t, exemptPrev.TaxLines, 1)
		require.Equal(t, billing.TaxabilityExempt, exemptPrev.TaxLines[0].TaxabilityReason)

		// Customer tax_exempt = "reverse" produces 0 tax with taxability_reason = "reverse_charge" and snapshots onto invoice.
		_, err = a.alphaRemote.Customers().Update(t.Context(), aliceID, billing.UpdateCustomerParams{
			TaxExempt: ptr(billing.TaxExemptReverse),
		})
		require.NoError(t, err)
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: price.ID}},
			TaxAddress:    &billing.TaxAddress{Country: "US", State: "NY", PostalCode: "10001"},
			ExpectedTotal: ptr(decUSD(100_000_000)),
			Payment:       ptr(newCard(p)),
		}, map[string]string{"Idempotency-Key": "tax-reverse-checkout"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		revSess := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, revSess.Status)
		require.NotNil(t, revSess.InvoiceID)

		revInv, err := a.alphaRemote.Invoices().Get(t.Context(), *revSess.InvoiceID)
		require.NoError(t, err)
		require.Equal(t, billing.TaxExemptReverse, revInv.TaxExempt)
		require.NotNil(t, revInv.CustomerTaxID)
		require.Equal(t, "us_ein", revInv.CustomerTaxID.Type)
		require.Equal(t, "12-3456789", revInv.CustomerTaxID.Value)
		require.Len(t, revInv.TaxLines, 1)
		require.Equal(t, billing.TaxabilityReverseCharge, revInv.TaxLines[0].TaxabilityReason)
	})

	t.Run("OR-J08-S132/exclusive-vs-inclusive-discount-before-tax-and-draft-invoice-finalization", func(t *testing.T) {
		a, p := newPaymentWorld(t, func(w *world) {
			w.cfg.Merchants[0].Tax = &billing.TaxSettings{Mode: billing.TaxModeManual}
		})
		_, usdPrice := publicSale(t, a, "tax-comp-usd", amount("100 USD"), nil)
		_, eurPrice := publicSale(t, a, "tax-comp-eur", amount("120 EUR"), nil)
		aliceID, err := billing.ParseCustomerID(a.alice.ID)
		require.NoError(t, err)

		// Exclusive 10% US sales tax + Inclusive 20% DE VAT.
		_, err = a.alphaRemote.TaxRates().Create(t.Context(), billing.CreateTaxRateParams{
			DisplayName: "US 10% Sales Tax", Country: "US", TaxType: billing.TaxTypeSalesTax, RatePPM: 100_000, Inclusive: false,
		})
		require.NoError(t, err)
		_, err = a.alphaRemote.TaxRates().Create(t.Context(), billing.CreateTaxRateParams{
			DisplayName: "DE 20% VAT", Country: "DE", TaxType: billing.TaxTypeVAT, RatePPM: 200_000, Inclusive: true,
		})
		require.NoError(t, err)

		// 20% discount promo code.
		disc, err := a.alphaRemote.Discounts().Create(t.Context(), billing.CreateDiscountParams{
			Name: "20% Off", Kind: billing.DiscountKindPercent, PercentBps: ptr(2000), Duration: billing.DiscountDurationOnce,
		})
		require.NoError(t, err)
		_, err = a.alphaRemote.Discounts().CreateCode(t.Context(), billing.CreateDiscountCodeParams{
			DiscountID: disc.ID, Code: "SAVE20TAX",
		})
		require.NoError(t, err)

		// Discount before tax: $100 - $20 discount = $80 taxable -> 10% exclusive tax = $8 -> total = $88.
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: usdPrice.ID}},
			DiscountCode:  "SAVE20TAX",
			TaxAddress:    &billing.TaxAddress{Country: "US"},
			ExpectedTotal: ptr(decUSD(88_000_000)),
			Payment:       ptr(newCard(p)),
		}, map[string]string{"Idempotency-Key": "tax-disc-before-tax"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		sess := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, sess.Status)
		require.Equal(t, decUSD(100_000_000), sess.Subtotal)
		require.Equal(t, decUSD(20_000_000), sess.DiscountAmount)
		require.Equal(t, decUSD(8_000_000), sess.TaxAmount)
		require.Equal(t, decUSD(0), sess.TaxInclusiveAmount)
		require.Equal(t, decUSD(88_000_000), sess.Total)
		require.EqualValues(t, 8_800, lastCharge(t, p, 1))
		require.NotNil(t, sess.InvoiceID)

		inv, err := a.alphaRemote.Invoices().Get(t.Context(), *sess.InvoiceID)
		require.NoError(t, err)
		require.Equal(t, decUSD(8_000_000), inv.TaxAmount)
		require.Equal(t, decUSD(88_000_000), inv.Total)
		require.Len(t, inv.TaxLines, 1)
		require.Equal(t, decUSD(80_000_000), inv.TaxLines[0].TaxableAmount)
		require.Equal(t, decUSD(8_000_000), inv.TaxLines[0].TaxAmount)

		// Immutable invoice_tax_lines rejects UPDATE and DELETE at the DB level.
		_, err = a.pool.Exec(t.Context(),
			"UPDATE "+pgx.Identifier{a.schema, "invoice_tax_lines"}.Sanitize()+" SET tax_amount = 0 WHERE merchant_id = $1 AND invoice_id = $2",
			a.alpha.MerchantID().UUID(), inv.ID.UUID())
		require.Error(t, err, "invoice_tax_lines must be immutable")

		// Inclusive 20% VAT on €120 -> tax_amount = €0, tax_inclusive_amount = €20, total = €120 (never double-counted).
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: eurPrice.ID}},
			TaxAddress:    &billing.TaxAddress{Country: "DE"},
			ExpectedTotal: ptr(catalog.Decimal("120")),
			Payment:       ptr(newCard(p)),
		}, map[string]string{"Idempotency-Key": "tax-inclusive-eur"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		eurSess := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, eurSess.Status)
		require.Equal(t, catalog.Decimal("120"), eurSess.Subtotal)
		require.Equal(t, catalog.Decimal("0"), eurSess.TaxAmount)
		require.Equal(t, catalog.Decimal("20"), eurSess.TaxInclusiveAmount)
		require.Equal(t, catalog.Decimal("120"), eurSess.Total)
		require.Len(t, eurSess.TaxLines, 1)
		require.True(t, eurSess.TaxLines[0].Inclusive)
		require.Equal(t, catalog.Decimal("20"), eurSess.TaxLines[0].TaxAmount)
		require.EqualValues(t, 12_000, lastCharge(t, p, 2))

		// Draft merchant invoice finalization freezes immutable invoice_tax_lines.
		draftInv, err := a.alphaRemote.Invoices().Create(t.Context(), billing.CreateInvoiceParams{
			CustomerID:   aliceID,
			Lines:        []billing.LineParams{{PriceID: usdPrice.ID}},
			AutoFinalize: ptr(false),
			TaxAddress:   &billing.TaxAddress{Country: "US"},
		}, openrails.WithIdempotencyKey("tax-draft-inv"))
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceDraft, draftInv.Status)
		require.Equal(t, decUSD(10_000_000), draftInv.TaxAmount)
		require.Equal(t, decUSD(110_000_000), draftInv.Total)

		finalInv, err := a.alphaRemote.Invoices().Finalize(t.Context(), draftInv.ID, billing.FinalizeInvoiceParams{})
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceOpen, finalInv.Status)
		require.Equal(t, decUSD(10_000_000), finalInv.TaxAmount)
		require.Equal(t, decUSD(110_000_000), finalInv.Total)
		require.Len(t, finalInv.TaxLines, 1)
		require.Equal(t, decUSD(10_000_000), finalInv.TaxLines[0].TaxAmount)
	})

	t.Run("OR-J08-S133/renewal-tax-calculation-on-engine-subscription", func(t *testing.T) {
		a, provider := newPaymentWorld(t, func(w *world) {
			w.cfg.Merchants[0].Tax = &billing.TaxSettings{Mode: billing.TaxModeManual}
		})
		aliceID, err := billing.ParseCustomerID(a.alice.ID)
		require.NoError(t, err)

		_, err = a.alphaRemote.TaxRates().Create(t.Context(), billing.CreateTaxRateParams{
			DisplayName: "NY Renewal Tax", Country: "US", State: ptr("NY"), TaxType: billing.TaxTypeSalesTax, RatePPM: 88_750,
		})
		require.NoError(t, err)

		_, err = a.alphaRemote.Customers().Update(t.Context(), aliceID, billing.UpdateCustomerParams{
			TaxAddress: catalog.Value(billing.TaxAddress{Country: "US", State: "NY", PostalCode: "10001"}),
		})
		require.NoError(t, err)

		prod, err := invoke[*billing.Product](t.Context(), a.alphaRemote, "CreateProduct", billing.CreateProductParams{
			Key: "tax-renewal-sub", DisplayName: "Taxed Monthly", Ownership: catalog.OwnershipUnique, Entitlements: []string{"library:read"},
			TaxCode: ptr("txcd_10103001"),
		})
		require.NoError(t, err)
		require.Equal(t, ptr("txcd_10103001"), prod.TaxCode)

		subPrice, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "CreatePrice", billing.CreatePriceParams{
			ProductID: prod.ID, Key: "monthly", Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{
				UnitAmount: decUSD(20_000_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24),
			},
		})
		require.NoError(t, err)

		// Cycle 1: $20 + 8.875% ($1.78) = $21.78 charged.
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: subPrice.ID}},
			ExpectedTotal: ptr(decUSD(21_780_000)),
			Reusable:      ptr(true),
			Payment:       &billing.PaymentParams{Token: provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})},
		}, map[string]string{"Idempotency-Key": "tax-renewal-cycle1"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		sess := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, sess.Status)
		require.EqualValues(t, 2_178, lastCharge(t, provider, 1))
		require.NotNil(t, sess.InvoiceID)

		cycle1Inv, err := a.alphaRemote.Invoices().Get(t.Context(), *sess.InvoiceID)
		require.NoError(t, err)
		require.NotNil(t, cycle1Inv.Lines[0].SubscriptionID)
		subID := *cycle1Inv.Lines[0].SubscriptionID

		sub, err := a.alpha.Subscriptions().Get(t.Context(), subID)
		require.NoError(t, err)
		require.NotNil(t, sub.CurrentPeriodEndsAt)
		due2 := *sub.CurrentPeriodEndsAt

		// Cycle 2 renewal must calculate $1.78 tax and charge $21.78 (2178 cents).
		fleet := startFleet(t, a.world)
		renewedAt(t, a, fleet, sub.ID, due2, due2)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		require.EqualValues(t, 2_178, lastCharge(t, provider, 2))

		renewals, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{
			SubscriptionID: sub.ID, Origin: billing.InvoiceOriginSubscription,
		})
		require.NoError(t, err)
		require.Len(t, renewals.Items, 1)
		cycle2Inv := renewals.Items[0]
		require.Equal(t, billing.InvoicePaid, cycle2Inv.Status)
		require.Equal(t, decUSD(20_000_000), cycle2Inv.Subtotal)
		require.Equal(t, decUSD(1_780_000), cycle2Inv.TaxAmount)
		require.Equal(t, decUSD(21_780_000), cycle2Inv.Total)
		require.Len(t, cycle2Inv.TaxLines, 1)
		require.Equal(t, decUSD(1_780_000), cycle2Inv.TaxLines[0].TaxAmount)
	})

	t.Run("OR-J08-S134/pro-rata-tax-reversals-credit-notes-and-refunds-zero-penny-drift", func(t *testing.T) {
		a, p := newPaymentWorld(t, func(w *world) {
			w.cfg.Merchants[0].Tax = &billing.TaxSettings{Mode: billing.TaxModeManual}
		})
		_, priceA := publicSale(t, a, "tax-rev-cn-item", amount("100 USD"), nil)
		_, priceB := publicSale(t, a, "tax-rev-ref-item", amount("100 USD"), nil)

		_, err := a.alphaRemote.TaxRates().Create(t.Context(), billing.CreateTaxRateParams{
			DisplayName: "NY 8.875%", Country: "US", State: ptr("NY"), TaxType: billing.TaxTypeSalesTax, RatePPM: 88_750,
		})
		require.NoError(t, err)

		// Part A: 3 partial credit notes across a $100 + $8.88 = $108.88 invoice -> exact $8.88 tax sum, 0 penny drift.
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: priceA.ID}},
			TaxAddress:    &billing.TaxAddress{Country: "US", State: "NY"},
			ExpectedTotal: ptr(decUSD(108_880_000)),
			Payment:       ptr(newCard(p)),
		}, map[string]string{"Idempotency-Key": "tax-rev-cn-buy"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		sessA := readCheckout(t, raw)
		invA, err := a.alphaRemote.Invoices().Get(t.Context(), *sessA.InvoiceID)
		require.NoError(t, err)
		lineAID := invA.Lines[0].ID

		cn1, err := a.alphaRemote.CreditNotes().Create(t.Context(), billing.CreateCreditNoteParams{
			InvoiceID: invA.ID,
			Reason:    billing.CreditNoteReasonGoodwill,
			Lines: []billing.CreditNoteLineParams{{
				Type: billing.CreditNoteLineInvoiceLineItem, InvoiceLineID: &lineAID, Amount: ptr(decUSD(33_330_000)),
			}},
			OutOfBandAmount: ptr(decUSD(36_290_000)), // 33.33 + 2.96
		}, openrails.WithIdempotencyKey("tax-rev-cn-1"))
		require.NoError(t, err)
		require.Equal(t, decUSD(2_960_000), cn1.TaxAmount)

		cn2, err := a.alphaRemote.CreditNotes().Create(t.Context(), billing.CreateCreditNoteParams{
			InvoiceID: invA.ID,
			Reason:    billing.CreditNoteReasonGoodwill,
			Lines: []billing.CreditNoteLineParams{{
				Type: billing.CreditNoteLineInvoiceLineItem, InvoiceLineID: &lineAID, Amount: ptr(decUSD(33_330_000)),
			}},
			OutOfBandAmount: ptr(decUSD(36_290_000)), // 33.33 + 2.96
		}, openrails.WithIdempotencyKey("tax-rev-cn-2"))
		require.NoError(t, err)
		require.Equal(t, decUSD(2_960_000), cn2.TaxAmount)

		cn3, err := a.alphaRemote.CreditNotes().Create(t.Context(), billing.CreateCreditNoteParams{
			InvoiceID: invA.ID,
			Reason:    billing.CreditNoteReasonGoodwill,
			Lines: []billing.CreditNoteLineParams{{
				Type: billing.CreditNoteLineInvoiceLineItem, InvoiceLineID: &lineAID, Amount: ptr(decUSD(33_340_000)),
			}},
			OutOfBandAmount: ptr(decUSD(36_300_000)), // 33.34 + 2.96 -> sum(tax) == 8.88 exact!
		}, openrails.WithIdempotencyKey("tax-rev-cn-3"))
		require.NoError(t, err)
		require.Equal(t, decUSD(2_960_000), cn3.TaxAmount)
		require.Equal(t, decUSD(36_300_000), cn3.Total)

		// Part B: 3 partial standalone refunds across a $100 + $8.88 = $108.88 invoice -> exact $8.88 tax_reversed_amount sum.
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: priceB.ID}},
			TaxAddress:    &billing.TaxAddress{Country: "US", State: "NY"},
			ExpectedTotal: ptr(decUSD(108_880_000)),
			Payment:       ptr(newCard(p)),
		}, map[string]string{"Idempotency-Key": "tax-rev-ref-buy"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		sessB := readCheckout(t, raw)
		require.NotNil(t, sessB.Payment.PaymentID)
		payBID := *sessB.Payment.PaymentID

		ref1, err := a.alphaRemote.Payments().Refund(t.Context(), payBID, billing.RefundPaymentParams{
			Amount: decUSD(36_290_000), Reason: "partial 1",
		}, openrails.WithIdempotencyKey("tax-rev-ref-1"))
		require.NoError(t, err)
		require.NotNil(t, ref1.TaxReversedAmount)
		require.Equal(t, decUSD(2_960_000), *ref1.TaxReversedAmount)

		ref2, err := a.alphaRemote.Payments().Refund(t.Context(), payBID, billing.RefundPaymentParams{
			Amount: decUSD(36_290_000), Reason: "partial 2",
		}, openrails.WithIdempotencyKey("tax-rev-ref-2"))
		require.NoError(t, err)
		require.NotNil(t, ref2.TaxReversedAmount)
		require.Equal(t, decUSD(2_960_000), *ref2.TaxReversedAmount)

		ref3, err := a.alphaRemote.Payments().Refund(t.Context(), payBID, billing.RefundPaymentParams{
			Full: true, Reason: "final remaining",
		}, openrails.WithIdempotencyKey("tax-rev-ref-3"))
		require.NoError(t, err)
		require.NotNil(t, ref3.TaxReversedAmount)
		require.Equal(t, decUSD(2_960_000), *ref3.TaxReversedAmount)
	})

	t.Run("OR-J08-S135/external-tax-calculator-commit-reverse-idempotency-and-fallbacks", func(t *testing.T) {
		calc := &mockExternalTaxCalculator{ratePPM: 100_000}
		a, p := newPaymentWorld(t, func(w *world) {
			w.cfg.Merchants[0].Tax = &billing.TaxSettings{
				Mode:            billing.TaxModeExternal,
				FallbackOnError: billing.TaxFallbackFailClosed,
			}
			w.deps.TaxCalculator = calc
		})
		_, price1 := publicSale(t, a, "tax-ext-item1", amount("100 USD"), nil)
		_, price2 := publicSale(t, a, "tax-ext-item2", amount("50 USD"), nil)

		// Fail-closed refuses preview with 503 tax_calculation_failed when provider fails.
		calc.failCalc.Store(true)
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions/preview", a.aliceToken, billing.PreviewMyCheckoutSessionParams{
			Lines:      []billing.LineParams{{PriceID: price1.ID}},
			TaxAddress: &billing.TaxAddress{Country: "US", State: "NY"},
		}, nil)
		require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
		require.Contains(t, string(raw), string(billing.CodeTaxCalculationFailed))
		calc.failCalc.Store(false)

		// Start River fleet so durable openrails.tax_commit and openrails.tax_reverse jobs execute automatically.
		_ = startFleet(t, a.world)

		// Checkout 1 settles -> enqueues openrails.tax_commit.
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: price1.ID}},
			TaxAddress:    &billing.TaxAddress{Country: "US", State: "NY"},
			ExpectedTotal: ptr(decUSD(110_000_000)),
			Payment:       ptr(newCard(p)),
		}, map[string]string{"Idempotency-Key": "tax-ext-buy-1"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		sess1 := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, sess1.Status)
		require.Equal(t, decUSD(10_000_000), sess1.TaxAmount)
		require.NotNil(t, sess1.InvoiceID)
		inv1ID := *sess1.InvoiceID

		// Wait for openrails.tax_commit job -> records external_tax_transaction_id.
		var extTxnID *string
		eventually(t, func() bool {
			err := a.pool.QueryRow(t.Context(),
				"SELECT external_tax_transaction_id FROM "+pgx.Identifier{a.schema, "invoices"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
				a.alpha.MerchantID().UUID(), inv1ID.UUID()).Scan(&extTxnID)
			return err == nil && extTxnID != nil && *extTxnID != ""
		}, 15*time.Second, 25*time.Millisecond, "openrails.tax_commit must record external_tax_transaction_id")
		require.EqualValues(t, 1, calc.commitCalls.Load())
		require.Equal(t, "ext_txn_"+inv1ID.String(), *extTxnID)

		// Issue credit note on inv1 -> enqueues openrails.tax_reverse -> records external_tax_reversal_id.
		inv1, err := a.alphaRemote.Invoices().Get(t.Context(), inv1ID)
		require.NoError(t, err)
		line1ID := inv1.Lines[0].ID
		cn, err := a.alphaRemote.CreditNotes().Create(t.Context(), billing.CreateCreditNoteParams{
			InvoiceID:       inv1ID,
			Reason:          billing.CreditNoteReasonGoodwill,
			Lines:           []billing.CreditNoteLineParams{{Type: billing.CreditNoteLineInvoiceLineItem, InvoiceLineID: &line1ID}},
			OutOfBandAmount: ptr(decUSD(110_000_000)),
		}, openrails.WithIdempotencyKey("tax-ext-cn-1"))
		require.NoError(t, err)
		require.Equal(t, decUSD(10_000_000), cn.TaxAmount)

		var cnExtRevID *string
		eventually(t, func() bool {
			err := a.pool.QueryRow(t.Context(),
				"SELECT external_tax_reversal_id FROM "+pgx.Identifier{a.schema, "credit_notes"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
				a.alpha.MerchantID().UUID(), cn.ID.UUID()).Scan(&cnExtRevID)
			return err == nil && cnExtRevID != nil && *cnExtRevID != ""
		}, 15*time.Second, 25*time.Millisecond, "openrails.tax_reverse must record external_tax_reversal_id on credit note")
		require.EqualValues(t, 1, calc.reverseCalls.Load())

		// Credit note financial columns remain strictly immutable after write-once external_tax_reversal_id.
		_, err = a.pool.Exec(t.Context(),
			"UPDATE "+pgx.Identifier{a.schema, "credit_notes"}.Sanitize()+" SET tax_amount = 0 WHERE merchant_id = $1 AND id = $2",
			a.alpha.MerchantID().UUID(), cn.ID.UUID())
		require.Error(t, err)

		// Checkout 2 -> commit -> standalone refund -> openrails.tax_reverse records external_tax_reversal_id on payment.
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: price2.ID}},
			TaxAddress:    &billing.TaxAddress{Country: "US", State: "NY"},
			ExpectedTotal: ptr(decUSD(55_000_000)),
			Payment:       ptr(newCard(p)),
		}, map[string]string{"Idempotency-Key": "tax-ext-buy-2"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		sess2 := readCheckout(t, raw)
		eventually(t, func() bool {
			return calc.commitCalls.Load() == 2
		}, 15*time.Second, 25*time.Millisecond, "second checkout must commit external tax")

		ref, err := a.alphaRemote.Payments().Refund(t.Context(), *sess2.Payment.PaymentID, billing.RefundPaymentParams{
			Full: true, Reason: "full refund",
		}, openrails.WithIdempotencyKey("tax-ext-ref-2"))
		require.NoError(t, err)
		require.NotNil(t, ref.TaxReversedAmount)
		require.Equal(t, decUSD(5_000_000), *ref.TaxReversedAmount)

		var pmtExtRevID *string
		eventually(t, func() bool {
			err := a.pool.QueryRow(t.Context(),
				"SELECT external_tax_reversal_id FROM "+pgx.Identifier{a.schema, "payments"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
				a.alpha.MerchantID().UUID(), ref.ID.UUID()).Scan(&pmtExtRevID)
			return err == nil && pmtExtRevID != nil && *pmtExtRevID != ""
		}, 15*time.Second, 25*time.Millisecond, "openrails.tax_reverse must record external_tax_reversal_id on standalone refund payment")
		require.EqualValues(t, 2, calc.reverseCalls.Load())

		// FallbackOnError="zero" world returns 0 tax instead of erroring when external calculator fails.
		calcZero := &mockExternalTaxCalculator{ratePPM: 100_000}
		calcZero.failCalc.Store(true)
		aZero, _ := newPaymentWorld(t, func(w *world) {
			w.cfg.Merchants[0].Tax = &billing.TaxSettings{
				Mode:            billing.TaxModeExternal,
				FallbackOnError: billing.TaxFallbackZero,
			}
			w.deps.TaxCalculator = calcZero
		})
		_, priceZero := publicSale(t, aZero, "tax-ext-zero-item", amount("50 USD"), nil)
		status, raw = aZero.request(t, http.MethodPost, "/v1/me/checkout-sessions/preview", aZero.aliceToken, billing.PreviewMyCheckoutSessionParams{
			Lines:      []billing.LineParams{{PriceID: priceZero.ID}},
			TaxAddress: &billing.TaxAddress{Country: "US", State: "NY"},
		}, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var zeroPrev billing.Preview
		require.NoError(t, json.Unmarshal(raw, &zeroPrev))
		require.Equal(t, decUSD(0), zeroPrev.TaxAmount)
		require.Equal(t, decUSD(50_000_000), zeroPrev.Total)
	})

	t.Run("OR-J08-S136/merchant-archive-roundtrip-with-tax-rates-and-invoice-tax-lines", func(t *testing.T) {
		a, p := newPaymentWorld(t, func(w *world) {
			w.cfg.Merchants[0].Tax = &billing.TaxSettings{Mode: billing.TaxModeManual}
		})
		_, price := publicSale(t, a, "tax-archive-item", amount("100 USD"), nil)
		aliceID, err := billing.ParseCustomerID(a.alice.ID)
		require.NoError(t, err)

		rate, err := a.alphaRemote.TaxRates().Create(t.Context(), billing.CreateTaxRateParams{
			DisplayName: "NY Archive Tax", Jurisdiction: ptr("US-NY"), Country: "US", State: ptr("NY"), TaxType: billing.TaxTypeSalesTax, RatePPM: 88_750,
		})
		require.NoError(t, err)

		_, err = a.alphaRemote.Customers().Update(t.Context(), aliceID, billing.UpdateCustomerParams{
			TaxAddress: catalog.Value(billing.TaxAddress{Country: "US", State: "NY", PostalCode: "10001"}),
			TaxID:      catalog.Value(billing.TaxID{Type: "us_ein", Value: "98-7654321"}),
		})
		require.NoError(t, err)

		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: price.ID}},
			ExpectedTotal: ptr(decUSD(108_880_000)),
			Payment:       ptr(newCard(p)),
		}, map[string]string{"Idempotency-Key": "tax-archive-buy"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		sess := readCheckout(t, raw)
		require.NotNil(t, sess.InvoiceID)
		invID := *sess.InvoiceID

		// Export archive and restore into an empty target merchant with the same ID.
		archive := archiveBytes(t, a.alpha)
		target := newWorld(t, func(w *world) {
			if at := a.clock.Now(); at.After(w.clock.Now()) {
				w.clock.advanceTo(at)
			}
			w.posture = "full"
			w.deps.StripeTransport = a.deps.StripeTransport
		})
		mid := a.alpha.MerchantID()
		_, err = target.pool.Exec(t.Context(),
			"INSERT INTO "+pgx.Identifier{target.schema, "merchants"}.Sanitize()+" (id, slug, status) VALUES ($1, $2, 'active')",
			mid.UUID(), "restored-tax")
		require.NoError(t, err)
		restoredClient, err := target.engine.Merchant(mid)
		require.NoError(t, err)
		_, err = importArchive(t.Context(), restoredClient, bytes.NewReader(archive))
		require.NoError(t, err)

		// Verify restored tax rate, invoice tax lines, and customer tax metadata.
		gotRate, err := restoredClient.TaxRates().Get(t.Context(), rate.ID)
		require.NoError(t, err)
		require.Equal(t, "NY Archive Tax", gotRate.DisplayName)
		require.Equal(t, 88_750, gotRate.RatePPM)

		gotInv, err := restoredClient.Invoices().Get(t.Context(), invID)
		require.NoError(t, err)
		require.Equal(t, decUSD(8_880_000), gotInv.TaxAmount)
		require.Equal(t, decUSD(108_880_000), gotInv.Total)
		require.Len(t, gotInv.TaxLines, 1)
		require.Equal(t, "NY Archive Tax", gotInv.TaxLines[0].DisplayName)
		require.NotNil(t, gotInv.TaxAddress)
		require.Equal(t, "NY", gotInv.TaxAddress.State)
		require.NotNil(t, gotInv.CustomerTaxID)
		require.Equal(t, "98-7654321", gotInv.CustomerTaxID.Value)

		gotCust, err := restoredClient.Customers().Get(t.Context(), aliceID)
		require.NoError(t, err)
		require.NotNil(t, gotCust.TaxAddress)
		require.Equal(t, "10001", gotCust.TaxAddress.PostalCode)
		require.NotNil(t, gotCust.TaxID)
		require.Equal(t, "us_ein", gotCust.TaxID.Type)
	})

	t.Run("OR-J08-S137/hardening-external-outside-tx-void-reversal-draft-require-address-and-frozen-posture", func(t *testing.T) {
		var a *authorityWorld
		var calcLockChecked atomic.Int32
		calc := &mockExternalTaxCalculator{
			ratePPM: 100_000,
			onCalc: func(ctx context.Context, req billing.TaxCalculationRequest) error {
				// B1: Verify NO Postgres row lock is held on the customer while
				// external TaxCalculator.Calculate executes. A FOR UPDATE NOWAIT
				// on an independent pool connection would fail with 55P03 if any
				// write transaction held LockCustomerForSpend across Calculate.
				tx, err := a.pool.Begin(ctx)
				if err != nil {
					return err
				}
				defer tx.Rollback(ctx)
				var id uuid.UUID
				err = tx.QueryRow(ctx,
					"SELECT id FROM "+pgx.Identifier{a.schema, "customers"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2 FOR UPDATE NOWAIT",
					req.MerchantID.UUID(), req.CustomerID.UUID(),
				).Scan(&id)
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
				calcLockChecked.Add(1)
				return nil
			},
		}
		var p *providerLedger
		a, p = newPaymentWorld(t, func(w *world) {
			w.cfg.Merchants[0].Tax = &billing.TaxSettings{
				Mode:            billing.TaxModeExternal,
				RequireAddress:  true,
				FallbackOnError: billing.TaxFallbackFailClosed,
			}
			w.deps.TaxCalculator = calc
		})
		_, price := publicSale(t, a, "tax-hard-ext", amount("100 USD"), nil)
		aliceID, err := billing.ParseCustomerID(a.alice.ID)
		require.NoError(t, err)

		// H7: With tax.require_address=true, draft cart CRUD succeeds with 0 tax
		// even without an address, while explicit preview and checkout freeze refuse with 400.
		status, raw := a.request(t, http.MethodPut, "/v1/me/checkout-sessions/draft/lines/"+price.ID.String(), a.aliceToken, billing.SetDraftLineParams{
			Quantity: ptr(1),
		}, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		draft := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionDraft, draft.Status)
		require.Equal(t, decUSD(0), draft.TaxAmount)
		require.Empty(t, draft.TaxLines)

		status, raw = a.request(t, http.MethodGet, "/v1/me/checkout-sessions/draft", a.aliceToken, nil, nil)
		require.Equal(t, http.StatusOK, status, string(raw))

		status, raw = a.request(t, http.MethodDelete, "/v1/me/checkout-sessions/draft/tax-address", a.aliceToken, nil, nil)
		require.Equal(t, http.StatusOK, status, string(raw))

		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/preview", a.aliceToken, billing.PreviewMyCheckoutSessionParams{
			Lines: []billing.LineParams{{PriceID: price.ID}},
		}, nil)
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), string(billing.CodeTaxAddressRequired))

		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			DraftID:          draft.ID,
			ExpectedRevision: &draft.Revision,
		}, map[string]string{"Idempotency-Key": "tax-h7-no-addr"})
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), string(billing.CodeTaxAddressRequired))

		// M12: Freeze tax_exempt & customer_tax_id on checkout creation, then mutate
		// customer before settlement -> settled invoice keeps frozen checkout snapshot.
		_, err = a.alphaRemote.Customers().Update(t.Context(), aliceID, billing.UpdateCustomerParams{
			TaxAddress: catalog.Value(billing.TaxAddress{Country: "US", State: "NY"}),
			TaxID:      catalog.Value(billing.TaxID{Type: "eu_vat", Value: "DE999999999"}),
			TaxExempt:  ptr(billing.TaxExemptExempt),
		})
		require.NoError(t, err)

		openSess, err := a.alphaRemote.Checkouts().Create(t.Context(), billing.CreateCheckoutSessionParams{
			CustomerID: aliceID,
			Lines:      []billing.LineParams{{PriceID: price.ID}},
		}, openrails.WithIdempotencyKey("tax-m12-open"))
		require.NoError(t, err)
		require.Equal(t, billing.CheckoutSessionOpen, openSess.Status)
		require.Equal(t, decUSD(0), openSess.TaxAmount)

		// Mutate customer posture before paying the open checkout.
		_, err = a.alphaRemote.Customers().Update(t.Context(), aliceID, billing.UpdateCustomerParams{
			TaxID:     catalog.Null[billing.TaxID](),
			TaxExempt: ptr(billing.TaxExemptNone),
		})
		require.NoError(t, err)

		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+openSess.ID.String()+"/pay", a.aliceToken, billing.PayParams{
			Payment:       newCard(p),
			ExpectedTotal: openSess.Total,
		}, map[string]string{"Idempotency-Key": "tax-m12-pay"})
		require.Equal(t, http.StatusOK, status, string(raw))
		paidSess := readCheckout(t, raw)
		require.NotNil(t, paidSess.InvoiceID)
		paidInv, err := a.alphaRemote.Invoices().Get(t.Context(), *paidSess.InvoiceID)
		require.NoError(t, err)
		require.Equal(t, billing.TaxExemptExempt, paidInv.TaxExempt, "settled invoice must keep checkout-frozen tax_exempt")
		require.NotNil(t, paidInv.CustomerTaxID)
		require.Equal(t, "DE999999999", paidInv.CustomerTaxID.Value, "settled invoice must keep checkout-frozen customer_tax_id")

		// H10 Part A: Open externally-taxed merchant invoice voided BEFORE River fleet
		// starts -> TaxCommitWorker skips voided invoice cleanly (0 commit calls).
		invBeforeCommit, err := a.alphaRemote.Invoices().Create(t.Context(), billing.CreateInvoiceParams{
			CustomerID: aliceID,
			Lines:      []billing.LineParams{{PriceID: price.ID}},
			TaxAddress: &billing.TaxAddress{Country: "US", State: "NY"},
		}, openrails.WithIdempotencyKey("tax-h10-void-before-commit"))
		require.NoError(t, err)
		require.Equal(t, decUSD(10_000_000), invBeforeCommit.TaxAmount)
		_, err = a.alphaRemote.Invoices().Void(t.Context(), invBeforeCommit.ID)
		require.NoError(t, err)

		// Start River fleet now: invBeforeCommit must NOT be committed.
		_ = startFleet(t, a.world)

		// H10 Part B: Create open externally-taxed merchant invoice (via draft finalize
		// to also exercise B1 on draft finalization!), wait for Commit, then Void ->
		// triggers invoice_void reversal and records external_tax_void_reversal_id.
		autoFin := false
		draftInv, err := a.alphaRemote.Invoices().Create(t.Context(), billing.CreateInvoiceParams{
			CustomerID:   aliceID,
			Lines:        []billing.LineParams{{PriceID: price.ID}},
			TaxAddress:   &billing.TaxAddress{Country: "US", State: "NY"},
			AutoFinalize: &autoFin,
		}, openrails.WithIdempotencyKey("tax-h10-draft"))
		require.NoError(t, err)
		openInv, err := a.alphaRemote.Invoices().Finalize(t.Context(), draftInv.ID, billing.FinalizeInvoiceParams{})
		require.NoError(t, err)
		require.Equal(t, decUSD(10_000_000), openInv.TaxAmount)

		var extTxnID *string
		eventually(t, func() bool {
			err := a.pool.QueryRow(t.Context(),
				"SELECT external_tax_transaction_id FROM "+pgx.Identifier{a.schema, "invoices"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
				a.alpha.MerchantID().UUID(), openInv.ID.UUID()).Scan(&extTxnID)
			return err == nil && extTxnID != nil && *extTxnID != ""
		}, 15*time.Second, 25*time.Millisecond, "open external invoice must commit")
		var voidBeforeTxnID *string
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT external_tax_transaction_id FROM "+pgx.Identifier{a.schema, "invoices"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
			a.alpha.MerchantID().UUID(), invBeforeCommit.ID.UUID()).Scan(&voidBeforeTxnID))
		require.Nil(t, voidBeforeTxnID, "voided-before-commit invoice must not be committed")
		require.EqualValues(t, 2, calc.commitCalls.Load(), "only paidInv and openInv should be committed (voided-before-commit skipped)")

		_, err = a.alphaRemote.Invoices().Void(t.Context(), openInv.ID)
		require.NoError(t, err)

		var voidRevID *string
		eventually(t, func() bool {
			err := a.pool.QueryRow(t.Context(),
				"SELECT external_tax_void_reversal_id FROM "+pgx.Identifier{a.schema, "invoices"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
				a.alpha.MerchantID().UUID(), openInv.ID.UUID()).Scan(&voidRevID)
			return err == nil && voidRevID != nil && *voidRevID != ""
		}, 15*time.Second, 25*time.Millisecond, "voiding committed external invoice must enqueue and complete tax_reverse")
		require.EqualValues(t, 1, calc.reverseCalls.Load())
		calc.mu.Lock()
		require.Len(t, calc.reversals, 1)
		require.Equal(t, "invoice_void", calc.reversals[0].Reason)
		require.Equal(t, decUSD(10_000_000), calc.reversals[0].TaxAmount)
		calc.mu.Unlock()
		require.GreaterOrEqual(t, calcLockChecked.Load(), int32(3), "B1 lock-free external Calculate check must have executed across create/finalize flows")
	})

	t.Run("OR-J08-S138/hardening-inclusive-reversals-stacked-rates-erasure-and-renewal-address-fallback", func(t *testing.T) {
		a, p := newPaymentWorld(t, func(w *world) {
			w.cfg.Merchants[0].Tax = &billing.TaxSettings{Mode: billing.TaxModeManual}
		})
		_, price112 := publicSale(t, a, "tax-stack-112", amount("112 USD"), nil)
		_, price100A := publicSale(t, a, "tax-incl-cn-100", amount("100 USD"), nil)
		_, price100B := publicSale(t, a, "tax-incl-mix-100", amount("100 USD"), nil)
		subProd, err := invoke[*billing.Product](t.Context(), a.alphaRemote, "CreateProduct", billing.CreateProductParams{
			Key: "tax-renew-sub", DisplayName: "Fallback Address Sub", Ownership: catalog.OwnershipUnique, Entitlements: []string{"library:read"},
		})
		require.NoError(t, err)
		priceSub, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "CreatePrice", billing.CreatePriceParams{
			ProductID: subProd.ID, Key: "daily", Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{
				UnitAmount: decUSD(100_000_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24),
			},
		})
		require.NoError(t, err)

		// H3: Stacked 5% GST + 7% PST inclusive on $112.00 -> $5.00 + $7.00 = $12.00.
		_, err = a.alphaRemote.TaxRates().Create(t.Context(), billing.CreateTaxRateParams{
			DisplayName: "BC GST 5%", Country: "CA", State: ptr("BC"), TaxType: billing.TaxTypeGST, RatePPM: 50_000, Inclusive: true,
		})
		require.NoError(t, err)
		_, err = a.alphaRemote.TaxRates().Create(t.Context(), billing.CreateTaxRateParams{
			DisplayName: "BC PST 7%", Country: "CA", State: ptr("BC"), TaxType: billing.TaxTypePST, RatePPM: 70_000, Inclusive: true,
		})
		require.NoError(t, err)
		// 20% inclusive VAT for GB (for B2) and 8.875% exclusive NY sales tax (for M11).
		_, err = a.alphaRemote.TaxRates().Create(t.Context(), billing.CreateTaxRateParams{
			DisplayName: "UK VAT 20%", Country: "GB", TaxType: billing.TaxTypeVAT, RatePPM: 200_000, Inclusive: true,
		})
		require.NoError(t, err)
		_, err = a.alphaRemote.TaxRates().Create(t.Context(), billing.CreateTaxRateParams{
			DisplayName: "NY 8.875%", Country: "US", State: ptr("NY"), TaxType: billing.TaxTypeSalesTax, RatePPM: 88_750,
		})
		require.NoError(t, err)

		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions/preview", a.aliceToken, billing.PreviewMyCheckoutSessionParams{
			Lines:      []billing.LineParams{{PriceID: price112.ID}},
			TaxAddress: &billing.TaxAddress{Country: "CA", State: "BC"},
		}, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var bcPrev billing.Preview
		require.NoError(t, json.Unmarshal(raw, &bcPrev))
		require.Equal(t, decUSD(0), bcPrev.TaxAmount)
		require.Equal(t, decUSD(12_000_000), bcPrev.TaxInclusiveAmount, "5%% GST + 7%% PST inclusive on $112 must equal $12.00")
		require.Equal(t, decUSD(112_000_000), bcPrev.Total)
		require.Len(t, bcPrev.TaxLines, 2)

		// B2 Part 1: 3 partial inclusive CNs ($33.33 / $33.33 / $33.34) on $100 w/ $16.67 VAT -> exact $16.67 sum.
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: price100A.ID}},
			TaxAddress:    &billing.TaxAddress{Country: "GB"},
			ExpectedTotal: ptr(decUSD(100_000_000)),
			Payment:       ptr(newCard(p)),
		}, map[string]string{"Idempotency-Key": "tax-b2-incl-a"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		sessA := readCheckout(t, raw)
		invA, err := a.alphaRemote.Invoices().Get(t.Context(), *sessA.InvoiceID)
		require.NoError(t, err)
		require.Equal(t, decUSD(16_670_000), invA.TaxInclusiveAmount)
		lineAID := invA.Lines[0].ID

		cnA1, err := a.alphaRemote.CreditNotes().Create(t.Context(), billing.CreateCreditNoteParams{
			InvoiceID:       invA.ID,
			Reason:          billing.CreditNoteReasonGoodwill,
			Lines:           []billing.CreditNoteLineParams{{Type: billing.CreditNoteLineInvoiceLineItem, InvoiceLineID: &lineAID, Amount: ptr(decUSD(33_330_000))}},
			OutOfBandAmount: ptr(decUSD(33_330_000)),
		}, openrails.WithIdempotencyKey("tax-b2-cn-a1"))
		require.NoError(t, err)
		require.Equal(t, decUSD(5_560_000), cnA1.TaxInclusiveAmount)

		cnA2, err := a.alphaRemote.CreditNotes().Create(t.Context(), billing.CreateCreditNoteParams{
			InvoiceID:       invA.ID,
			Reason:          billing.CreditNoteReasonGoodwill,
			Lines:           []billing.CreditNoteLineParams{{Type: billing.CreditNoteLineInvoiceLineItem, InvoiceLineID: &lineAID, Amount: ptr(decUSD(33_330_000))}},
			OutOfBandAmount: ptr(decUSD(33_330_000)),
		}, openrails.WithIdempotencyKey("tax-b2-cn-a2"))
		require.NoError(t, err)
		require.Equal(t, decUSD(5_560_000), cnA2.TaxInclusiveAmount)

		cnA3, err := a.alphaRemote.CreditNotes().Create(t.Context(), billing.CreateCreditNoteParams{
			InvoiceID:       invA.ID,
			Reason:          billing.CreditNoteReasonGoodwill,
			Lines:           []billing.CreditNoteLineParams{{Type: billing.CreditNoteLineInvoiceLineItem, InvoiceLineID: &lineAID, Amount: ptr(decUSD(33_340_000))}},
			OutOfBandAmount: ptr(decUSD(33_340_000)),
		}, openrails.WithIdempotencyKey("tax-b2-cn-a3"))
		require.NoError(t, err)
		require.Equal(t, decUSD(5_550_000), cnA3.TaxInclusiveAmount, "3 partial inclusive CNs must sum to exact $16.67 (5.56+5.56+5.55)")

		// B2 Part 2: Mixed inclusive CN ($33.33 -> $5.56) + standalone refund ($33.33 -> $5.55) + final CN ($33.34 -> $5.56) = $16.67.
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: price100B.ID}},
			TaxAddress:    &billing.TaxAddress{Country: "GB"},
			ExpectedTotal: ptr(decUSD(100_000_000)),
			Payment:       ptr(newCard(p)),
		}, map[string]string{"Idempotency-Key": "tax-b2-incl-b"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		sessB := readCheckout(t, raw)
		invB, err := a.alphaRemote.Invoices().Get(t.Context(), *sessB.InvoiceID)
		require.NoError(t, err)
		lineBID := invB.Lines[0].ID

		cnB1, err := a.alphaRemote.CreditNotes().Create(t.Context(), billing.CreateCreditNoteParams{
			InvoiceID:       invB.ID,
			Reason:          billing.CreditNoteReasonGoodwill,
			Lines:           []billing.CreditNoteLineParams{{Type: billing.CreditNoteLineInvoiceLineItem, InvoiceLineID: &lineBID, Amount: ptr(decUSD(33_330_000))}},
			OutOfBandAmount: ptr(decUSD(33_330_000)),
		}, openrails.WithIdempotencyKey("tax-b2-mix-cn1"))
		require.NoError(t, err)
		require.Equal(t, decUSD(5_560_000), cnB1.TaxInclusiveAmount)

		refB, err := a.alphaRemote.Payments().Refund(t.Context(), *sessB.Payment.PaymentID, billing.RefundPaymentParams{
			Amount: decUSD(33_330_000), Reason: "partial inclusive refund",
		}, openrails.WithIdempotencyKey("tax-b2-mix-ref"))
		require.NoError(t, err)
		require.NotNil(t, refB.TaxReversedAmount)
		require.Equal(t, decUSD(5_560_000), *refB.TaxReversedAmount)

		cnB2, err := a.alphaRemote.CreditNotes().Create(t.Context(), billing.CreateCreditNoteParams{
			InvoiceID:       invB.ID,
			Reason:          billing.CreditNoteReasonGoodwill,
			Lines:           []billing.CreditNoteLineParams{{Type: billing.CreditNoteLineInvoiceLineItem, InvoiceLineID: &lineBID, Amount: ptr(decUSD(33_340_000))}},
			OutOfBandAmount: ptr(decUSD(33_340_000)),
		}, openrails.WithIdempotencyKey("tax-b2-mix-cn2"))
		require.NoError(t, err)
		require.Equal(t, decUSD(5_550_000), cnB2.TaxInclusiveAmount, "mixed CN + standalone refund + CN must sum to exact $16.67 (5.56+5.56+5.55)")

		// M11: Engine subscription started via checkout with TaxAddress=US/NY while
		// customers.tax_address is NULL -> Cycle 2 renewal carries US/NY tax address & 8.875% tax!
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: priceSub.ID}},
			TaxAddress:    &billing.TaxAddress{Country: "US", State: "NY"},
			ExpectedTotal: ptr(decUSD(108_880_000)),
			Reusable:      ptr(true),
			Payment:       ptr(newCard(p)),
		}, map[string]string{"Idempotency-Key": "tax-m11-sub-buy"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		subSess := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, subSess.Status)
		aliceID, err := billing.ParseCustomerID(a.alice.ID)
		require.NoError(t, err)
		subs := collect(t, a.alphaRemote.Subscriptions().List(t.Context(), billing.SubscriptionListParams{CustomerID: aliceID}))
		require.Len(t, subs, 1)
		sub := subs[0]
		require.NotNil(t, sub.CurrentPeriodEndsAt)
		a.clock.advanceTo(*sub.CurrentPeriodEndsAt)
		rt := internalengine.Graph(a.engine).Runtime
		var renewalActionTax int64
		var renewalAddrCountry string
		require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
			action, err := rt.Collector.AdmitDueSubscriptionCollection(ctx, sub.ID.UUID(), a.clock.Now())
			if err != nil {
				return err
			}
			payload, err := subscriptions.DecodeSubscriptionCollectionPayload(action)
			if err != nil {
				return err
			}
			renewalActionTax = payload.Renewal.TaxAmount
			if payload.Renewal.TaxAddress != nil {
				renewalAddrCountry = payload.Renewal.TaxAddress.Country
			}
			return nil
		}))
		require.Equal(t, "US", renewalAddrCountry, "M11: renewal must inherit Cycle 1 invoice tax_address when customer.tax_address is NULL")
		require.Equal(t, int64(8_880_000), renewalActionTax, "M11: renewal must calculate NY 8.875% tax ($8.88)")

		// H6: GDPR customer erasure scrubs personal tax fields on customers,
		// checkout_sessions, and invoices while preserving immutable invoice_tax_lines.
		_, err = a.alphaRemote.Customers().Update(t.Context(), aliceID, billing.UpdateCustomerParams{
			TaxAddress: catalog.Value(billing.TaxAddress{Country: "GB", PostalCode: "SW1A 1AA"}),
			TaxID:      catalog.Value(billing.TaxID{Type: "gb_vat", Value: "GB123456789"}),
		})
		require.NoError(t, err)
		_, err = a.alphaRemote.Customers().Delete(t.Context(), aliceID)
		require.NoError(t, err)

		var custTaxCount, csTaxCount, invTaxAddrCount, invTaxLineCount int
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT count(*) FROM "+pgx.Identifier{a.schema, "customers"}.Sanitize()+" WHERE merchant_id=$1 AND id=$2 AND (tax_address IS NOT NULL OR tax_id_type IS NOT NULL OR tax_id_value IS NOT NULL)",
			a.alpha.MerchantID().UUID(), aliceID.UUID()).Scan(&custTaxCount))
		require.Equal(t, 0, custTaxCount, "customers personal tax metadata must be scrubbed on erasure")

		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT count(*) FROM "+pgx.Identifier{a.schema, "checkout_sessions"}.Sanitize()+" WHERE merchant_id=$1 AND customer_id=$2 AND (tax_address IS NOT NULL OR customer_tax_id IS NOT NULL)",
			a.alpha.MerchantID().UUID(), aliceID.UUID()).Scan(&csTaxCount))
		require.Equal(t, 0, csTaxCount, "checkout_sessions tax_address and customer_tax_id must be scrubbed on erasure")

		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT count(*) FROM "+pgx.Identifier{a.schema, "invoices"}.Sanitize()+" WHERE merchant_id=$1 AND customer_id=$2 AND (tax_address IS NOT NULL OR customer_tax_id IS NOT NULL)",
			a.alpha.MerchantID().UUID(), aliceID.UUID()).Scan(&invTaxAddrCount))
		require.Equal(t, 0, invTaxAddrCount, "invoices tax_address and customer_tax_id must be scrubbed on erasure")

		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT count(*) FROM "+pgx.Identifier{a.schema, "invoice_tax_lines"}.Sanitize()+" WHERE merchant_id=$1 AND invoice_id=$2",
			a.alpha.MerchantID().UUID(), invA.ID.UUID()).Scan(&invTaxLineCount))
		require.Equal(t, 1, invTaxLineCount, "immutable invoice_tax_lines must remain intact after customer erasure")
	})
}
