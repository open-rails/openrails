//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	internalconfig "github.com/open-rails/openrails/internal/config"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/stripemock"
)

type mockExternalTaxCalculator struct {
	mu           sync.Mutex
	failCalc     atomic.Bool
	calcCalls    atomic.Int32
	commitCalls  atomic.Int32
	reverseCalls atomic.Int32
	lastCalc     billing.TaxCalculationRequest
	lastCommit   billing.TaxCommitRequest
	commits      []billing.TaxCommitRequest
	reversals    []billing.TaxReversalRequest
	ratePPM      int
	displayName  string
	providerKey  string
	calcFn       func(ctx context.Context, req billing.TaxCalculationRequest) (billing.TaxCalculationResult, error)
	onCalc       func(ctx context.Context, req billing.TaxCalculationRequest) error
	onCommit     func(req billing.TaxCommitRequest)
}

func formatCentsDecimal(cents int64) catalog.Decimal {
	neg := ""
	if cents < 0 {
		neg = "-"
		cents = -cents
	}
	return catalog.Decimal(fmt.Sprintf("%s%d.%02d", neg, cents/100, cents%100))
}

func (m *mockExternalTaxCalculator) Calculate(ctx context.Context, req billing.TaxCalculationRequest) (billing.TaxCalculationResult, error) {
	m.mu.Lock()
	m.lastCalc = req
	m.mu.Unlock()
	m.calcCalls.Add(1)
	if m.onCalc != nil {
		if err := m.onCalc(ctx, req); err != nil {
			return billing.TaxCalculationResult{}, err
		}
	}
	if m.failCalc.Load() {
		return billing.TaxCalculationResult{}, errors.New("tax provider unreachable")
	}
	if m.calcFn != nil {
		return m.calcFn(ctx, req)
	}
	rate := m.ratePPM
	if rate == 0 {
		rate = 100_000 // 10%
	}
	displayName := m.displayName
	if displayName == "" {
		displayName = "External Sales Tax"
	}
	lines := make([]billing.TaxCalculatedLine, 0, len(req.Lines))
	var totalTaxCents int64
	for _, l := range req.Lines {
		if req.TaxExempt == billing.TaxExemptExempt || req.TaxExempt == billing.TaxExemptReverse {
			pos := l.Position
			reason := billing.TaxabilityExempt
			if req.TaxExempt == billing.TaxExemptReverse {
				reason = billing.TaxabilityReverseCharge
			}
			lines = append(lines, billing.TaxCalculatedLine{
				LinePosition:     &pos,
				DisplayName:      displayName,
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
		amtCents, err := moneyutil.DecimalToRailMinor(string(req.Currency), string(l.Amount))
		if err != nil {
			return billing.TaxCalculationResult{}, err
		}
		taxCents := (int64(amtCents)*int64(rate) + 500_000) / 1_000_000
		totalTaxCents += taxCents
		pos := l.Position
		lines = append(lines, billing.TaxCalculatedLine{
			LinePosition:     &pos,
			DisplayName:      displayName,
			Jurisdiction:     "US-NY",
			TaxType:          billing.TaxTypeSalesTax,
			RatePPM:          rate,
			Inclusive:        false,
			TaxableAmount:    l.Amount,
			TaxAmount:        formatCentsDecimal(taxCents),
			TaxabilityReason: billing.TaxabilityStandard,
			ProviderRef:      "ext_line_" + l.PriceID.String(),
		})
	}
	return billing.TaxCalculationResult{
		CalculationID:      "ext_calc_" + uuid.NewString()[:8],
		ProviderKey:        m.providerKey,
		TaxAmount:          formatCentsDecimal(totalTaxCents),
		TaxInclusiveAmount: "0",
		Lines:              lines,
	}, nil
}

func (m *mockExternalTaxCalculator) Commit(_ context.Context, req billing.TaxCommitRequest) (billing.TaxCommitResult, error) {
	if m.onCommit != nil {
		m.onCommit(req)
	}
	m.mu.Lock()
	m.lastCommit = req
	m.commits = append(m.commits, req)
	m.mu.Unlock()
	m.commitCalls.Add(1)
	return billing.TaxCommitResult{TransactionID: "ext_txn_" + req.InvoiceID.String()}, nil
}

func (m *mockExternalTaxCalculator) Reverse(_ context.Context, req billing.TaxReversalRequest) (billing.TaxReversalResult, error) {
	m.mu.Lock()
	m.reversals = append(m.reversals, req)
	m.mu.Unlock()
	m.reverseCalls.Add(1)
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

	t.Run("OR-J08-S131/tax-provider-config-draft-address-require-address-and-exemptions", func(t *testing.T) {
		// Owner decision (2026-12-06): built-in manual tax rates were retired;
		// preserve draft-address, require_address, jurisdiction resolution, and
		// exemption/reverse-charge invariants via external TaxCalculator and
		// verify loud refusal of retired tax.mode = "manual".
		calc := &mockExternalTaxCalculator{
			calcFn: func(_ context.Context, req billing.TaxCalculationRequest) (billing.TaxCalculationResult, error) {
				ratePPM := 50_000
				display := "US Base Tax"
				jurisdiction := "US"
				if req.Address != nil && req.Address.Country == "US" && req.Address.State == "NY" {
					if len(req.Address.PostalCode) >= 3 && req.Address.PostalCode[:3] == "100" {
						ratePPM = 88_750
						display = "New York City Sales Tax"
						jurisdiction = "US-NY-NYC"
					} else {
						ratePPM = 80_000
						display = "NY State Sales Tax"
						jurisdiction = "US-NY"
					}
				}
				var (
					lines         []billing.TaxCalculatedLine
					totalTaxCents int64
				)
				for _, l := range req.Lines {
					pos := l.Position
					if req.TaxExempt == billing.TaxExemptExempt || req.TaxExempt == billing.TaxExemptReverse {
						reason := billing.TaxabilityExempt
						if req.TaxExempt == billing.TaxExemptReverse {
							reason = billing.TaxabilityReverseCharge
						}
						lines = append(lines, billing.TaxCalculatedLine{
							LinePosition:     &pos,
							DisplayName:      display,
							Jurisdiction:     jurisdiction,
							TaxType:          billing.TaxTypeSalesTax,
							RatePPM:          0,
							TaxableAmount:    l.Amount,
							TaxAmount:        "0",
							TaxabilityReason: reason,
						})
						continue
					}
					amtCents, err := moneyutil.DecimalToRailMinor(string(req.Currency), string(l.Amount))
					if err != nil {
						return billing.TaxCalculationResult{}, err
					}
					taxCents := (int64(amtCents)*int64(ratePPM) + 500_000) / 1_000_000
					totalTaxCents += taxCents
					lines = append(lines, billing.TaxCalculatedLine{
						LinePosition:     &pos,
						DisplayName:      display,
						Jurisdiction:     jurisdiction,
						TaxType:          billing.TaxTypeSalesTax,
						RatePPM:          ratePPM,
						TaxableAmount:    l.Amount,
						TaxAmount:        formatCentsDecimal(taxCents),
						TaxabilityReason: billing.TaxabilityStandard,
					})
				}
				return billing.TaxCalculationResult{
					CalculationID:      "ext_s131_" + uuid.NewString()[:8],
					ProviderKey:        "embedded-stub",
					TaxAmount:          formatCentsDecimal(totalTaxCents),
					TaxInclusiveAmount: "0",
					Lines:              lines,
				}, nil
			},
		}
		a, p := newPaymentWorld(t, func(w *world) {
			w.cfg.Merchants[0].Tax = &billing.TaxSettings{
				Mode:           billing.TaxModeExternal,
				RequireAddress: true,
			}
			w.deps.TaxCalculator = calc
		})
		_, price := publicSale(t, a, "tax-ext-s131-item", amount("100 USD"), nil)
		aliceID, err := billing.ParseCustomerID(a.alice.ID)
		require.NoError(t, err)

		// RequireAddress=true refuses preview without an address.
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions/preview", a.aliceToken, billing.PreviewMyCheckoutSessionParams{
			Lines: []billing.LineParams{{PriceID: price.ID}},
		}, nil)
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), string(billing.CodeTaxAddressRequired))

		// Jurisdiction resolution: NYC postal 10001 -> 8.875% ($8.88), Albany 12207 -> 8% ($8), Beverly Hills 90210 -> 5% ($5).
		for _, tc := range []struct {
			name     string
			addr     billing.TaxAddress
			wantTax  catalog.Decimal
			wantRate int
		}{
			{"postal-prefix", billing.TaxAddress{Country: "US", State: "NY", PostalCode: "10001", Line1: "350 5th Ave", Line2: "Suite 400"}, decUSD(8_880_000), 88_750},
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
			if tc.name == "postal-prefix" {
				calc.mu.Lock()
				require.NotNil(t, calc.lastCalc.Address)
				require.Equal(t, "Suite 400", calc.lastCalc.Address.Line2)
				require.False(t, calc.lastCalc.CalculatedAt.IsZero())
				require.Len(t, calc.lastCalc.Lines, 1)
				require.Equal(t, "tax-ext-s131-item", calc.lastCalc.Lines[0].ProductKey)
				calc.mu.Unlock()
			}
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
		// Owner decision (2026-12-06): built-in manual tax rates were retired;
		// preserve exclusive 10% US + inclusive 20% DE VAT discount-before-tax
		// and draft-finalization invariants via external TaxCalculator.
		calc := &mockExternalTaxCalculator{
			calcFn: func(_ context.Context, req billing.TaxCalculationRequest) (billing.TaxCalculationResult, error) {
				var (
					lines         []billing.TaxCalculatedLine
					totalExcl     int64
					totalIncl     int64
					isDEInclusive = req.Address != nil && req.Address.Country == "DE"
				)
				for _, l := range req.Lines {
					pos := l.Position
					amtCentsMinor, err := moneyutil.DecimalToRailMinor(string(req.Currency), string(l.Amount))
					if err != nil {
						return billing.TaxCalculationResult{}, err
					}
					amtCents := int64(amtCentsMinor)
					if isDEInclusive {
						inclTax := (amtCents*200_000 + 600_000) / 1_200_000
						totalIncl += inclTax
						lines = append(lines, billing.TaxCalculatedLine{
							LinePosition:     &pos,
							DisplayName:      "DE 20% VAT",
							Jurisdiction:     "DE",
							TaxType:          billing.TaxTypeVAT,
							RatePPM:          200_000,
							Inclusive:        true,
							TaxableAmount:    formatCentsDecimal(amtCents - inclTax),
							TaxAmount:        formatCentsDecimal(inclTax),
							TaxabilityReason: billing.TaxabilityStandard,
						})
					} else {
						exclTax := (amtCents*100_000 + 500_000) / 1_000_000
						totalExcl += exclTax
						lines = append(lines, billing.TaxCalculatedLine{
							LinePosition:     &pos,
							DisplayName:      "US 10% Sales Tax",
							Jurisdiction:     "US",
							TaxType:          billing.TaxTypeSalesTax,
							RatePPM:          100_000,
							Inclusive:        false,
							TaxableAmount:    l.Amount,
							TaxAmount:        formatCentsDecimal(exclTax),
							TaxabilityReason: billing.TaxabilityStandard,
						})
					}
				}
				return billing.TaxCalculationResult{
					CalculationID:      "ext_s132_" + uuid.NewString()[:8],
					TaxAmount:          formatCentsDecimal(totalExcl),
					TaxInclusiveAmount: formatCentsDecimal(totalIncl),
					Lines:              lines,
				}, nil
			},
		}
		a, p := newPaymentWorld(t, func(w *world) {
			w.cfg.Merchants[0].Tax = &billing.TaxSettings{Mode: billing.TaxModeExternal}
			w.deps.TaxCalculator = calc
		})
		_, usdPrice := publicSale(t, a, "tax-comp-usd", amount("100 USD"), nil)
		_, eurPrice := publicSale(t, a, "tax-comp-eur", amount("120 EUR"), nil)
		aliceID, err := billing.ParseCustomerID(a.alice.ID)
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

	t.Run("OR-J08-S156/included-tax-is-not-part-of-the-pack-funding", func(t *testing.T) {
		calc := &mockExternalTaxCalculator{calcFn: func(_ context.Context, req billing.TaxCalculationRequest) (billing.TaxCalculationResult, error) {
			pos := req.Lines[0].Position
			return billing.TaxCalculationResult{
				CalculationID: "pack-inclusive", TaxAmount: "0", TaxInclusiveAmount: "20",
				Lines: []billing.TaxCalculatedLine{{
					LinePosition: &pos, DisplayName: "DE VAT", Jurisdiction: "DE", TaxType: billing.TaxTypeVAT,
					RatePPM: 200_000, Inclusive: true, TaxableAmount: "100", TaxAmount: "20", TaxabilityReason: billing.TaxabilityStandard,
				}},
			}, nil
		}}
		a, rail := newPaymentWorld(t, func(w *world) {
			w.cfg.Merchants[0].Tax = &billing.TaxSettings{Mode: billing.TaxModeExternal}
			w.deps.TaxCalculator = calc
		})
		price := taxedPackPrice(t, a, "EUR", "120", "100")
		lines := []billing.LineParams{{PriceID: price}}
		address := &billing.TaxAddress{Country: "DE"}
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions/preview", a.aliceToken, billing.PreviewMyCheckoutSessionParams{Lines: lines, TaxAddress: address})
		require.Equal(t, http.StatusOK, status, string(raw))
		var preview billing.Preview
		require.NoError(t, json.Unmarshal(raw, &preview))
		require.Equal(t, catalog.Decimal("120"), preview.Total)
		require.Equal(t, catalog.Decimal("0"), preview.TaxAmount)
		require.Equal(t, catalog.Decimal("20"), preview.TaxInclusiveAmount)

		body := billing.CreateMyCheckoutSessionParams{
			Lines: lines, TaxAddress: address, ExpectedTotal: ptr(catalog.Decimal("120")), Payment: ptr(newCard(rail)),
		}
		key := map[string]string{"Idempotency-Key": "inclusive-pack"}
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, body, key)
		require.Equal(t, http.StatusCreated, status, string(raw))
		paid := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, paid.Status)
		require.NotNil(t, paid.InvoiceID)
		invoice, err := a.alpha.Invoices().Get(t.Context(), *paid.InvoiceID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, invoice.Status)
		require.NotNil(t, paid.Payment.PaymentID)
		payment, err := a.alpha.Payments().Get(t.Context(), *paid.Payment.PaymentID)
		require.NoError(t, err)
		require.Equal(t, catalog.Decimal("120"), payment.Amount)
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, body, key)
		require.Contains(t, []int{http.StatusOK, http.StatusCreated}, status, string(raw))
		require.Equal(t, paid.InvoiceID, readCheckout(t, raw).InvoiceID)
		require.EqualValues(t, 12_000, lastCharge(t, rail, 1))
		grant := onlyTaxedPackGrant(t, a, "EUR")
		require.Equal(t, catalog.Decimal("100"), grant.PaidAmount)
		require.Equal(t, catalog.Decimal("100"), grant.RemainingAmount)
		booksAudited(t, a.world)
	})

	t.Run("OR-J08-S157/partial-pack-refunds-withdraw-only-the-funding-refunded", func(t *testing.T) {
		a, rail := newPaymentWorld(t, func(w *world) {
			w.cfg.Merchants[0].Tax = &billing.TaxSettings{Mode: billing.TaxModeExternal}
			w.deps.TaxCalculator = &mockExternalTaxCalculator{ratePPM: 200_000}
		})
		armDestructive(t, a, true)
		price := taxedPackPrice(t, a, "USD", "10", "10")
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines: []billing.LineParams{{PriceID: price}}, TaxAddress: &billing.TaxAddress{Country: "US", State: "NY"},
			ExpectedTotal: ptr(decUSD(12_000_000)), Payment: ptr(newCard(rail)),
		}, map[string]string{"Idempotency-Key": "exclusive-pack"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		paid := readCheckout(t, raw)
		require.NotNil(t, paid.Payment.PaymentID)
		require.EqualValues(t, 1_200, lastCharge(t, rail, 1))
		require.Equal(t, decUSD(10_000_000), onlyTaxedPackGrant(t, a, "USD").PaidAmount)

		refund := func(key string) billing.PaymentID {
			t.Helper()
			r, err := a.alpha.Payments().Refund(t.Context(), *paid.Payment.PaymentID, billing.RefundPaymentParams{
				Amount: decUSD(6_000_000), Reason: "partial pack refund",
			}, openrails.WithIdempotencyKey(key))
			require.NoError(t, err)
			require.Equal(t, billing.PaymentSucceeded, r.Status)
			require.NotNil(t, r.TaxReversedAmount)
			require.Equal(t, decUSD(1_000_000), *r.TaxReversedAmount)
			return r.ID
		}
		first := refund("pack-half-one")
		require.Equal(t, decUSD(5_000_000), onlyTaxedPackGrant(t, a, "USD").RemainingAmount)
		second := refund("pack-half-two")
		require.NotEqual(t, first, second)
		require.Equal(t, first, refund("pack-half-one"))
		require.Equal(t, second, refund("pack-half-two"))
		require.Equal(t, decUSD(0), onlyTaxedPackGrant(t, a, "USD").RemainingAmount)
		booksAudited(t, a.world)
	})

	t.Run("OR-J08-S133/renewal-tax-calculation-on-engine-subscription", func(t *testing.T) {
		// Owner decision (2026-12-06): built-in manual tax rates were retired;
		// preserve NY 8.875% renewal tax invariant via external TaxCalculator.
		calc := &mockExternalTaxCalculator{ratePPM: 88_750, displayName: "NY Renewal Tax"}
		a, provider := newPaymentWorld(t, func(w *world) {
			w.cfg.Merchants[0].Tax = &billing.TaxSettings{Mode: billing.TaxModeExternal}
			w.deps.TaxCalculator = calc
		})
		aliceID, err := billing.ParseCustomerID(a.alice.ID)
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
		// Owner decision (2026-12-06): built-in manual tax rates were retired;
		// preserve exact 8.875% pro-rata credit-note & refund zero-penny-drift
		// invariants via external TaxCalculator.
		calc := &mockExternalTaxCalculator{ratePPM: 88_750, displayName: "NY 8.875%"}
		a, p := newPaymentWorld(t, func(w *world) {
			w.cfg.Merchants[0].Tax = &billing.TaxSettings{Mode: billing.TaxModeExternal}
			w.deps.TaxCalculator = calc
		})
		armDestructive(t, a, true)
		_, priceA := publicSale(t, a, "tax-rev-cn-item", amount("100 USD"), nil)
		_, priceB := publicSale(t, a, "tax-rev-ref-item", amount("100 USD"), nil)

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
		armDestructive(t, a, true)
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

	t.Run("OR-J08-S136/merchant-archive-roundtrip-with-invoice-tax-lines-and-metadata", func(t *testing.T) {
		// Owner decision (2026-12-06): built-in manual tax rates were retired;
		// preserve merchant archive roundtrip of invoice_tax_lines, tax metadata,
		// and customer tax metadata via external TaxCalculator.
		calc := &mockExternalTaxCalculator{ratePPM: 88_750, displayName: "NY Archive Tax", providerKey: "archive-tax"}
		a, p := newPaymentWorld(t, func(w *world) {
			w.cfg.Merchants[0].Tax = &billing.TaxSettings{Mode: billing.TaxModeExternal}
			w.deps.TaxCalculator = calc
		})
		_, price := publicSale(t, a, "tax-archive-item", amount("100 USD"), nil)
		aliceID, err := billing.ParseCustomerID(a.alice.ID)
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
			"INSERT INTO "+pgx.Identifier{target.schema, "merchants"}.Sanitize()+" (id, slug, status, environment) VALUES ($1, $2, 'active', 'test')",
			mid.UUID(), "restored-tax")
		require.NoError(t, err)
		restoredClient, err := target.engine.Merchant(mid)
		require.NoError(t, err)
		_, err = importArchive(t.Context(), restoredClient, bytes.NewReader(archive))
		require.NoError(t, err)

		// Verify restored invoice tax lines and customer tax metadata.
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
		require.True(t, calc.reversals[0].IsVoid)
		require.True(t, calc.reversals[0].IsFull)
		require.Equal(t, decUSD(10_000_000), calc.reversals[0].TaxAmount)
		require.NotEmpty(t, calc.reversals[0].Lines)
		require.False(t, calc.reversals[0].OriginalInvoiceDate.IsZero())
		require.Equal(t, decUSD(100_000_000), calc.reversals[0].Subtotal)
		require.Equal(t, decUSD(110_000_000), calc.reversals[0].OriginalTotal)
		require.Equal(t, decUSD(10_000_000), calc.reversals[0].OriginalTaxAmount)
		require.NotEmpty(t, calc.reversals[0].InvoiceNumber)
		require.NotNil(t, calc.reversals[0].Address)
		calc.mu.Unlock()
		require.GreaterOrEqual(t, calcLockChecked.Load(), int32(3), "B1 lock-free external Calculate check must have executed across create/finalize flows")
	})

	t.Run("OR-J08-S138/hardening-inclusive-reversals-stacked-rates-erasure-and-renewal-address-fallback", func(t *testing.T) {
		// Owner decision (2026-12-06): built-in manual tax rates were retired;
		// preserve stacked CA-BC inclusive lines, 3 partial inclusive GB CNs,
		// mixed CN+refund+CN, M11 renewal address fallback, and H6 GDPR erasure
		// invariants via external TaxCalculator.
		calc := &mockExternalTaxCalculator{
			calcFn: func(_ context.Context, req billing.TaxCalculationRequest) (billing.TaxCalculationResult, error) {
				var (
					lines     []billing.TaxCalculatedLine
					totalExcl int64
					totalIncl int64
				)
				for _, l := range req.Lines {
					pos := l.Position
					amtCentsMinor, err := moneyutil.DecimalToRailMinor(string(req.Currency), string(l.Amount))
					if err != nil {
						return billing.TaxCalculationResult{}, err
					}
					amtCents := int64(amtCentsMinor)
					switch {
					case req.Address != nil && req.Address.Country == "CA" && req.Address.State == "BC":
						gstCents := (amtCents*50_000 + 560_000) / 1_120_000
						pstCents := (amtCents*70_000 + 560_000) / 1_120_000
						totalIncl += gstCents + pstCents
						taxable := formatCentsDecimal(amtCents - gstCents - pstCents)
						lines = append(lines,
							billing.TaxCalculatedLine{
								LinePosition:     &pos,
								DisplayName:      "BC GST 5%",
								Jurisdiction:     "CA-BC",
								TaxType:          billing.TaxTypeGST,
								RatePPM:          50_000,
								Inclusive:        true,
								TaxableAmount:    taxable,
								TaxAmount:        formatCentsDecimal(gstCents),
								TaxabilityReason: billing.TaxabilityStandard,
							},
							billing.TaxCalculatedLine{
								LinePosition:     &pos,
								DisplayName:      "BC PST 7%",
								Jurisdiction:     "CA-BC",
								TaxType:          billing.TaxTypePST,
								RatePPM:          70_000,
								Inclusive:        true,
								TaxableAmount:    taxable,
								TaxAmount:        formatCentsDecimal(pstCents),
								TaxabilityReason: billing.TaxabilityStandard,
							},
						)
					case req.Address != nil && req.Address.Country == "GB":
						vatCents := (amtCents*200_000 + 600_000) / 1_200_000
						totalIncl += vatCents
						lines = append(lines, billing.TaxCalculatedLine{
							LinePosition:     &pos,
							DisplayName:      "UK VAT 20%",
							Jurisdiction:     "GB",
							TaxType:          billing.TaxTypeVAT,
							RatePPM:          200_000,
							Inclusive:        true,
							TaxableAmount:    formatCentsDecimal(amtCents - vatCents),
							TaxAmount:        formatCentsDecimal(vatCents),
							TaxabilityReason: billing.TaxabilityStandard,
						})
					case req.Address != nil && req.Address.Country == "US" && req.Address.State == "NY":
						taxCents := (amtCents*88_750 + 500_000) / 1_000_000
						totalExcl += taxCents
						lines = append(lines, billing.TaxCalculatedLine{
							LinePosition:     &pos,
							DisplayName:      "NY 8.875%",
							Jurisdiction:     "US-NY",
							TaxType:          billing.TaxTypeSalesTax,
							RatePPM:          88_750,
							Inclusive:        false,
							TaxableAmount:    l.Amount,
							TaxAmount:        formatCentsDecimal(taxCents),
							TaxabilityReason: billing.TaxabilityStandard,
						})
					}
				}
				return billing.TaxCalculationResult{
					CalculationID:      "ext_s138_" + uuid.NewString()[:8],
					TaxAmount:          formatCentsDecimal(totalExcl),
					TaxInclusiveAmount: formatCentsDecimal(totalIncl),
					Lines:              lines,
				}, nil
			},
		}
		a, p := newPaymentWorld(t, func(w *world) {
			w.cfg.Merchants[0].Tax = &billing.TaxSettings{Mode: billing.TaxModeExternal}
			w.deps.TaxCalculator = calc
		})
		armDestructive(t, a, true)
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

	t.Run("OR-J08-S139/vault-tax-providers-loud-retirement-contract-fields-and-sol-valuation", func(t *testing.T) {
		// Part A: Vault-backed merchant config: loud refusal of tax.mode = "manual"
		// across YAML and PATCH /v1/configuration, retired "tax_rates" key refusal,
		// and per-merchant Vault-backed GET/PUT /v1/tax-providers/{key}.
		va, _ := newPSPWorld(t)

		// 1. Loud refusal of retired tax.mode = "manual" in YAML declaration, PATCH /v1/configuration, and retired "tax_rates" key.
		_, _, err := internalconfig.ParseMerchantDocument([]byte("slug: retired-tax\ntax:\n  mode: manual\n"))
		require.Error(t, err)
		require.Contains(t, err.Error(), "retired")
		_, _, err = internalconfig.ParseMerchantDocument([]byte("slug: retired-rates\ntax_rates: []\n"))
		require.Error(t, err)
		require.Contains(t, err.Error(), "retired")
		status, raw := va.request(t, http.MethodPatch, "/v1/configuration", va.alphaKey.Secret, map[string]any{
			"tax": map[string]any{"mode": "manual"},
		}, nil)
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), "retired")

		// Enable external tax mode in Vault via PATCH /v1/configuration.
		status, raw = va.request(t, http.MethodPatch, "/v1/configuration", va.alphaKey.Secret, map[string]any{
			"tax": map[string]any{
				"mode":              "external",
				"default_behavior":  "exclusive",
				"fallback_on_error": "fail_closed",
			},
		}, nil)
		require.Equal(t, http.StatusOK, status, string(raw))

		// 2. Per-merchant Vault-backed tax_providers CRUD: create, list, write-only secret redaction, CAS, single-active conflict, archive.
		created, err := va.alphaRemote.TaxProviders().Set(t.Context(), "primary", billing.SetTaxProviderParams{
			Kind:        billing.TaxProviderHTTP,
			Environment: billing.EnvironmentTest,
			Settings:    map[string]any{"endpoint_url": "https://tax.example.test"},
			Credentials: map[string]string{"api_key": "sk_super_secret_tax_key"},
			Active:      ptr(true),
		})
		require.NoError(t, err)
		require.Equal(t, "primary", created.Key)
		require.Equal(t, billing.TaxProviderHTTP, created.Kind)
		require.Equal(t, "https://tax.example.test", created.Settings["endpoint_url"])
		require.True(t, created.Active)
		require.False(t, created.Archived)
		require.True(t, created.Credentials["api_key"].Configured)
		require.Equal(t, int64(1), created.Revision)

		// Verify raw HTTP response never echoes the secret API key.
		status, raw = va.request(t, http.MethodGet, "/v1/tax-providers", va.alphaKey.Secret, nil, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.NotContains(t, string(raw), "sk_super_secret_tax_key")

		listed := collect(t, va.alphaRemote.TaxProviders().List(t.Context()))
		require.Len(t, listed, 1)
		require.Equal(t, "primary", listed[0].Key)
		require.True(t, listed[0].Credentials["api_key"].Configured)

		// Second active provider must fail cleanly (single active per merchant).
		_, err = va.alphaRemote.TaxProviders().Set(t.Context(), "secondary", billing.SetTaxProviderParams{
			Kind:        billing.TaxProviderHTTP,
			Environment: billing.EnvironmentTest,
			Settings:    map[string]any{"endpoint_url": "https://tax2.example.test"},
			Credentials: map[string]string{"api_key": "sk_second"},
			Active:      ptr(true),
		})
		require.Error(t, err)

		// Stale expected_revision must fail with CAS conflict.
		_, err = va.alphaRemote.TaxProviders().Set(t.Context(), "primary", billing.SetTaxProviderParams{
			ExpectedRevision: 99,
			Kind:             billing.TaxProviderHTTP,
			Environment:      billing.EnvironmentTest,
			Active:           ptr(false),
		})
		require.Error(t, err)

		// Archive primary with matching expected_revision (preserves secret + config for historical Commit/Reverse).
		archived, err := va.alphaRemote.TaxProviders().Set(t.Context(), "primary", billing.SetTaxProviderParams{
			ExpectedRevision: created.Revision,
			Kind:             billing.TaxProviderHTTP,
			Environment:      billing.EnvironmentTest,
			Active:           ptr(false),
			Archived:         ptr(true),
		})
		require.NoError(t, err)
		require.False(t, archived.Active)
		require.True(t, archived.Archived)
		require.True(t, archived.Credentials["api_key"].Configured, "archiving without rotating api_key must preserve stored secret")
		require.Equal(t, int64(2), archived.Revision)

		// Part B: Payment world verifying closed billing.TaxCalculator contract fields
		// across Calculate -> Commit -> Reverse and SOL -> USD valuation bridge.
		calc := &mockExternalTaxCalculator{ratePPM: 100_000, providerKey: "stub-tax-v1"}
		a, p := newPaymentWorld(t, func(w *world) {
			w.cfg.Merchants[0].Tax = &billing.TaxSettings{
				Mode:            billing.TaxModeExternal,
				DefaultBehavior: billing.TaxBehaviorExclusive,
				FallbackOnError: billing.TaxFallbackFailClosed,
			}
			w.deps.TaxCalculator = calc
		})
		armDestructive(t, a, true)

		// 3. Verify closed billing.TaxCalculator contract fields across Calculate -> Commit -> Reverse.
		_ = startFleet(t, a.world)
		_, usdPrice := publicSale(t, a, "contract-gap-item", amount("100 USD"), nil)
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines: []billing.LineParams{{PriceID: usdPrice.ID}},
			TaxAddress: &billing.TaxAddress{
				Country:    "US",
				State:      "NY",
				PostalCode: "10001",
				Line1:      "350 5th Ave",
				Line2:      "Floor 20",
			},
			ExpectedTotal: ptr(decUSD(110_000_000)),
			Payment:       ptr(newCard(p)),
		}, map[string]string{"Idempotency-Key": "tax-s139-contract"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		sess := readCheckout(t, raw)
		require.NotNil(t, sess.InvoiceID)
		require.Equal(t, ptr("stub-tax-v1"), sess.TaxProviderKey)
		require.Equal(t, ptr(billing.TaxBehaviorExclusive), sess.TaxBehavior)

		eventually(t, func() bool {
			return calc.commitCalls.Load() >= 1
		}, 15*time.Second, 25*time.Millisecond, "tax_commit must run for s139 invoice")
		calc.mu.Lock()
		commitReq := calc.lastCommit
		calc.mu.Unlock()
		require.Equal(t, "stub-tax-v1", commitReq.ProviderKey)
		require.Equal(t, billing.TaxBehaviorExclusive, commitReq.Behavior)
		require.Len(t, commitReq.Lines, 1)
		require.Equal(t, "contract-gap-item", commitReq.Lines[0].ProductKey)
		require.NotNil(t, commitReq.Address)
		require.Equal(t, "Floor 20", commitReq.Address.Line2)

		// Full refund populates all new TaxReversalRequest fields.
		_, err = a.alphaRemote.Payments().Refund(t.Context(), *sess.Payment.PaymentID, billing.RefundPaymentParams{
			Full: true, Reason: "contract verification",
		}, openrails.WithIdempotencyKey("tax-s139-refund"))
		require.NoError(t, err)
		eventually(t, func() bool {
			return calc.reverseCalls.Load() >= 1
		}, 15*time.Second, 25*time.Millisecond, "tax_reverse must run for s139 refund")
		calc.mu.Lock()
		require.NotEmpty(t, calc.reversals)
		revReq := calc.reversals[len(calc.reversals)-1]
		calc.mu.Unlock()
		require.False(t, revReq.IsVoid)
		require.True(t, revReq.IsFull)
		require.Equal(t, "stub-tax-v1", revReq.ProviderKey)
		require.Equal(t, billing.TaxBehaviorExclusive, revReq.Behavior)
		require.False(t, revReq.OriginalInvoiceDate.IsZero())
		require.Equal(t, decUSD(100_000_000), revReq.Subtotal)
		require.Equal(t, decUSD(110_000_000), revReq.OriginalTotal)
		require.Equal(t, decUSD(10_000_000), revReq.OriginalTaxAmount)
		require.NotEmpty(t, revReq.InvoiceNumber)
		require.NotNil(t, revReq.Address)
		require.Equal(t, "Floor 20", revReq.Address.Line2)

		// 4. Verify SOL -> USD valuation bridge stores frozen tax_valuation JSONB on invoice and commits in exact sale-time USD.
		rt := internalengine.Graph(a.engine).Runtime
		quotedAt := a.clock.Now().UTC()
		rt.DB.SetTaxValuator(fixedSOLValuator{usd: 200.0, quotedAt: quotedAt})

		aliceID, err := billing.ParseCustomerID(a.alice.ID)
		require.NoError(t, err)
		solProd, err := invoke[*billing.Product](t.Context(), a.alphaRemote, "CreateProduct", billing.CreateProductParams{
			Key: "sol-tax-item", DisplayName: "SOL Taxed Item", Ownership: catalog.OwnershipConsumable,
		})
		require.NoError(t, err)
		solPrice, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "CreatePrice", billing.CreatePriceParams{
			ProductID: solProd.ID, Key: "sol-once", Currency: "SOL", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: "1"},
		})
		require.NoError(t, err)

		// 1 SOL @ $200/SOL -> $200 USD taxable -> 10% tax = $20 USD -> 0.1 SOL tax -> total 1.1 SOL.
		// Capture commit count before creating the invoice because TaxCommitWorker
		// is already running and may commit before Create returns.
		prevCommits := calc.commitCalls.Load()
		solInv, err := a.alphaRemote.Invoices().Create(t.Context(), billing.CreateInvoiceParams{
			CustomerID: aliceID,
			Lines:      []billing.LineParams{{PriceID: solPrice.ID}},
			TaxAddress: &billing.TaxAddress{Country: "US", State: "NY"},
		}, openrails.WithIdempotencyKey("tax-s139-sol-inv"))
		require.NoError(t, err)
		require.Equal(t, catalog.Currency("SOL"), solInv.Currency)
		require.Equal(t, catalog.Decimal("0.1"), solInv.TaxAmount)
		require.Equal(t, catalog.Decimal("1.1"), solInv.Total)
		require.NotNil(t, solInv.TaxValuation)
		require.Equal(t, catalog.Currency("SOL"), solInv.TaxValuation.SourceCurrency)
		require.Equal(t, catalog.Currency("USD"), solInv.TaxValuation.TargetCurrency)
		require.Equal(t, catalog.Decimal("200"), solInv.TaxValuation.Rate)

		// Wait for TaxCommitWorker to commit the SOL invoice in exact sale-time USD ($200 subtotal + $20 tax = $220 total).
		eventually(t, func() bool {
			return calc.commitCalls.Load() > prevCommits
		}, 15*time.Second, 25*time.Millisecond, "SOL invoice must commit in exact sale-time USD")
		calc.mu.Lock()
		solCommit := calc.lastCommit
		calc.mu.Unlock()
		require.Equal(t, solInv.ID, solCommit.InvoiceID)
		require.Equal(t, catalog.Currency("USD"), solCommit.Currency)
		require.Equal(t, catalog.Currency("SOL"), solCommit.SettlementCurrency)
		require.Equal(t, decUSD(200_000_000), solCommit.Subtotal)
		require.Equal(t, decUSD(20_000_000), solCommit.TaxAmount)
		require.Equal(t, decUSD(220_000_000), solCommit.Total)
	})

	t.Run("OR-J08-S159/a-renewal-voided-unpaid-reverses-its-committed-tax-once", func(t *testing.T) {
		for _, inFlight := range []bool{false, true} {
			name := "voided-after-the-commit"
			if inFlight {
				name = "voided-while-the-commit-is-in-flight"
			}
			t.Run(name, func(t *testing.T) {
				calc := &mockExternalTaxCalculator{ratePPM: 100_000}
				var purchase billing.InvoiceID
				committing := make(chan billing.InvoiceID, 1)
				release := make(chan struct{})
				var releaseOnce sync.Once
				if inFlight {
					// The renewal's commit holds at the provider until the void lands.
					calc.onCommit = func(req billing.TaxCommitRequest) {
						if req.InvoiceID != purchase {
							committing <- req.InvoiceID
							<-release
						}
					}
				}
				a, provider := newPaymentWorld(t, func(w *world) {
					w.cfg.Merchants[0].Tax = &billing.TaxSettings{Mode: billing.TaxModeExternal}
					w.deps.TaxCalculator = calc
				})
				// Before the world stops its workers: a held commit lets go.
				t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
				aliceID, err := billing.ParseCustomerID(a.alice.ID)
				require.NoError(t, err)
				_, err = a.alphaRemote.Customers().Update(t.Context(), aliceID, billing.UpdateCustomerParams{
					TaxAddress: catalog.Value(billing.TaxAddress{Country: "US", State: "NY", PostalCode: "10001"}),
				})
				require.NoError(t, err)
				prod, err := invoke[*billing.Product](t.Context(), a.alphaRemote, "CreateProduct", billing.CreateProductParams{
					Key: "tax-void-renewal", DisplayName: "Taxed Weekly", Ownership: catalog.OwnershipUnique, Entitlements: []string{"library:read"},
				})
				require.NoError(t, err)
				price, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "CreatePrice", billing.CreatePriceParams{
					ProductID: prod.ID, Key: "weekly", Currency: "USD", Kind: "fixed",
					FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(20_000_000), BillingIntervalHours: ptr(7 * 24), AccessDurationHours: ptr(7 * 24)},
				})
				require.NoError(t, err)
				status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
					Lines:         []billing.LineParams{{PriceID: price.ID}},
					ExpectedTotal: ptr(decUSD(22_000_000)),
					Reusable:      ptr(true),
					Payment:       &billing.PaymentParams{Token: provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})},
				}, map[string]string{"Idempotency-Key": "tax-void-renewal-purchase"})
				require.Equal(t, http.StatusCreated, status, string(raw))
				sess := readCheckout(t, raw)
				require.NotNil(t, sess.InvoiceID)
				purchase = *sess.InvoiceID
				bought, err := a.alphaRemote.Invoices().Get(t.Context(), purchase)
				require.NoError(t, err)
				sub, err := a.alpha.Subscriptions().Get(t.Context(), *bought.Lines[0].SubscriptionID)
				require.NoError(t, err)

				// The renewal's card declines: its invoice stays open with
				// $2 tax, which it commits at once.
				provider.core.SetDecline("4242", "insufficient_funds")
				a.clock.advanceTo(*sub.CurrentPeriodEndsAt)
				fleet := startFleet(t, a.world)
				runRegistered(t, fleet, "openrails.billing_pass", 2)
				subscriptionState(t, a, sub.ID, "past_due")
				renewals, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{
					SubscriptionID: sub.ID, Origin: billing.InvoiceOriginSubscription,
				})
				require.NoError(t, err)
				require.Len(t, renewals.Items, 1)
				renewal := renewals.Items[0]
				require.Equal(t, billing.InvoiceOpen, renewal.Status)
				require.Equal(t, decUSD(2_000_000), renewal.TaxAmount)
				invoiceColumn := func(column string) *string {
					var v *string
					require.NoError(t, a.pool.QueryRow(t.Context(),
						"SELECT "+column+" FROM "+pgx.Identifier{a.schema, "invoices"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
						a.alpha.MerchantID().UUID(), renewal.ID.UUID()).Scan(&v))
					return v
				}
				if inFlight {
					select {
					case id := <-committing:
						require.Equal(t, renewal.ID, id)
					case <-time.After(15 * time.Second):
						require.FailNow(t, "the renewal's tax commit never reached the provider")
					}
					require.Nil(t, invoiceColumn("external_tax_transaction_id"))
				} else {
					eventually(t, func() bool { return invoiceColumn("external_tax_transaction_id") != nil },
						15*time.Second, 25*time.Millisecond, "the open renewal commits its tax")
				}

				// Canceling the subscription voids the unpaid renewal.
				status, raw = a.request(t, http.MethodPost, "/v1/subscriptions/"+sub.ID.String()+"/cancel", a.alphaKey.Secret, map[string]any{"reason": "Stop the unpaid renewal"})
				require.Equal(t, http.StatusOK, status, string(raw))
				voided, err := a.alpha.Invoices().Get(t.Context(), renewal.ID)
				require.NoError(t, err)
				require.Equal(t, billing.InvoiceVoid, voided.Status)
				releaseOnce.Do(func() { close(release) })

				eventually(t, func() bool { return invoiceColumn("external_tax_void_reversal_id") != nil },
					15*time.Second, 25*time.Millisecond, "the voided renewal's committed tax is reversed")
				wakeJobs(t, fleet, "openrails.tax_reverse")
				runRegistered(t, fleet, "openrails.billing_pass", 1)
				require.Never(t, func() bool { return calc.reverseCalls.Load() != 1 }, 500*time.Millisecond, 25*time.Millisecond, "the reversal reaches the provider once")
				calc.mu.Lock()
				defer calc.mu.Unlock()
				require.Len(t, calc.reversals, 1)
				require.Equal(t, renewal.ID, calc.reversals[0].InvoiceID)
				require.True(t, calc.reversals[0].IsVoid)
				require.Equal(t, decUSD(2_000_000), calc.reversals[0].TaxAmount)
			})
		}
	})

	t.Run("OR-J08-S160/a-consolidated-usage-invoice-carries-its-renewals-external-tax-and-reports-it-once", func(t *testing.T) {
		calc := &mockExternalTaxCalculator{ratePPM: 100_000}
		a, provider := newPaymentWorld(t, calendarMonths, withRedis(t), func(w *world) {
			w.cfg.Merchants[0].Tax = &billing.TaxSettings{Mode: billing.TaxModeExternal}
			w.deps.TaxCalculator = calc
		})
		ctx := t.Context()
		now := a.clock.Now().UTC()
		m1Start := time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, time.UTC)
		m2Start := m1Start.AddDate(0, 1, 0)
		a.clock.advanceTo(m1Start)
		aliceID, err := billing.ParseCustomerID(a.alice.ID)
		require.NoError(t, err)
		_, err = a.alphaRemote.Customers().Update(ctx, aliceID, billing.UpdateCustomerParams{
			TaxAddress: catalog.Value(billing.TaxAddress{Country: "US", State: "NY", PostalCode: "10001"}),
		})
		require.NoError(t, err)
		prod, err := invoke[*billing.Product](ctx, a.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "tax-consolidated-seats", DisplayName: "Taxed Seats", Entitlements: []string{"hybrid:pro"},
		})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](ctx, a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: prod.ID, Key: "monthly", Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(20_000_000), BillingIntervalMonths: ptr(1)},
		})
		require.NoError(t, err)
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: price.ID}},
			ExpectedTotal: ptr(decUSD(22_000_000)),
			Reusable:      ptr(true),
			Payment:       &billing.PaymentParams{Token: provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})},
		}, map[string]string{"Idempotency-Key": "tax-consolidated-purchase"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		sess := readCheckout(t, raw)
		require.NotNil(t, sess.InvoiceID)
		bought, err := a.alpha.Invoices().Get(ctx, *sess.InvoiceID)
		require.NoError(t, err)
		sub, err := a.alpha.Subscriptions().Update(ctx, *bought.Lines[0].SubscriptionID, billing.UpdateSubscriptionParams{ConsolidateWithUsage: ptr(true)})
		require.NoError(t, err)
		require.True(t, sub.ConsolidateWithUsage)
		sameInstant(t, m2Start, *sub.CurrentPeriodEndsAt)

		usageMeter(t, a.alpha, 1_000_000)
		a.clock.advanceTo(m1Start.Add(24 * time.Hour))
		ev := usageInput(aliceID, "tax-consolidated-compute-30", 30)
		ev.Timestamp = a.clock.Now().UTC()
		require.Empty(t, createEvents(t, a.alpha, ev).Refused)
		fleet := quietFleet(t, a.world)
		nextMonth(a.world)
		postDays(t, fleet)

		// One usage invoice: $30 usage + $20 renewal + its $2 tax, the tax
		// carried as tax, not in the subtotal.
		usageInvs := periodUsageInvoices(t, a.alpha, aliceID)
		require.Len(t, usageInvs, 1)
		inv := usageInvs[0]
		require.Equal(t, billing.InvoiceOpen, inv.Status)
		require.Equal(t, decUSD(50_000_000), inv.Subtotal)
		require.Equal(t, decUSD(2_000_000), inv.TaxAmount)
		require.Equal(t, decUSD(52_000_000), inv.Total)
		require.Equal(t, decUSD(52_000_000), inv.AmountDue)
		var seats *billing.InvoiceLine
		for i := range inv.Lines {
			if inv.Lines[i].SubscriptionID != nil && *inv.Lines[i].SubscriptionID == sub.ID {
				seats = &inv.Lines[i]
			}
		}
		require.NotNil(t, seats)
		require.Equal(t, decUSD(20_000_000), seats.Amount)
		require.Len(t, inv.TaxLines, 1)
		require.Equal(t, decUSD(2_000_000), inv.TaxLines[0].TaxAmount)
		require.NotNil(t, inv.TaxLines[0].InvoiceLineID)
		require.Equal(t, seats.ID, *inv.TaxLines[0].InvoiceLineID)
		renewed, err := a.alpha.Subscriptions().Get(ctx, sub.ID)
		require.NoError(t, err)
		sameInstant(t, m2Start, *renewed.CurrentPeriodStartsAt)

		// The issued invoice reports its tax to the provider once.
		usageCommits := func() []billing.TaxCommitRequest {
			calc.mu.Lock()
			defer calc.mu.Unlock()
			var out []billing.TaxCommitRequest
			for _, c := range calc.commits {
				if c.InvoiceID == inv.ID {
					out = append(out, c)
				}
			}
			return out
		}
		eventually(t, func() bool { return len(usageCommits()) == 1 }, 15*time.Second, 25*time.Millisecond, "the usage invoice commits its tax")
		postDays(t, fleet)
		require.Never(t, func() bool { return len(usageCommits()) != 1 }, 500*time.Millisecond, 25*time.Millisecond, "the usage invoice commits once")
		committed := usageCommits()[0]
		require.Equal(t, decUSD(50_000_000), committed.Subtotal)
		require.Equal(t, decUSD(2_000_000), committed.TaxAmount)
		require.Equal(t, decUSD(52_000_000), committed.Total)
		require.Len(t, committed.TaxLines, 1)
	})
}

