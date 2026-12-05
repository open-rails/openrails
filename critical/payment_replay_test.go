//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/stretchr/testify/require"
)

func saleInput(t *testing.T, a *authorityWorld, p *providerLedger) billing.CreateMyCheckoutSessionParams {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "sale", DisplayName: "Sale", Ownership: catalog.OwnershipConsumable, Entitlements: []string{"sale:owned"}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "sale", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(30_000_000)}})
	require.NoError(t, err)
	return billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(decUSD(30_000_000)), Reusable: ptr(true), Payment: &billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
}

func TestPaymentReplay(t *testing.T) {
	t.Run("OR-J10-S04/different-invoices-remain-independent-obligations", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		input := saleInput(t, a, p)
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		var accepted []billing.Invoice
		for _, key := range []string{"first-independent-invoice", "second-independent-invoice"} {
			invoice, err := a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: customer, Lines: input.Lines}, openrails.WithIdempotencyKey(key))
			require.NoError(t, err)
			require.NotEqual(t, billing.InvoicePaid, invoice.Status)
			accepted = append(accepted, *invoice)
		}
		require.NotEqual(t, accepted[0].ID, accepted[1].ID)
		require.Empty(t, p.effects(t), "creating independent debts cannot charge a saved instrument")
		var payments []billing.PaymentID
		for _, invoice := range accepted {
			token := p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
			pay := billing.PayParams{Payment: billing.PaymentParams{Token: token}, ExpectedTotal: decUSD(30_000_000), Reusable: ptr(true)}
			status, raw := a.request(t, http.MethodPost, "/v1/me/invoices/"+invoice.ID.String()+"/pay", a.aliceToken, pay, map[string]string{"Idempotency-Key": "same-key-different-invoice"})
			require.Equal(t, http.StatusOK, status, string(raw))
			var complete billing.Invoice
			require.NoError(t, json.Unmarshal(raw, &complete))
			require.Equal(t, invoice.ID, complete.ID)
			require.Equal(t, billing.InvoicePaid, complete.Status)
			require.NotNil(t, complete.Payment.PaymentID)
			payments = append(payments, *complete.Payment.PaymentID)
		}
		require.NotEqual(t, payments[0], payments[1])
		effects := p.effects(t)
		require.Len(t, effects, 2)
		for _, effect := range effects {
			require.Equal(t, "charge", effect.Kind)
			require.EqualValues(t, 3000, effect.Amount)
		}
		read, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Len(t, read.Items, 2)
	})
	t.Run("OR-J10-S01/concurrent-identical-purchase-has-one-economic-debit", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		input := saleInput(t, a, p)
		type result struct {
			status int
			raw    []byte
			err    error
		}
		start := make(chan struct{})
		results := make(chan result, 2)
		for range 2 {
			go func() {
				<-start
				s, b, e := a.do(t.Context(), http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "concurrent-purchase"})
				results <- result{s, b, e}
			}()
		}
		close(start)
		var accepted []billing.CheckoutSession
		observed := []result{<-results, <-results}
		for _, r := range observed {
			require.NoError(t, r.err)
			if r.status == http.StatusConflict {
				require.Contains(t, string(r.raw), "payment_in_progress")
				continue
			}
			require.Contains(t, []int{http.StatusCreated, http.StatusOK}, r.status, string(r.raw))
			accepted = append(accepted, readCheckout(t, r.raw))
		}
		require.NotEmpty(t, accepted)
		for _, invoice := range accepted {
			require.Equal(t, accepted[0].ID, invoice.ID)
		}
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "concurrent-purchase"})
		require.Equal(t, http.StatusOK, status, string(raw))
		replay := paidCheckoutInvoice(t, a, raw)
		require.Equal(t, &accepted[0].ID, replay.CheckoutSessionID)
		require.Equal(t, billing.InvoicePaid, replay.Status)
		effects := p.effects(t)
		require.Len(t, effects, 1)
		require.EqualValues(t, 3000, effects[0].Amount)
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: billing.CustomerID(uuid.MustParse(a.alice.ID))})
		require.NoError(t, err)
		require.Len(t, payments.Items, 1)
		require.Equal(t, decUSD(30_000_000), payments.Items[0].Amount)
	})
	t.Run("OR-J10-S03/accepted-key-refuses-changed-purchase", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		input := saleInput(t, a, p)
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "meaning-of-purchase"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		first := paidCheckoutInvoice(t, a, raw)
		require.Equal(t, billing.InvoicePaid, first.Status)
		input.Lines[0].Quantity = ptr(2)
		input.ExpectedTotal = ptr(decUSD(60_000_000))
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "meaning-of-purchase"})
		require.Equal(t, http.StatusUnprocessableEntity, status, string(raw))
		require.Contains(t, string(raw), `"code":"idempotency_key_reused"`)
		effects := p.effects(t)
		require.Len(t, effects, 1)
		require.EqualValues(t, 3000, effects[0].Amount)
		persisted, err := a.alpha.Invoices().Get(t.Context(), first.ID)
		require.NoError(t, err)
		require.Equal(t, decUSD(30_000_000), persisted.Total)
	})
	t.Run("OR-J10-S07/a-merchant-invoice-key-names-one-invoice-whichever-customer", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		input := saleInput(t, a, p)
		alice, bob := billing.CustomerID(uuid.MustParse(a.alice.ID)), billing.CustomerID(uuid.MustParse(a.bob.ID))
		first, err := a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: alice, Lines: input.Lines}, openrails.WithIdempotencyKey("merchant-invoice-key"))
		require.NoError(t, err)
		replayed, err := a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: alice, Lines: input.Lines}, openrails.WithIdempotencyKey("merchant-invoice-key"))
		require.NoError(t, err)
		require.Equal(t, first.ID, replayed.ID, "the same request answers its invoice")
		_, err = a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: bob, Lines: input.Lines}, openrails.WithIdempotencyKey("merchant-invoice-key"))
		requireCode(t, err, billing.CodeIdempotencyKeyReused)
		bobs, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: bob})
		require.NoError(t, err)
		require.Empty(t, bobs.Items, "the key made no second invoice")
		var invoices int
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "invoices"}.Sanitize()+" WHERE merchant_id = $1", a.alpha.MerchantID().UUID()).Scan(&invoices))
		require.Equal(t, 1, invoices)
	})
}
