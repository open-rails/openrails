//go:build integration

package critical_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/stretchr/testify/require"
)

// A yen is the rail's minor unit and 10^4 native units: ¥1,000 is 10_000_000.
const (
	yen1000 = int64(10_000_000)
	yen400  = int64(4_000_000)
)

// yenPrice is a ¥1,000 price, weekly when recurring.
func yenPrice(t *testing.T, a *authorityWorld, key string, recurring bool) billing.PriceID {
	t.Helper()
	ownership := catalog.OwnershipConsumable
	if recurring {
		ownership = catalog.OwnershipUnique
	}
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: "Yen " + key, Ownership: ownership, Entitlements: []string{key + ":owned"}})
	require.NoError(t, err)
	terms := &billing.FixedPriceTerms{UnitAmount: decIn(yen1000, "JPY")}
	if recurring {
		terms.BillingIntervalHours, terms.AccessDurationHours = ptr(7*24), ptr(7*24)
	}
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: key, Currency: "JPY", Kind: "fixed", FixedPriceTerms: terms})
	require.NoError(t, err)
	return price.ID
}

// nmiRefundAmounts are the amounts of the refunds sent to NMI, as written.
func nmiRefundAmounts(t *testing.T, p *nmiJournal) []string {
	t.Helper()
	var out []string
	for _, call := range p.core.CallsTo(http.MethodPost, "", nil) {
		if !strings.HasSuffix(call.Path, "/refund") {
			continue
		}
		var body struct {
			Amount json.Number `json:"amount"`
		}
		decoder := json.NewDecoder(bytes.NewReader(call.Body))
		decoder.UseNumber()
		require.NoError(t, decoder.Decode(&body))
		out = append(out, body.Amount.String())
	}
	return out
}

// yenSales are the JPY sales NMI took, oldest first.
func yenSales(p *nmiJournal) []nmimock.Sale {
	var out []nmimock.Sale
	for _, sale := range p.core.Sales() {
		if sale.Currency == "JPY" {
			out = append(out, sale)
		}
	}
	return out
}

func TestZeroDecimalWire(t *testing.T) {
	t.Run("OR-J09-S87/a-yen-sale-and-refund-reach-stripe-in-whole-yen", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		armDestructive(t, a, true)
		price := yenPrice(t, a, "yen-sale", false)
		input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price}}, ExpectedTotal: ptr(decIn(yen1000, "JPY")), Reusable: ptr(true),
			Payment: &billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "yen-sale"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		invoice := paidCheckoutInvoice(t, a, raw)
		require.Equal(t, billing.InvoicePaid, invoice.Status)
		require.Equal(t, catalog.Currency("JPY"), invoice.Currency)
		require.EqualValues(t, yen1000, parseDec(t, invoice.Total, knownScale("JPY")))
		creates := p.core.Submitted("/v1/payment_intents")
		require.Len(t, creates, 1)
		require.Equal(t, "1000", creates[0].Form.Get("amount"), "Stripe takes yen, its zero-decimal minor unit")
		require.Equal(t, "jpy", creates[0].Form.Get("currency"))
		refund, err := a.alpha.Payments().Refund(t.Context(), *invoice.Payment.PaymentID, billing.RefundPaymentParams{Amount: decIn(yen400, "JPY"), Reason: "Partial yen refund"}, openrails.WithIdempotencyKey("yen-refund"))
		require.NoError(t, err)
		require.Equal(t, billing.PaymentSucceeded, refund.Status)
		require.EqualValues(t, -yen400, parseDec(t, refund.Amount, knownScale("JPY")))
		refunds := p.core.Submitted("/v1/refunds")
		require.Len(t, refunds, 1)
		require.Equal(t, "400", refunds[0].Form.Get("amount"))
		var moved []providerEffect
		for _, effect := range p.effects(t) {
			effect.ID, effect.Operation = "", ""
			moved = append(moved, effect)
		}
		require.ElementsMatch(t, []providerEffect{{Kind: "charge", Currency: "jpy", Amount: 1000}, {Kind: "refund", Currency: "jpy", Amount: 400}}, moved)
	})

	t.Run("OR-J09-S88/a-yen-sale-renewal-and-refund-reach-nmi-as-yen-with-two-decimals", func(t *testing.T) {
		a, p := newNMIWorld(t)
		armDestructive(t, a, true)
		// A one-time sale and its partial refund.
		bill, err := a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: customerOf(a.alice), Lines: []billing.LineParams{{PriceID: yenPrice(t, a, "yen-nmi-sale", false)}}}, openrails.WithIdempotencyKey("yen-nmi-sale"))
		require.NoError(t, err)
		paid := payNMICheckout(t, a, *bill, p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), true)
		require.Equal(t, billing.InvoicePaid, paid.Status)
		sales := yenSales(p)
		require.Len(t, sales, 1)
		require.Equal(t, "1000.00", sales[0].Amount, "NMI takes major units: ¥1,000, never ¥10")
		_, err = a.alpha.Payments().Refund(t.Context(), *paid.Payment.PaymentID, billing.RefundPaymentParams{Amount: decIn(yen400, "JPY"), Reason: "Partial yen refund"}, openrails.WithIdempotencyKey("yen-nmi-refund"))
		require.NoError(t, err)
		require.Equal(t, []string{"400.00"}, nmiRefundAmounts(t, p))
		// A weekly engine membership renewed by OpenRails.
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines: []billing.LineParams{{PriceID: yenPrice(t, a, "yen-nmi-weekly", true)}}, ExpectedTotal: ptr(decIn(yen1000, "JPY")), Reusable: ptr(true),
			Payment: &billing.PaymentParams{Token: p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), BillingDetails: billedTo("US", "10001")}}, map[string]string{"Idempotency-Key": "yen-nmi-weekly"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		invoice := paidCheckoutInvoice(t, a, raw)
		require.Equal(t, billing.InvoicePaid, invoice.Status, string(raw))
		require.NotNil(t, invoice.Lines[0].SubscriptionID)
		sub, err := a.alpha.Subscriptions().Get(t.Context(), *invoice.Lines[0].SubscriptionID)
		require.NoError(t, err)
		require.Equal(t, "engine", string(sub.CollectionPolicy))
		row := executeEngineRenewal(t, a, sub)
		require.Equal(t, intents.StatusSucceeded, row.Status)
		sales = yenSales(p)
		require.Len(t, sales, 3, "the sale, the membership's first period and its renewal")
		for _, sale := range sales {
			require.Equal(t, "1000.00", sale.Amount)
			require.Empty(t, sale.Declined)
		}
		renewed, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.True(t, renewed.CurrentPeriodEndsAt.After(*sub.CurrentPeriodEndsAt), "the renewal paid the next period")
	})
}