type fixedSOLValuator struct {
	usd      float64
	quotedAt time.Time
}

func (v fixedSOLValuator) QuoteUSD(_ context.Context, symbol string) (tax.ValuationQuote, error) {
	at := v.quotedAt
	return tax.ValuationQuote{
		Symbol:        symbol,
		USD:           v.usd,
		Source:        "pyth",
		FeedID:        "sol_usd_test_feed",
		ConfidenceBPS: 5,
		PublishedAt:   &at,
	}, nil
}

func taxedPackPrice(t *testing.T, a *authorityWorld, currency catalog.Currency, priceAmount, face string) billing.PriceID {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
		Key: "taxed-pack", DisplayName: "Taxed pack", Ownership: catalog.OwnershipConsumable,
		CreditGrant: &catalog.CreditGrantSpec{Currency: currency, Amount: ptr(catalog.Decimal(face)), ExpiresAfterDays: ptr(30)},
	})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
		ProductID: product.ID, Key: "pack", Currency: currency, Kind: "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: catalog.Decimal(priceAmount)},
	})
	require.NoError(t, err)
	return price.ID
}

func onlyTaxedPackGrant(t *testing.T, a *authorityWorld, currency catalog.Currency) billing.CreditGrant {
	t.Helper()
	grants, err := invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), a.alpha, "ListCreditGrants", billing.CreditGrantListParams{
		CustomerID: customerOf(a.alice), Currency: currency,
	})
	require.NoError(t, err)
	require.Len(t, grants.Items, 1)
	return grants.Items[0]
}
