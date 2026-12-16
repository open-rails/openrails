//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/google/uuid"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/stretchr/testify/require"
)

func TestCheckoutBoundaries(t *testing.T) {
	testNMISaleBoundaries(t)
	t.Run("OR-J09-S02/customer-challenge-settles-only-after-confirmation", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		input := saleInput(t, a, p)
		p.core.SetDecline("4242", "auth")
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "challenged-purchase"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		var waiting billing.CheckoutSession
		require.NoError(t, json.Unmarshal(raw, &waiting))
		require.Equal(t, billing.PaymentIntentRequiresAction, waiting.Payment.Status)
		require.Nil(t, waiting.InvoiceID)
		requireTypedHostFacts(t, eventLog(t, a.alpha))
		require.NotNil(t, waiting.Payment.NextAction)
		require.Empty(t, p.effects(t))
		access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: billing.CustomerID(uuid.MustParse(a.alice.ID)), Entitlements: []string{"sale:owned"}})
		require.NoError(t, err)
		require.False(t, access.Entitlements["sale:owned"])
		calls := p.core.Submitted("/v1/payment_intents")
		require.Len(t, calls, 1)
		// Authenticate is the external bank's challenge completion; only the
		// following public confirmation can admit local access and settlement.
		intent, _, ok := strings.Cut(waiting.Payment.NextAction.Payload["client_secret"], "_secret_")
		require.True(t, ok, "the challenge must carry the provider's client capability")
		require.True(t, p.core.Authenticate(intent))
		var completed billing.CheckoutSession
		for range 2 {
			status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+waiting.ID.String()+"/confirm", a.aliceToken, map[string]any{})
			require.Equal(t, http.StatusOK, status, string(raw))
			require.NoError(t, json.Unmarshal(raw, &completed))
			require.Equal(t, billing.CheckoutSessionComplete, completed.Status)
			require.Equal(t, waiting.ID, completed.ID)
		}
		require.Len(t, p.effects(t), 1)
		require.EqualValues(t, 3000, p.effects(t)[0].Amount)
		require.NotNil(t, completed.InvoiceID)
		invoice, err := a.alpha.Invoices().Get(t.Context(), *completed.InvoiceID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, invoice.Status)
		require.Equal(t, &completed.ID, invoice.CheckoutSessionID)
		payment, err := a.alpha.Payments().Get(t.Context(), *completed.Payment.PaymentID)
		require.NoError(t, err)
		require.EqualValues(t, 30_000_000, parseUSD(t, payment.Amount))
		require.Equal(t, billing.PaymentSucceeded, payment.Status)
		access, err = a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: payment.CustomerID, Entitlements: []string{"sale:owned"}})
		require.NoError(t, err)
		require.True(t, access.Entitlements["sale:owned"])
	})
	t.Run("OR-J09-S03/definitive-decline-keeps-invoice-unpaid", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		input := saleInput(t, a, p)
		p.core.SetDecline("4242", "insufficient_funds")
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "declined-purchase"})
		require.Equal(t, http.StatusPaymentRequired, status, string(raw))
		var failure struct {
			Error struct {
				CheckoutSession billing.CheckoutSession `json:"checkout_session"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(raw, &failure))
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		checkouts, err := invoke[*billing.ListPage[billing.CheckoutSession]](t.Context(), a.alpha, "ListCheckoutSessions", billing.CheckoutSessionListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Len(t, checkouts.Items, 1)
		require.Equal(t, checkouts.Items[0].ID, failure.Error.CheckoutSession.ID)
		require.Equal(t, billing.CheckoutSessionOpen, checkouts.Items[0].Status)
		require.Nil(t, checkouts.Items[0].InvoiceID)
		require.NotEqual(t, billing.PaymentIntentProcessing, checkouts.Items[0].Payment.Status)
		invoices, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Empty(t, invoices.Items)
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: customer})
		require.NoError(t, err)
		for _, payment := range payments.Items {
			require.NotEqual(t, billing.PaymentSucceeded, payment.Status)
		}
		access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{"sale:owned"}})
		require.NoError(t, err)
		require.False(t, access.Entitlements["sale:owned"])
		require.Empty(t, p.effects(t))
		facts, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{Types: []string{"payment.settled", "invoice.paid"}, Limit: 100})
		require.NoError(t, err)
		require.Empty(t, facts.Data)

		// On NMI with a ZIP-only checkout: a plain decline is reported as one,
		// another price of the product is the one paid, and the declines raise
		// no incident.
		nmi, journal := newNMIWorld(t)
		pass, err := invoke[*billing.Product](t.Context(), nmi.alpha, "CreateProduct", billing.CreateProductParams{Key: "nmi-pass", DisplayName: "NMI pass", Entitlements: []string{"pass:owned"}})
		require.NoError(t, err)
		cheap, err := invoke[*billing.Price](t.Context(), nmi.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: pass.ID, Key: "nmi-pass-test", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(500_000)}})
		require.NoError(t, err)
		dear, err := invoke[*billing.Price](t.Context(), nmi.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: pass.ID, Key: "nmi-pass", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(23_000_000)}})
		require.NoError(t, err)

		// Match BuyButton's flow by opening the session before paying.
		buy := func(price billing.PriceID, total int64, card nmimock.Card, key string) (int, billing.CheckoutSession) {
			t.Helper()
			status, raw := nmi.request(t, http.MethodPost, "/v1/me/checkout-sessions", nmi.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price}}})
			require.Contains(t, []int{http.StatusOK, http.StatusCreated}, status, string(raw))
			session := readCheckout(t, raw)
			pay := billing.PayParams{Payment: billing.PaymentParams{Token: journal.core.Tokenize(card), BillingDetails: billedTo("US", "10001")}, ExpectedTotal: decUSD(total), Reusable: ptr(false)}
			status, raw = nmi.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+session.ID.String()+"/pay", nmi.aliceToken, pay, map[string]string{"Idempotency-Key": key})
			require.Contains(t, []int{http.StatusOK, http.StatusPaymentRequired}, status, string(raw))
			current, err := nmi.alpha.Checkouts().Get(t.Context(), session.ID)
			require.NoError(t, err)
			return status, *current
		}
		declined := nmimock.Card{Brand: "visa", Last4: "1111", CVV: "M", Decline: "200"}
		declined.AVS = "Z" // the ZIP matched; no street was sent
		_, first := buy(cheap.ID, 500_000, declined, "nmi-decline-zip-matched")
		require.Equal(t, billing.DeclineGeneric, first.Payment.LastPaymentError.Reason, "a matched ZIP is no address fault")
		tried, err := invoke[*billing.ListPage[billing.PaymentAttempt]](t.Context(), nmi.alpha, "ListPaymentAttempts", billing.PaymentAttemptListParams{CustomerID: first.CustomerID})
		require.NoError(t, err)
		require.Len(t, tried.Items, 1)
		require.NotNil(t, tried.Items[0].Card, "the declined new card is named from NMI's report")
		require.Equal(t, "visa", *tried.Items[0].Card.Brand)
		require.Equal(t, "1111", *tried.Items[0].Card.Last4)
		declined.AVS = "N"
		_, again := buy(cheap.ID, 500_000, declined, "nmi-decline-zip-unmatched")
		require.Equal(t, first.ID, again.ID, "the same price pays the same session")
		require.Equal(t, billing.DeclineIncorrectZip, again.Payment.LastPaymentError.Reason, "an unmatched ZIP is named")
		// An open checkout holds nothing: the buyer and the merchant can preview
		// another price of the product.
		status, raw = nmi.request(t, http.MethodPost, "/v1/me/checkout-sessions/preview", nmi.aliceToken, billing.PreviewMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: dear.ID}}})
		require.Equal(t, http.StatusOK, status, string(raw))
		var preview billing.Preview
		require.NoError(t, json.Unmarshal(raw, &preview))
		require.Nil(t, preview.Lines[0].Refusal, "the unpaid checkout for the other price can be replaced")
		require.EqualValues(t, 23_000_000, parseUSD(t, preview.Total))
		require.NotEmpty(t, preview.PaymentOptions)
		aliceID := billing.CustomerID(uuid.MustParse(nmi.alice.ID))
		merchantPreview, err := invoke[*billing.Preview](t.Context(), nmi.alphaRemote, "PreviewInvoice", billing.PreviewParams{CustomerID: aliceID, Lines: []billing.LineParams{{PriceID: dear.ID}}})
		require.NoError(t, err)
		require.Nil(t, merchantPreview.Lines[0].Refusal, "an open checkout holds nothing")
		// Nor does an open bill the merchant made.
		extra, err := invoke[*billing.Product](t.Context(), nmi.alpha, "CreateProduct", billing.CreateProductParams{Key: "nmi-extra", DisplayName: "NMI extra", Entitlements: []string{"extra:owned"}})
		require.NoError(t, err)
		extraA, err := invoke[*billing.Price](t.Context(), nmi.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: extra.ID, Key: "nmi-extra-a", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(500_000)}})
		require.NoError(t, err)
		extraB, err := invoke[*billing.Price](t.Context(), nmi.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: extra.ID, Key: "nmi-extra-b", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(900_000)}})
		require.NoError(t, err)
		_, err = nmi.alphaRemote.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: aliceID, Lines: []billing.LineParams{{PriceID: extraA.ID}}}, openrails.WithIdempotencyKey("nmi-merchant-extra"))
		require.NoError(t, err)
		status, raw = nmi.request(t, http.MethodPost, "/v1/me/checkout-sessions/preview", nmi.aliceToken, billing.PreviewMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: extraB.ID}}})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.NoError(t, json.Unmarshal(raw, &preview))
		require.Nil(t, preview.Lines[0].Refusal, "an open bill holds nothing until its payment starts")
		// Another price, by BuyButton's two calls, then by one: each pays the
		// price chosen; the other price's checkout stays open beside it.
		_, other := buy(dear.ID, 23_000_000, declined, "nmi-other-price")
		require.NotEqual(t, first.ID, other.ID)
		require.EqualValues(t, 23_000_000, parseUSD(t, other.Total))
		replaced, err := nmi.alpha.Checkouts().Get(t.Context(), first.ID)
		require.NoError(t, err)
		require.Equal(t, billing.CheckoutSessionOpen, replaced.Status, "the unpaid session of the other price stays open")
		in := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: cheap.ID}}, ExpectedTotal: ptr(decUSD(500_000)), Reusable: ptr(false),
			Payment: &billing.PaymentParams{Token: journal.core.Tokenize(nmimock.Card{Brand: "mastercard", Last4: "5454", AVS: "Z", CVV: "M"}), BillingDetails: billedTo("US", "10001")}}
		status, raw = nmi.request(t, http.MethodPost, "/v1/me/checkout-sessions", nmi.aliceToken, in, map[string]string{"Idempotency-Key": "nmi-one-call"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		var paid billing.CheckoutSession
		require.NoError(t, json.Unmarshal(raw, &paid))
		require.Equal(t, billing.CheckoutSessionComplete, paid.Status)
		require.EqualValues(t, 500_000, parseUSD(t, paid.Total), "the customer pays the price they chose")
		require.Equal(t, "0.50", journal.core.LastSale().Amount)
		replaced, err = nmi.alpha.Checkouts().Get(t.Context(), other.ID)
		require.NoError(t, err)
		require.Equal(t, billing.CheckoutSessionOpen, replaced.Status)
		fleet := quietFleet(t, nmi.world)
		runRegistered(t, fleet, "openrails.merchant_health", 1)
		require.Empty(t, incidentsOf(t, nmi.alpha, incidents.OperationUnsettled, incidents.OperationAbandoned, ""), "a customer leaving a declined card is no incident")

	})
	t.Run("OR-J09-S05/lost-sale-answer-settles-from-the-provider", func(t *testing.T) {
		// A sale whose answer is lost waits for NMI's own record: a decline
		// there reopens the checkout for another card, and a charge NMI can't yet
		// show stays unknown as an incident's item until its receipt appears.
		nmi, journal := newNMIWorld(t)
		fleet := quietFleet(t, nmi.world)
		lost, err := invoke[*billing.Product](t.Context(), nmi.alpha, "CreateProduct", billing.CreateProductParams{Key: "nmi-lost", DisplayName: "NMI lost", Entitlements: []string{"lost:owned"}})
		require.NoError(t, err)
		lostPrice, err := invoke[*billing.Price](t.Context(), nmi.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: lost.ID, Key: "nmi-lost", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(700_000)}})
		require.NoError(t, err)
		settle := func(invoice billing.CheckoutSessionID, done func(billing.CheckoutSession) bool) billing.CheckoutSession {
			t.Helper()
			nmi.clock.Advance(6 * time.Minute)
			var current *billing.CheckoutSession
			eventually(t, func() bool {
				wakeJobs(t, fleet, "openrails.provider_operation")
				current, err = nmi.alpha.Checkouts().Get(t.Context(), invoice)
				return err == nil && done(*current)
			}, 20*time.Second, 50*time.Millisecond)
			return *current
		}
		unresolved := func(invoice billing.CheckoutSession) []billing.IncidentItem {
			t.Helper()
			_, items := unsettledSales(t, nmi.alpha, invoice.ID.String())
			return items
		}
		buy := func(price billing.PriceID, total int64, card nmimock.Card, key string) (int, billing.CheckoutSession) {
			t.Helper()
			status, raw := nmi.request(t, http.MethodPost, "/v1/me/checkout-sessions", nmi.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price}}})
			require.Contains(t, []int{http.StatusOK, http.StatusCreated}, status, string(raw))
			session := readCheckout(t, raw)
			pay := billing.PayParams{Payment: billing.PaymentParams{Token: journal.core.Tokenize(card), BillingDetails: billedTo("US", "10001")}, ExpectedTotal: decUSD(total), Reusable: ptr(false)}
			status, raw = nmi.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+session.ID.String()+"/pay", nmi.aliceToken, pay, map[string]string{"Idempotency-Key": key})
			require.Equal(t, http.StatusOK, status, string(raw))
			current, err := nmi.alpha.Checkouts().Get(t.Context(), session.ID)
			require.NoError(t, err)
			return status, *current
		}
		declined := nmimock.Card{Brand: "visa", Last4: "1111", AVS: "Z", CVV: "M", Decline: "200"}
		journal.core.DropSaleResponses(1)
		status, waiting := buy(lostPrice.ID, 700_000, declined, "nmi-lost-decline")
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, billing.CheckoutSessionOpen, waiting.Status)
		require.Nil(t, waiting.InvoiceID)
		require.Equal(t, billing.PaymentIntentProcessing, waiting.Payment.Status)
		status, raw := nmi.request(t, http.MethodPost, "/v1/me/checkout-sessions", nmi.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: lostPrice.ID}}})
		require.Equal(t, http.StatusOK, status, string(raw))
		resumed := readCheckout(t, raw)
		require.Equal(t, waiting.ID, resumed.ID)
		require.Equal(t, billing.PaymentIntentProcessing, resumed.Payment.Status)
		secondPay := billing.PayParams{ExpectedTotal: resumed.Total, Payment: billing.PaymentParams{
			Token: journal.core.Tokenize(declined), BillingDetails: billedTo("US", "10001"),
		}, Reusable: ptr(false)}
		status, raw = nmi.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+resumed.ID.String()+"/pay", nmi.aliceToken, secondPay, map[string]string{"Idempotency-Key": "while-processing"})
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"payment_in_progress"`)
		reopened := settle(waiting.ID, func(o billing.CheckoutSession) bool {
			return o.Payment.Status == billing.PaymentIntentRequiresPaymentMethod
		})
		require.NotNil(t, reopened.Payment.LastPaymentError)
		require.Equal(t, billing.DeclineGeneric, reopened.Payment.LastPaymentError.Reason)
		require.Empty(t, unresolved(waiting), "NMI's decline settles the sale; nobody has to")
		journal.core.DropSaleResponses(1)
		journal.core.HideSales(1)
		status, waiting = buy(lostPrice.ID, 700_000, nmimock.Card{Brand: "visa", Last4: "4242", AVS: "Z", CVV: "M"}, "nmi-lost-charge")
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, waiting.ID, reopened.ID, "the declined session is paid again")
		require.Equal(t, billing.CheckoutSessionOpen, waiting.Status)
		require.Equal(t, billing.PaymentIntentProcessing, waiting.Payment.Status)
		settle(waiting.ID, func(o billing.CheckoutSession) bool { return len(unresolved(o)) == 1 })
		raised, _ := unsettledSales(t, nmi.alpha, waiting.ID.String())
		require.Equal(t, "high", raised.Severity)
		require.Equal(t, billing.IncidentOpen, raised.Status)
		require.True(t, raised.NeedsPerson)
		require.Contains(t, *raised.Action, "openrails intents resolve")
		current, err := nmi.alpha.Checkouts().Get(t.Context(), waiting.ID)
		require.NoError(t, err)
		require.Equal(t, billing.CheckoutSessionOpen, current.Status)
		require.Equal(t, billing.PaymentIntentProcessing, current.Payment.Status, "a charge NMI can't show is never assumed absent")
		journal.core.Reveal()
		settle(waiting.ID, func(o billing.CheckoutSession) bool { return o.Status == billing.CheckoutSessionComplete })
		require.Empty(t, unresolved(waiting), "the receipt clears its item")
		closed := incidentsOf(t, nmi.alpha, incidents.OperationUnsettled, checkout.SaleUnresolved, billing.IncidentResolved)
		require.Len(t, closed, 1, "its last item cleared: the incident resolved")
		require.Equal(t, raised.ID, closed[0].ID)
		// An answered sale NMI has yet to index waits out the delay quietly.
		late, err := invoke[*billing.Product](t.Context(), nmi.alpha, "CreateProduct", billing.CreateProductParams{Key: "nmi-late", DisplayName: "NMI late", Entitlements: []string{"late:owned"}})
		require.NoError(t, err)
		latePrice, err := invoke[*billing.Price](t.Context(), nmi.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: late.ID, Key: "nmi-late", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(700_000)}})
		require.NoError(t, err)
		journal.core.HideSales(1)
		status, waiting = buy(latePrice.ID, 700_000, nmimock.Card{Brand: "visa", Last4: "4242", AVS: "Z", CVV: "M"}, "nmi-late-receipt")
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, billing.CheckoutSessionOpen, waiting.Status)
		require.Equal(t, billing.PaymentIntentProcessing, waiting.Payment.Status)
		wakeJobs(t, fleet, "openrails.provider_operation")
		holds(t, func() bool { return len(unresolved(waiting)) == 0 }, time.Second, 100*time.Millisecond, "no incident inside the observation delay")
		journal.core.Reveal()
		settle(waiting.ID, func(o billing.CheckoutSession) bool { return o.Status == billing.CheckoutSessionComplete })
		require.Empty(t, unresolved(waiting))
		journal.money(t, 2, 140) // neither sale is ever resent
	})
	t.Run("OR-J09-S06/partial-approval-never-pays-the-invoice", func(t *testing.T) {
		// An issuer approving part of a sale is no payment: NMI is asked to
		// settle it only in full, the checkout stays unpaid, an incident stands,
		// and the sale is never resent.
		nmi, journal := newNMIWorld(t)
		fleet := quietFleet(t, nmi.world)
		product, err := invoke[*billing.Product](t.Context(), nmi.alpha, "CreateProduct", billing.CreateProductParams{Key: "nmi-partial", DisplayName: "NMI partial", Entitlements: []string{"partial:owned"}})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), nmi.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "nmi-partial", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(700_000)}})
		require.NoError(t, err)
		customer := billing.CustomerID(uuid.MustParse(nmi.alice.ID))
		journal.core.ApprovePartially("4242", "0.30")
		status, raw := nmi.request(t, http.MethodPost, "/v1/me/checkout-sessions", nmi.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}})
		require.Contains(t, []int{http.StatusOK, http.StatusCreated}, status, string(raw))
		session := readCheckout(t, raw)
		pay := billing.PayParams{Payment: billing.PaymentParams{Token: journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", AVS: "Z", CVV: "M"}), BillingDetails: billedTo("US", "10001")}, ExpectedTotal: decUSD(700_000), Reusable: ptr(false)}
		status, raw = nmi.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+session.ID.String()+"/pay", nmi.aliceToken, pay, map[string]string{"Idempotency-Key": "nmi-partial-approval"})
		require.Equal(t, http.StatusOK, status, string(raw))
		unpaid := func() {
			t.Helper()
			current, err := nmi.alpha.Checkouts().Get(t.Context(), session.ID)
			require.NoError(t, err)
			require.Equal(t, billing.CheckoutSessionOpen, current.Status)
			require.Nil(t, current.InvoiceID)
			require.Equal(t, billing.PaymentIntentProcessing, current.Payment.Status, "a partial approval is neither a payment nor a decline")
			payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), nmi.alpha, "ListPayments", billing.PaymentListParams{CustomerID: customer})
			require.NoError(t, err)
			for _, payment := range payments.Items {
				require.NotEqual(t, billing.PaymentSucceeded, payment.Status)
			}
			access, err := nmi.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{"partial:owned"}})
			require.NoError(t, err)
			require.False(t, access.Entitlements["partial:owned"])
		}
		unpaid()
		attempts := journal.core.Attempts()
		require.Len(t, attempts, 1)
		require.Equal(t, "payment_in_full", attempts[0].Get("partial_payments"), "a partial approval must never settle by itself")
		require.Equal(t, "0.40", journal.core.LastSale().PartialBalance, "the issuer approved part of the sale")
		nmi.clock.Advance(6 * time.Minute)
		var raised []billing.IncidentItem
		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.provider_operation")
			_, raised = unsettledSales(t, nmi.alpha, session.ID.String())
			return len(raised) == 1
		}, 20*time.Second, 50*time.Millisecond)
		incident, _ := unsettledSales(t, nmi.alpha, session.ID.String())
		require.Equal(t, "high", incident.Severity)
		require.Contains(t, raised[0].Body["reason"], "approved for part of its amount")
		unpaid()
		require.Len(t, journal.core.Attempts(), 1, "the partial sale is never resent")
		journal.money(t, 0, 0) // a sale held for payment in full moves no money
	})
	t.Run("OR-J10-S02/lost-client-response-replays-original-committed-result", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		input := saleInput(t, a, p)
		origin := a.server
		wire := http.DefaultTransport.(*http.Transport).Clone()
		defer wire.CloseIdleConnections()
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			forward, err := http.NewRequestWithContext(r.Context(), r.Method, origin.URL+r.URL.RequestURI(), r.Body)
			if err != nil {
				http.Error(w, "fixture forward", 500)
				return
			}
			forward.Header = r.Header.Clone()
			response, err := wire.RoundTrip(forward)
			if err != nil {
				http.Error(w, "fixture upstream", 502)
				return
			}
			_, _ = io.Copy(io.Discard, response.Body)
			_ = response.Body.Close()
			connection, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = connection.Close()
			}
		}))
		defer proxy.Close()
		a.server = proxy
		_, _, err := a.do(t.Context(), http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "lost-client-answer"})
		a.server = origin
		require.Error(t, err, "the client must actually lose the committed answer")
		invoices, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: billing.CustomerID(uuid.MustParse(a.alice.ID))})
		require.NoError(t, err)
		require.Len(t, invoices.Items, 1)
		require.Equal(t, billing.InvoicePaid, invoices.Items[0].Status)
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "lost-client-answer"})
		require.Equal(t, http.StatusOK, status, string(raw))
		replay := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, replay.Status)
		require.Equal(t, invoices.Items[0].CheckoutSessionID, &replay.ID)
		require.Equal(t, &invoices.Items[0].ID, replay.InvoiceID)
		require.Equal(t, invoices.Items[0].Payment.PaymentID, replay.Payment.PaymentID)
		require.Len(t, p.effects(t), 1)
		require.EqualValues(t, 3000, p.effects(t)[0].Amount)
	})
}

type nmiCheckoutWire func(*http.Request) (*http.Response, error)

func (f nmiCheckoutWire) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func nmiSaleRequest(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, "/transact.php") }

// nmiCheckoutPrice is a unique product's price for alice to buy.
func nmiCheckoutPrice(t *testing.T, a *authorityWorld, key string, recurring bool) billing.PriceID {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: key, Ownership: catalog.OwnershipUnique, Entitlements: []string{key + ":owned"}})
	require.NoError(t, err)
	params := billing.CreatePriceParams{ProductID: product.ID, Key: key, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(5_000_000)}}
	if recurring {
		params.BillingIntervalMonths = ptr(1)
	}
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", params)
	require.NoError(t, err)
	return price.ID
}

// nmiCheckoutInvoice is the merchant's bill to alice for a new price: it never
// expires.
func nmiCheckoutInvoice(t *testing.T, a *authorityWorld, key string, recurring bool) billing.Invoice {
	t.Helper()
	invoice, err := a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: billing.CustomerID(uuid.MustParse(a.alice.ID)), Lines: []billing.LineParams{{PriceID: nmiCheckoutPrice(t, a, key, recurring)}}}, openrails.WithIdempotencyKey(key))
	require.NoError(t, err)
	return *invoice
}

func payNMICheckout(t *testing.T, a *authorityWorld, invoice billing.Invoice, token string, save bool) billing.Invoice {
	t.Helper()
	status, raw := a.request(t, http.MethodPost, "/v1/me/invoices/"+invoice.ID.String()+"/pay", a.aliceToken, billing.PayParams{ExpectedTotal: invoice.Total, Payment: billing.PaymentParams{Token: token, BillingDetails: billedTo("US", "10001")}, Reusable: ptr(save)}, map[string]string{"Idempotency-Key": invoice.ID.String()})
	require.Contains(t, []int{http.StatusOK, http.StatusPaymentRequired}, status, string(raw))
	current, err := a.alpha.Invoices().Get(t.Context(), invoice.ID)
	require.NoError(t, err)
	return *current
}

// payNMISession opens a checkout of price for alice and pays it with a new
// card token, answering the session as it stands after the payment.
func payNMISession(t *testing.T, a *authorityWorld, price billing.PriceID, token string, save bool, key string) billing.CheckoutSession {
	t.Helper()
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price}}})
	require.Contains(t, []int{http.StatusOK, http.StatusCreated}, status, string(raw))
	session := readCheckout(t, raw)
	status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+session.ID.String()+"/pay", a.aliceToken,
		billing.PayParams{ExpectedTotal: session.Total, Payment: billing.PaymentParams{Token: token, BillingDetails: billedTo("US", "10001")}, Reusable: ptr(save)},
		map[string]string{"Idempotency-Key": key})
	require.Equal(t, http.StatusOK, status, string(raw))
	current, err := a.alpha.Checkouts().Get(t.Context(), session.ID)
	require.NoError(t, err)
	return *current
}

func nmiCheckoutOperation(t *testing.T, a *authorityWorld, invoice billing.Invoice, verify bool) gen.BillingAction {
	t.Helper()
	return nmiCheckoutOperationFor(t, a, invoice.ID.UUID(), verify)
}

func nmiCheckoutOperationFor(t *testing.T, a *authorityWorld, payableID uuid.UUID, verify bool) gen.BillingAction {
	t.Helper()
	rt := internalengine.Graph(a.engine).Runtime
	var row gen.BillingAction
	ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
	require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
		var id uuid.UUID
		err := a.pool.QueryRow(ctx, "SELECT id FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+" WHERE merchant_id = $1 AND (payload->>'order_id'=$2 OR payload->>'checkout_session_id'=$2)", a.alpha.MerchantID().UUID(), payableID.String()).Scan(&id)
		if err != nil {
			return err
		}
		if verify {
			row, err = rt.IntentRunner().VerifyByID(ctx, id)
		} else {
			row, err = intents.NewStore(rt.DB).Get(ctx, id)
		}
		return err
	}))
	return row
}

// runVaultDiscards runs alpha's queued decline cleanups, as their worker does.
func runVaultDiscards(t *testing.T, a *authorityWorld) {
	t.Helper()
	rows, err := a.pool.Query(t.Context(), "SELECT id FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
		" WHERE merchant_id = $1 AND intent_type = 'nmi_vault_discard' AND status = 'pending'", a.alpha.MerchantID().UUID())
	require.NoError(t, err)
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	require.NoError(t, err)
	require.NotEmpty(t, ids, "a decline cleanup is queued")
	rt := internalengine.Graph(a.engine).Runtime
	for _, id := range ids {
		require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
			_, err := rt.IntentRunner().ExecuteDueByID(ctx, id)
			return err
		}))
	}
}

func testNMISaleBoundaries(t *testing.T) {
	t.Run("OR-J09-S71/gateway-refusal-reopens-the-invoice", func(t *testing.T) {
		a, p := newNMIWorld(t)
		invoice := nmiCheckoutInvoice(t, a, "refusal", false)
		invoice = payNMICheckout(t, a, invoice, "invalid-payment-token", true)
		require.Equal(t, billing.InvoiceOpen, invoice.Status)
		require.NotNil(t, invoice.Payment.LastPaymentError)
		require.Equal(t, billing.DeclineProcessingError, invoice.Payment.LastPaymentError.Reason)
		row := nmiCheckoutOperation(t, a, invoice, false)
		require.Equal(t, intents.StatusFailedTerminal, row.Status)
		var proof map[string]any
		require.NoError(t, json.Unmarshal(row.ResultEvidence, &proof))
		require.Equal(t, true, proof["request_refused"])
		require.Equal(t, true, proof["gateway_refused"])
		require.NotContains(t, proof, "declined")
		require.EqualValues(t, 300, proof["response_code"])
		require.NotEmpty(t, proof["response_text"], "the gateway's refusal evidence is retained for export")
		attempts, err := invoke[*billing.ListPage[billing.PaymentAttempt]](t.Context(), a.alpha, "ListPaymentAttempts", billing.PaymentAttemptListParams{CustomerID: billing.CustomerID(uuid.MustParse(a.alice.ID))})
		require.NoError(t, err)
		require.Empty(t, attempts.Items)
		require.Empty(t, p.core.Ledger(""))
		for _, code := range []string{"410", "411", "440", "441", "460", "461"} {
			p.core.Intercept(nmiSaleRequest, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
				response := serve()
				body, err := io.ReadAll(response.Body)
				require.NoError(t, err)
				require.NoError(t, response.Body.Close())
				fields, err := url.ParseQuery(string(body))
				require.NoError(t, err)
				if fields.Get("response") == "2" {
					fields.Set("response", "3")
				}
				response.Body = io.NopCloser(strings.NewReader(fields.Encode()))
				return response, nil
			})
			invoice := nmiCheckoutInvoice(t, a, "refusal-"+code, false)
			invoice = payNMICheckout(t, a, invoice, p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Decline: code, VaultsDeclined: true}), true)
			require.Equal(t, billing.InvoiceOpen, invoice.Status)
			reason := billing.DeclineProcessingError
			if code == "461" {
				reason = billing.DeclineBrandNotAccepted.Failure().Reason
			}
			require.Equal(t, reason, invoice.Payment.LastPaymentError.Reason)
			row := nmiCheckoutOperation(t, a, invoice, false)
			require.Equal(t, intents.StatusFailedTerminal, row.Status)
			require.NoError(t, json.Unmarshal(row.ResultEvidence, &proof))
			require.Equal(t, true, proof["request_refused"])
			require.Equal(t, true, proof["gateway_refused"])
			require.NotContains(t, proof, "declined")
			require.Equal(t, code, fmt.Sprint(proof["response_code"]))
			require.NotEmpty(t, proof["localization_id"])
			// The vault the refused sale made is a queued decline cleanup's.
			require.Len(t, p.core.Vaults(), 1)
			runVaultDiscards(t, a)
			require.Empty(t, p.core.Vaults())
		}
		for _, resolve := range []bool{false, true} {
			invoice := nmiCheckoutInvoice(t, a, fmt.Sprintf("lost-refusal-%t", resolve), false)
			p.core.DropSaleResponses(1)
			invoice = payNMICheckout(t, a, invoice, p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Decline: "410"}), false)
			require.Equal(t, billing.InvoiceOpen, invoice.Status)
			require.Equal(t, billing.PaymentIntentProcessing, invoice.Payment.Status)
			row := nmiCheckoutOperation(t, a, invoice, false)
			a.clock.Advance(intents.LostSubmissionSettle)
			if resolve {
				rt := internalengine.Graph(a.engine).Runtime
				require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
					var err error
					row, err = rt.IntentRunner().Resolve(ctx, row.ID, intents.Resolution{NotExecuted: true, Actor: "operator", Reason: "Confirmed gateway refusal"})
					return err
				}))
			} else {
				row = nmiCheckoutOperation(t, a, invoice, true)
			}
			require.Equal(t, intents.StatusFailedTerminal, row.Status)
			require.NoError(t, intents.ValidateNMISaleTerminal(row))
			proof = nil
			require.NoError(t, json.Unmarshal(row.ResultEvidence, &proof))
			require.Equal(t, true, proof["request_refused"])
			require.Equal(t, true, proof["gateway_refused"])
			require.NotContains(t, proof, "declined")
			current, err := a.alpha.Invoices().Get(t.Context(), invoice.ID)
			require.NoError(t, err)
			require.Equal(t, billing.InvoiceOpen, current.Status)
		}
		attempts, err = invoke[*billing.ListPage[billing.PaymentAttempt]](t.Context(), a.alpha, "ListPaymentAttempts", billing.PaymentAttemptListParams{CustomerID: billing.CustomerID(uuid.MustParse(a.alice.ID))})
		require.NoError(t, err)
		require.Empty(t, attempts.Items)
		require.NotEmpty(t, archiveBytes(t, a.alpha))
		p.money(t, 0, 0)
	})
	t.Run("OR-J09-S79/a-vault-nmi-answers-missing-keeps-the-card-and-raises-an-incident-naming-its-psp", func(t *testing.T) {
		a, p, _ := nmiEngineMembership(t)
		methods, err := invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), a.alpha, "ListPaymentMethods", billing.CustomerID(uuid.MustParse(a.alice.ID)), billing.PaymentMethodListParams{})
		require.NoError(t, err)
		require.Len(t, methods.Items, 1)
		methodID := methods.Items[0].ID
		vaults := p.core.Vaults()
		require.Len(t, vaults, 1)
		p.core.RemoveVault(vaults[0].ID)

		invoice := nmiCheckoutInvoice(t, a, "vanished-vault", false)
		status, raw := payMyRenewal(t, a, invoice, methodID, invoice.ID.String())
		require.Contains(t, []int{http.StatusOK, http.StatusPaymentRequired}, status, string(raw))
		current, err := a.alpha.Invoices().Get(t.Context(), invoice.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceOpen, current.Status)
		row := nmiCheckoutOperation(t, a, invoice, false)
		require.Equal(t, intents.StatusFailedTerminal, row.Status)
		var proof map[string]any
		require.NoError(t, json.Unmarshal(row.ResultEvidence, &proof))
		require.Equal(t, true, proof["gateway_refused"])
		require.EqualValues(t, 300, proof["response_code"])
		var cardStatus string
		methodTable := pgx.Identifier{a.schema, "payment_methods"}.Sanitize()
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT status FROM "+methodTable+" WHERE merchant_id = $1 AND id = $2", a.alpha.MerchantID().UUID(), methodID.UUID()).Scan(&cardStatus))
		require.Equal(t, "active", cardStatus)
		missing := incidentsOf(t, a.alpha, incidents.CardMissing, checkout.SaleVaultMissing, "")
		require.Len(t, missing, 1)
		incident := missing[0]
		require.True(t, incident.NeedsPerson)
		require.NotNil(t, incident.PSPID)
		require.Equal(t, methods.Items[0].PSPID, incident.PSPID)
		require.Contains(t, incidentItems(t, a.alpha, incident.ID), methodID.UUID().String())

		attempts := len(p.core.Attempts())
		invoice = nmiCheckoutInvoice(t, a, "still-missing-vault", false)
		status, raw = payMyRenewal(t, a, invoice, methodID, invoice.ID.String())
		require.Contains(t, []int{http.StatusOK, http.StatusPaymentRequired}, status, string(raw))
		require.NotContains(t, string(raw), `"code":"payment_method_stale"`)
		require.Greater(t, len(p.core.Attempts()), attempts, "the saved card still sends a sale")
		row = nmiCheckoutOperation(t, a, invoice, false)
		require.Equal(t, intents.StatusFailedTerminal, row.Status)
		proof = nil
		require.NoError(t, json.Unmarshal(row.ResultEvidence, &proof))
		require.Equal(t, true, proof["gateway_refused"])
		require.EqualValues(t, 300, proof["response_code"])

		p.core.PutVault(vaults[0])
		invoice = nmiCheckoutInvoice(t, a, "restored-vault", false)
		status, raw = payMyRenewal(t, a, invoice, methodID, invoice.ID.String())
		require.Equal(t, http.StatusOK, status, string(raw))
		current, err = a.alpha.Invoices().Get(t.Context(), invoice.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, current.Status)
		require.Empty(t, incidentsOf(t, a.alpha, incidents.CardMissing, checkout.SaleVaultMissing, ""))
		resolved := incidentsOf(t, a.alpha, incidents.CardMissing, checkout.SaleVaultMissing, billing.IncidentResolved)
		require.Len(t, resolved, 1)
		require.Equal(t, incident.ID, resolved[0].ID)
	})
	t.Run("OR-J09-S80/an-unconfirmed-vault-refusal-keeps-the-card", func(t *testing.T) {
		a, p, _ := nmiEngineMembership(t)
		methods, err := invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), a.alpha, "ListPaymentMethods", billing.CustomerID(uuid.MustParse(a.alice.ID)), billing.PaymentMethodListParams{})
		require.NoError(t, err)
		require.Len(t, methods.Items, 1)
		methodID := methods.Items[0].ID
		vaults := p.core.Vaults()
		require.Len(t, vaults, 1)
		reads := p.core.Reads()["v5:customers/{id}"]
		refuse := true
		p.core.Intercept(nmiSaleRequest, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
			if !refuse {
				return serve(), nil
			}
			refuse = false
			response := httptest.NewRecorder()
			_, err := response.WriteString("response=3&response_code=300&responsetext=Invalid+Customer+Vault+Id")
			require.NoError(t, err)
			return response.Result(), nil
		})
		invoice := nmiCheckoutInvoice(t, a, "existing-vault-refusal", false)
		status, raw := payMyRenewal(t, a, invoice, methodID, invoice.ID.String())
		require.Contains(t, []int{http.StatusOK, http.StatusPaymentRequired}, status, string(raw))
		current, err := a.alpha.Invoices().Get(t.Context(), invoice.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceOpen, current.Status)
		row := nmiCheckoutOperation(t, a, invoice, false)
		require.Equal(t, intents.StatusFailedTerminal, row.Status)
		var proof map[string]any
		require.NoError(t, json.Unmarshal(row.ResultEvidence, &proof))
		require.Equal(t, true, proof["gateway_refused"])
		require.EqualValues(t, 300, proof["response_code"])
		require.Greater(t, p.core.Reads()["v5:customers/{id}"], reads)
		var cardStatus string
		methodTable := pgx.Identifier{a.schema, "payment_methods"}.Sanitize()
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT status FROM "+methodTable+" WHERE merchant_id = $1 AND id = $2", a.alpha.MerchantID().UUID(), methodID.UUID()).Scan(&cardStatus))
		require.Equal(t, "active", cardStatus, "an existing vault keeps its card chargeable")

		p.core.ClearIntercepts()
		invoice = nmiCheckoutInvoice(t, a, "kept-vault", false)
		status, raw = payMyRenewal(t, a, invoice, methodID, invoice.ID.String())
		require.Equal(t, http.StatusOK, status, string(raw))
		current, err = a.alpha.Invoices().Get(t.Context(), invoice.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, current.Status)

		p.core.RemoveVault(vaults[0].ID)
		p.core.Intercept(func(r *http.Request) bool {
			return r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/customers/")
		}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
			response := httptest.NewRecorder()
			response.WriteHeader(http.StatusServiceUnavailable)
			return response.Result(), nil
		})
		invoice = nmiCheckoutInvoice(t, a, "unclear-vault", false)
		status, raw = payMyRenewal(t, a, invoice, methodID, invoice.ID.String())
		require.Contains(t, []int{http.StatusOK, http.StatusPaymentRequired}, status, string(raw))
		current, err = a.alpha.Invoices().Get(t.Context(), invoice.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceOpen, current.Status)
		row = nmiCheckoutOperation(t, a, invoice, false)
		require.Equal(t, intents.StatusFailedTerminal, row.Status)
		proof = nil
		require.NoError(t, json.Unmarshal(row.ResultEvidence, &proof))
		require.Equal(t, true, proof["gateway_refused"])
		require.EqualValues(t, 300, proof["response_code"])
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT status FROM "+methodTable+" WHERE merchant_id = $1 AND id = $2", a.alpha.MerchantID().UUID(), methodID.UUID()).Scan(&cardStatus))
		require.Equal(t, "active", cardStatus, "an unclear vault lookup never stops the card")
	})
	t.Run("OR-J09-S72/never-connected-sale-reopens-the-invoice", func(t *testing.T) {
		closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("closed server received request") }))
		target := closed.URL
		closed.Close()
		a, p := newNMIWorld(t, func(w *world) {
			original := w.deps.NMITransport
			w.deps.NMITransport = nmiCheckoutWire(func(r *http.Request) (*http.Response, error) {
				if nmiSaleRequest(r) {
					copy := r.Clone(r.Context())
					copy.URL, _ = url.Parse(target)
					return http.DefaultTransport.RoundTrip(copy)
				}
				return original.RoundTrip(r)
			})
		})
		invoice := nmiCheckoutInvoice(t, a, "unsent", false)
		invoice = payNMICheckout(t, a, invoice, p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), false)
		require.Equal(t, billing.InvoiceOpen, invoice.Status)
		row := nmiCheckoutOperation(t, a, invoice, false)
		require.Equal(t, intents.StatusFailedTerminal, row.Status)
		require.Contains(t, string(row.ResultEvidence), `"request_refused": true`)
		require.Empty(t, p.core.Attempts())
		p.money(t, 0, 0)
	})
	t.Run("OR-J09-S73/disconnected-client-keeps-the-sale-running", func(t *testing.T) {
		a, p := newNMIWorld(t)
		invoice := nmiCheckoutInvoice(t, a, "disconnected", false)
		hold := p.core.Hold(nmiSaleRequest, nmimock.HoldResponse)
		defer hold.Release()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, _, err := a.do(ctx, http.MethodPost, "/v1/me/invoices/"+invoice.ID.String()+"/pay", a.aliceToken, billing.PayParams{ExpectedTotal: invoice.Total, Payment: billing.PaymentParams{Token: p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), BillingDetails: billedTo("US", "10001")}, Reusable: ptr(false)}, map[string]string{"Idempotency-Key": "disconnect"})
			done <- err
		}()
		select {
		case <-hold.Arrived():
		case <-time.After(5 * time.Second):
			t.Fatal("sale did not arrive")
		}
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
		time.Sleep(100 * time.Millisecond)
		hold.Release()
		eventually(t, func() bool {
			current, err := a.alpha.Invoices().Get(t.Context(), invoice.ID)
			return err == nil && current.Status == billing.InvoicePaid
		}, 5*time.Second, 20*time.Millisecond)
		require.Equal(t, intents.StatusSucceeded, nmiCheckoutOperation(t, a, invoice, false).Status)
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: billing.CustomerID(uuid.MustParse(a.alice.ID))})
		require.NoError(t, err)
		require.Len(t, payments.Items, 1)
		require.Len(t, p.core.Attempts(), 1)
		p.money(t, 1, 500)
	})
	t.Run("OR-J09-S74/empty-order-stays-unresolved-past-a-day-until-operator-attests-release", func(t *testing.T) {
		a, p := newNMIWorld(t)
		first := nmiCheckoutInvoice(t, a, "released", false)
		expiring := openPurchase(t, a, nmiCheckoutPrice(t, a, "released-expiring", false), 1)
		p.core.FailRequests(nmiSaleRequest, http.StatusBadGateway, 2)
		first = payNMICheckout(t, a, first, p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), false)
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+expiring.ID.String()+"/pay", a.aliceToken,
			billing.PayParams{ExpectedTotal: expiring.Total, Payment: billing.PaymentParams{
				Token: p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), BillingDetails: billedTo("US", "10001"),
			}, Reusable: ptr(false)}, map[string]string{"Idempotency-Key": "expiring-checkout"})
		require.Equal(t, http.StatusOK, status, string(raw))
		expiring = readCheckout(t, raw)
		a.clock.Advance(23 * time.Hour)
		require.Equal(t, intents.StatusUnknownNeedsVerify, nmiCheckoutOperation(t, a, first, true).Status)
		require.Equal(t, intents.StatusUnknownNeedsVerify, nmiCheckoutOperationFor(t, a, expiring.ID.UUID(), true).Status)
		rt := internalengine.Graph(a.engine).Runtime
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		// Even past 24h, an empty order search must NOT release automatically.
		a.clock.Advance(2 * time.Hour)
		require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error { return rt.Checkouts.ExpireDue(ctx, a.clock.Now(), 100) }))
		currentCheckout, err := a.alpha.Checkouts().Get(t.Context(), expiring.ID)
		require.NoError(t, err)
		require.Equal(t, billing.CheckoutSessionOpen, currentCheckout.Status)
		require.Equal(t, billing.PaymentIntentProcessing, currentCheckout.Payment.Status)
		for _, id := range []uuid.UUID{first.ID.UUID(), expiring.ID.UUID()} {
			row := nmiCheckoutOperationFor(t, a, id, true)
			require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status, "empty order search never auto-releases past 24h")
		}
		require.Empty(t, incidentsOf(t, a.alpha, incidents.OperationUnsettled, checkout.SaleReleased, ""))
		require.Len(t, incidentsOf(t, a.alpha, incidents.OperationUnsettled, checkout.SaleUnresolved, ""), 1)

		// Operator attestation (--not-executed with actor and reason) releases them.
		for _, id := range []uuid.UUID{first.ID.UUID(), expiring.ID.UUID()} {
			row := nmiCheckoutOperationFor(t, a, id, false)
			var resolved gen.BillingAction
			require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
				var rerr error
				resolved, rerr = rt.IntentRunner().Resolve(ctx, row.ID, intents.Resolution{
					NotExecuted: true, Actor: "operator", Reason: "Confirmed empty NMI order past 24h",
				})
				return rerr
			}))
			require.Equal(t, intents.StatusFailedTerminal, resolved.Status)
			var evidence map[string]any
			require.NoError(t, json.Unmarshal(resolved.ResultEvidence, &evidence))
			require.Equal(t, true, evidence["released_unconfirmed"])
			require.NotEmpty(t, evidence["submitted_at"])
			require.NotContains(t, evidence, "not_executed")
			require.NoError(t, intents.ValidateNMISaleTerminal(resolved))
		}
		current, err := a.alpha.Invoices().Get(t.Context(), first.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceOpen, current.Status)
		require.Equal(t, billing.DeclineProcessingError, current.Payment.LastPaymentError.Reason)
		_, err = invoke[*billing.Invoice](t.Context(), a.alpha, "VoidInvoice", first.ID)
		require.NoError(t, err)
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: *first.Lines[0].PriceID}}})
		require.Contains(t, []int{http.StatusOK, http.StatusCreated}, status, string(raw))
		require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error { return rt.Checkouts.ExpireDue(ctx, a.clock.Now(), 100) }))
		currentCheckout, err = a.alpha.Checkouts().Get(t.Context(), expiring.ID)
		require.NoError(t, err)
		require.Equal(t, billing.CheckoutSessionExpired, currentCheckout.Status)
		require.Nil(t, currentCheckout.InvoiceID)
		// One incident of each problem, each sale's operation an item of it.
		released := incidentsOf(t, a.alpha, incidents.OperationUnsettled, checkout.SaleReleased, "")
		require.Len(t, released, 1)
		require.Equal(t, "high", released[0].Severity)
		require.ElementsMatch(t, []string{nmiCheckoutOperation(t, a, first, false).ID.String(), nmiCheckoutOperationFor(t, a, expiring.ID.UUID(), false).ID.String()},
			incidentItems(t, a.alpha, released[0].ID))
		require.Len(t, incidentsOf(t, a.alpha, incidents.OperationUnsettled, checkout.SaleUnresolved, billing.IncidentResolved), 1, "both releases cleared it")
		require.NotEmpty(t, archiveBytes(t, a.alpha))
		p.money(t, 0, 0)
	})
	t.Run("OR-J09-S89/late-appearing-nmi-sale-after-a-day-still-verifies-and-settles", func(t *testing.T) {
		a, p := newNMIWorld(t)
		invoice := nmiCheckoutInvoice(t, a, "late-nmi-sale", false)
		p.core.HideSales(1)
		invoice = payNMICheckout(t, a, invoice, p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), false)
		require.Equal(t, billing.InvoiceOpen, invoice.Status)
		require.Equal(t, billing.PaymentIntentProcessing, invoice.Payment.Status)

		// Past 24h while NMI still hides the sale, verification keeps it unresolved
		// rather than releasing the invoice for a second charge.
		a.clock.Advance(25 * time.Hour)
		require.Equal(t, intents.StatusUnknownNeedsVerify, nmiCheckoutOperation(t, a, invoice, true).Status)
		current, err := a.alpha.Invoices().Get(t.Context(), invoice.ID)
		require.NoError(t, err)
		require.Equal(t, billing.PaymentIntentProcessing, current.Payment.Status)
		require.Empty(t, incidentsOf(t, a.alpha, incidents.OperationUnsettled, checkout.SaleReleased, ""))

		// When the late NMI sale becomes visible, verification settles it cleanly.
		p.core.Reveal()
		require.Equal(t, intents.StatusSucceeded, nmiCheckoutOperation(t, a, invoice, true).Status)
		current, err = a.alpha.Invoices().Get(t.Context(), invoice.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, current.Status)
		paid, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: customerOf(a.alice)})
		require.NoError(t, err)
		require.Len(t, paid.Items, 1)
		p.money(t, 1, 500)
	})
	t.Run("OR-J09-S94/staff-confirm-a-hidden-nmi-checkout-sale-once-from-its-transaction", func(t *testing.T) {
		a, p := newNMIWorld(t)
		price := nmiCheckoutPrice(t, a, "confirmed", false)
		p.core.HideSales(1)
		waiting := payNMISession(t, a, price, p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), false, "confirmed-hidden")
		require.Equal(t, billing.PaymentIntentProcessing, waiting.Payment.Status)
		charged := p.core.LastSale().TransactionID
		other := payNMISession(t, a, nmiCheckoutPrice(t, a, "visible", false), p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), false, "visible-sale")
		require.Equal(t, billing.CheckoutSessionComplete, other.Status)
		unrelated := p.core.LastSale().TransactionID
		a.clock.Advance(6 * time.Minute)
		require.Equal(t, intents.StatusUnknownNeedsVerify, nmiCheckoutOperationFor(t, a, waiting.ID.UUID(), true).Status)
		found, items := unsettledSales(t, a.alpha, waiting.ID.String())
		require.Len(t, items, 1)
		require.Subset(t, items[0].Actions, []string{string(incidents.ActionConfirmSale), string(incidents.ActionReleaseSale)})
		require.Contains(t, *found.Action, "confirm_sale")
		require.Contains(t, *found.Action, "openrails intents resolve")
		require.NotContains(t, *found.Action, "cannot pay for it again")
		confirm := func(token, txn string) (int, []byte) {
			return actOn(t, a, token, found.ID, incidents.ActionConfirmSale, billing.IncidentActionParams{Items: []string{items[0].Key}, TransactionID: txn, Reason: "found it at NMI"})
		}

		// Staff without customer support's manage settle nothing.
		status, raw := confirm(consoleStaff(t, a, "config-only", billing.MerchantConfigManage), charged)
		require.Equal(t, http.StatusForbidden, status, string(raw))
		// A transaction that is not this sale's is refused, sending nothing.
		staff := consoleStaff(t, a, "sale-settler", billing.MerchantConfigManage, billing.MerchantCustomerManage)
		for _, txn := range []string{unrelated, "9999999999"} {
			status, raw = confirm(staff, txn)
			require.Equal(t, http.StatusBadRequest, status, string(raw))
			require.Contains(t, string(raw), `"code":"invalid_param"`)
		}
		require.Equal(t, intents.StatusUnknownNeedsVerify, nmiCheckoutOperationFor(t, a, waiting.ID.UUID(), false).Status)

		// Hidden from NMI's reads, even its own transaction is refused.
		status, raw = confirm(staff, charged)
		require.Equal(t, http.StatusBadRequest, status, string(raw))

		// Once NMI reads it back, submitted twice at once, the sale is booked
		// once.
		p.core.Reveal()
		var down atomic.Bool
		p.core.FailRequests(func(r *http.Request) bool { return down.Load() && strings.HasSuffix(r.URL.Path, "/query.php") }, http.StatusServiceUnavailable, 1_000_000)
		down.Store(true)
		status, raw = confirm(staff, charged)
		down.Store(false)
		require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
		require.Contains(t, string(raw), `"code":"service_unavailable"`)
		require.Equal(t, intents.StatusUnknownNeedsVerify, nmiCheckoutOperationFor(t, a, waiting.ID.UUID(), false).Status)

		statuses := make([]int, 2)
		var wg sync.WaitGroup
		for i := range statuses {
			wg.Go(func() {
				statuses[i], _, _ = a.do(t.Context(), http.MethodPost, "/v1/incidents/"+found.ID.String()+"/actions/"+string(incidents.ActionConfirmSale), staff,
					billing.IncidentActionParams{Items: []string{items[0].Key}, TransactionID: charged, Reason: "found it at NMI"})
			})
		}
		wg.Wait()
		slices.Sort(statuses)
		require.Equal(t, http.StatusOK, statuses[0], "%v", statuses)
		require.NotEqual(t, http.StatusOK, statuses[1], "%v", statuses)
		row := nmiCheckoutOperationFor(t, a, waiting.ID.UUID(), false)
		require.Equal(t, intents.StatusSucceeded, row.Status)
		var evidence map[string]any
		require.NoError(t, json.Unmarshal(row.ResultEvidence, &evidence))
		record := evidence["operator_resolution"].(map[string]any)
		require.Equal(t, "found it at NMI", record["reason"])
		require.Equal(t, charged, record["provider_reference"])
		require.NotContains(t, []any{nil, "", "unknown"}, record["actor"], "the person who confirmed it")
		current, err := a.alpha.Checkouts().Get(t.Context(), waiting.ID)
		require.NoError(t, err)
		require.Equal(t, billing.CheckoutSessionComplete, current.Status)
		access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customerOf(a.alice), Entitlements: []string{"confirmed:owned"}})
		require.NoError(t, err)
		require.True(t, access.Entitlements["confirmed:owned"])
		paid, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: customerOf(a.alice)})
		require.NoError(t, err)
		require.Len(t, paid.Items, 2, "the confirmed sale and the other purchase")
		closed := incidentsOf(t, a.alpha, incidents.OperationUnsettled, checkout.SaleUnresolved, billing.IncidentResolved)
		require.Len(t, closed, 1)
		require.NotNil(t, closed[0].ResolvedBy)
		require.Equal(t, record["actor"], *closed[0].ResolvedBy, "closed as the person's")

		// Settled, it is confirmed no more.
		status, raw = confirm(staff, charged)
		require.Equal(t, http.StatusConflict, status, string(raw))
		p.money(t, 2, 1000)
	})
	t.Run("OR-J09-S95/staff-release-an-uncharged-nmi-checkout-sale-and-the-customer-pays-again", func(t *testing.T) {
		a, p := newNMIWorld(t)
		price := nmiCheckoutPrice(t, a, "released-by-staff", false)
		p.core.FailRequests(nmiSaleRequest, http.StatusBadGateway, 1)
		waiting := payNMISession(t, a, price, p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), false, "never-charged")
		require.Equal(t, billing.PaymentIntentProcessing, waiting.Payment.Status)
		a.clock.Advance(6 * time.Minute)
		row := nmiCheckoutOperationFor(t, a, waiting.ID.UUID(), true)
		require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
		found, items := unsettledSales(t, a.alpha, waiting.ID.String())
		require.Len(t, items, 1)
		staff := consoleStaff(t, a, "sale-releaser", billing.MerchantConfigManage, billing.MerchantCustomerManage)
		release := func(params billing.IncidentActionParams) (int, []byte) {
			params.Items = []string{items[0].Key}
			return actOn(t, a, staff, found.ID, incidents.ActionReleaseSale, params)
		}
		var down, refuse atomic.Bool
		p.core.FailRequests(func(r *http.Request) bool { return down.Load() && strings.HasSuffix(r.URL.Path, "/query.php") }, http.StatusServiceUnavailable, 1_000_000)
		p.core.FailRequests(func(r *http.Request) bool { return refuse.Load() && strings.HasSuffix(r.URL.Path, "/query.php") }, http.StatusBadRequest, 1_000_000)

		// Another subject's incident offers neither action.
		refund := uuid.NewString()
		raise(t, a.world, incidentDB(t, a.world), incidents.Incident{Type: incidents.OperationUnsettled, Subject: intents.RefundUnresolved, Action: "check the refund"},
			incidents.Item{Key: refund, Body: []byte(`{}`)})
		refunds := incidentsOf(t, a.alpha, incidents.OperationUnsettled, intents.RefundUnresolved, "")
		require.Len(t, refunds, 1)
		status, raw := actOn(t, a, staff, refunds[0].ID, incidents.ActionReleaseSale, billing.IncidentActionParams{Items: []string{refund}, Reason: "not a sale"})
		require.Equal(t, http.StatusUnprocessableEntity, status, string(raw))
		require.Contains(t, string(raw), `"code":"incident_not_actionable"`)
		// It says why, and names no transaction.
		status, raw = release(billing.IncidentActionParams{})
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		status, raw = release(billing.IncidentActionParams{Reason: "NMI shows nothing", TransactionID: "1"})
		require.Equal(t, http.StatusBadRequest, status, string(raw))

		// An NMI outage answers 503; a non-transient read error stays 400.
		down.Store(true)
		status, raw = release(billing.IncidentActionParams{Reason: "NMI shows nothing under the order"})
		down.Store(false)
		require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
		require.Contains(t, string(raw), `"code":"service_unavailable"`)
		require.Equal(t, intents.StatusUnknownNeedsVerify, nmiCheckoutOperationFor(t, a, waiting.ID.UUID(), false).Status)

		refuse.Store(true)
		status, raw = release(billing.IncidentActionParams{Reason: "NMI shows nothing under the order"})
		refuse.Store(false)
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), `"code":"invalid_param"`)
		require.Equal(t, intents.StatusUnknownNeedsVerify, nmiCheckoutOperationFor(t, a, waiting.ID.UUID(), false).Status)

		status, raw = release(billing.IncidentActionParams{Reason: "NMI shows nothing under the order"})
		require.Equal(t, http.StatusOK, status, string(raw))
		row = nmiCheckoutOperationFor(t, a, waiting.ID.UUID(), false)
		require.Equal(t, intents.StatusFailedTerminal, row.Status)
		var evidence map[string]any
		require.NoError(t, json.Unmarshal(row.ResultEvidence, &evidence))
		require.Equal(t, true, evidence["released_unconfirmed"])
		record := evidence["operator_resolution"].(map[string]any)
		require.Equal(t, "NMI shows nothing under the order", record["reason"])
		require.Equal(t, true, record["not_executed"])
		require.NotContains(t, []any{nil, "", "unknown"}, record["actor"])
		closed := incidentsOf(t, a.alpha, incidents.OperationUnsettled, checkout.SaleUnresolved, billing.IncidentResolved)
		require.Len(t, closed, 1)
		require.NotNil(t, closed[0].ResolvedBy)
		require.Equal(t, record["actor"], *closed[0].ResolvedBy, "closed as the person's")

		// Released, the customer pays for the same purchase again.
		again := payNMISession(t, a, price, p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), false, "paid-after-release")
		require.Equal(t, billing.CheckoutSessionComplete, again.Status)
		access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customerOf(a.alice), Entitlements: []string{"released-by-staff:owned"}})
		require.NoError(t, err)
		require.True(t, access.Entitlements["released-by-staff:owned"])
		p.money(t, 1, 500)
	})
	t.Run("OR-J09-S75/operator-attests-an-empty-order-release", func(t *testing.T) {
		a, p := newNMIWorld(t)
		invoice := nmiCheckoutInvoice(t, a, "attested", false)
		p.core.HideSales(1)
		invoice = payNMICheckout(t, a, invoice, p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), false)
		row := nmiCheckoutOperation(t, a, invoice, false)
		rt := internalengine.Graph(a.engine).Runtime
		resolve := func(resolution intents.Resolution) error {
			return rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
				resolved, err := rt.IntentRunner().Resolve(ctx, row.ID, resolution)
				if err == nil {
					row = resolved
				}
				return err
			})
		}
		resolution := intents.Resolution{NotExecuted: true, Actor: "operator", Reason: "Checked the empty order and accept the risk of late money"}
		p.core.Reveal()
		require.Error(t, resolve(resolution))
		p.core.QueryUnavailable(true)
		require.Error(t, resolve(resolution))
		p.core.QueryUnavailable(false)
		p.core.EditSale(p.core.LastSale().TransactionID, func(s *nmimock.Sale) { s.Hidden = true })
		require.Error(t, resolve(intents.Resolution{NotExecuted: true, Reason: "missing actor"}))
		require.NoError(t, resolve(resolution))
		require.Equal(t, intents.StatusFailedTerminal, row.Status)
		var evidence map[string]any
		require.NoError(t, json.Unmarshal(row.ResultEvidence, &evidence))
		require.Equal(t, true, evidence["released_unconfirmed"])
		require.Equal(t, "operator", evidence["operator_resolution"].(map[string]any)["actor"])
		current, err := a.alpha.Invoices().Get(t.Context(), invoice.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceOpen, current.Status)
		require.True(t, errors.Is(resolve(intents.Resolution{ProviderReference: p.core.LastSale().TransactionID, Actor: "operator", Reason: "late receipt"}), intents.ErrResolutionNotUnknown))
		p.money(t, 1, 500)

		paid := nmiCheckoutInvoice(t, a, "retained", false)
		p.core.FailRequests(func(r *http.Request) bool {
			return r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/customers/")
		}, http.StatusServiceUnavailable, 1)
		paid = payNMICheckout(t, a, paid, p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "5454"}), true)
		require.Equal(t, billing.InvoicePaid, paid.Status)
		row = nmiCheckoutOperation(t, a, paid, false)
		require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
		_, retained, err := intents.LoadCollectedReceipt(row)
		require.NoError(t, err)
		require.True(t, retained)
		before := append([]byte(nil), row.ResultEvidence...)
		p.core.EditSale(p.core.LastSale().TransactionID, func(s *nmimock.Sale) { s.Hidden = true })
		require.ErrorIs(t, resolve(resolution), intents.ErrResolutionRejected)
		row = nmiCheckoutOperation(t, a, paid, false)
		require.JSONEq(t, string(before), string(row.ResultEvidence))
		require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
		a.clock.Advance(6 * time.Minute)
		require.Equal(t, intents.StatusSucceeded, nmiCheckoutOperation(t, a, paid, true).Status)
		p.money(t, 2, 1000)
	})
	t.Run("OR-J09-S76/vault-read-failure-keeps-paid-access-and-retries-storage", func(t *testing.T) {
		for _, recurring := range []bool{false, true} {
			a, p := newNMIWorld(t)
			invoice := nmiCheckoutInvoice(t, a, "card-storage", recurring)
			storageDown := true
			p.core.Intercept(func(r *http.Request) bool {
				return r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/customers/")
			}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
				if !storageDown {
					return serve(), nil
				}
				response := httptest.NewRecorder()
				response.WriteHeader(http.StatusServiceUnavailable)
				return response.Result(), nil
			})
			invoice = payNMICheckout(t, a, invoice, p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), true)
			require.Equal(t, billing.InvoicePaid, invoice.Status)
			require.Nil(t, invoice.Payment.PaymentMethodID)
			require.Equal(t, intents.StatusUnknownNeedsVerify, nmiCheckoutOperation(t, a, invoice, false).Status)
			customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
			access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{"card-storage:owned"}})
			require.NoError(t, err)
			require.True(t, access.Entitlements["card-storage:owned"])
			notSaved := incidentsOf(t, a.alpha, incidents.CardMissing, checkout.SaleCardNotSaved, "")
			require.Len(t, notSaved, 1)
			incident := notSaved[0]
			require.Equal(t, customer.UUID().String(), incident.Evidence["customer_id"])
			if recurring {
				require.NotEmpty(t, incident.Evidence["subscription_id"])
			}
			a.clock.Advance(6 * time.Minute)
			require.Equal(t, intents.StatusUnknownNeedsVerify, nmiCheckoutOperation(t, a, invoice, true).Status)
			again := incidentsOf(t, a.alpha, incidents.CardMissing, checkout.SaleCardNotSaved, "")
			require.Len(t, again, 1)
			require.Equal(t, incident.ID, again[0].ID)
			storageDown = false
			a.clock.Advance(6 * time.Minute)
			require.Equal(t, intents.StatusSucceeded, nmiCheckoutOperation(t, a, invoice, true).Status)
			require.Equal(t, intents.StatusSucceeded, nmiCheckoutOperation(t, a, invoice, true).Status)
			payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: customer})
			require.NoError(t, err)
			require.Len(t, payments.Items, 1)
			require.Len(t, p.core.Attempts(), 1)
			methods, err := invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), a.alpha, "ListPaymentMethods", customer, billing.PaymentMethodListParams{})
			require.NoError(t, err)
			require.Len(t, methods.Items, 1)
			require.True(t, methods.Items[0].Reusable)
			status, raw := a.request(t, http.MethodGet, "/v1/me/payment-methods", a.aliceToken, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			var options billing.ListPage[billing.PaymentMethod]
			require.NoError(t, json.Unmarshal(raw, &options))
			require.Len(t, options.Items, 1)
			require.Equal(t, methods.Items[0].ID, options.Items[0].ID)
			require.True(t, options.Items[0].Reusable)
			var onFile []billing.Mandate
			for _, mandate := range methods.Items[0].Mandates {
				if mandate.Kind == billing.MandateCardOnFile {
					onFile = append(onFile, mandate)
				}
			}
			require.Len(t, onFile, 1)
			require.Equal(t, billing.MandateActive, onFile[0].Status)
			next := nmiCheckoutInvoice(t, a, "after-storage", false)
			require.NotEmpty(t, next.PaymentOptions)
			require.Contains(t, next.PaymentOptions[0].Accepts, "saved_card")
			current, err := a.alpha.Invoices().Get(t.Context(), invoice.ID)
			require.NoError(t, err)
			require.Equal(t, &methods.Items[0].ID, current.Payment.PaymentMethodID)
			resolved := incidentsOf(t, a.alpha, incidents.CardMissing, checkout.SaleCardNotSaved, billing.IncidentResolved)
			require.Len(t, resolved, 1)
			require.Equal(t, incident.ID, resolved[0].ID)
			if recurring {
				subID, err := billing.ParseSubscriptionID(incident.Evidence["subscription_id"].(string))
				require.NoError(t, err)
				sub, err := a.alpha.Subscriptions().Get(t.Context(), subID)
				require.NoError(t, err)
				require.Equal(t, methods.Items[0].ID, chargedCard(t, a, sub), "the stored card pays its subscription")
			}
			status, raw = a.request(t, http.MethodPatch, "/v1/me/payment-methods/"+methods.Items[0].ID.String(), a.aliceToken, billing.UpdatePaymentMethodParams{Reusable: ptr(false)})
			require.Equal(t, http.StatusOK, status, string(raw))
			rt := internalengine.Graph(a.engine).Runtime
			require.NoError(t, rt.DB.MerchantTx(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context, tx pgx.Tx) error {
				d := rt.DB.NewWithPgxTx(tx)
				if _, err := d.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: a.alpha.MerchantID().UUID(), ID: customer.UUID()}); err != nil {
					return err
				}
				_, err := rt.Invoices.Paid(ctx, d, invoice.ID.UUID(), invoices.Charge{PaymentID: invoice.Payment.PaymentID.UUID(), PaymentMethodID: methods.Items[0].ID.UUID(),
					PSPID: methods.Items[0].PSPID.UUID(), Rail: "nmi", Amount: parseUSD(t, invoice.Total), Currency: string(invoice.Currency), StoringRef: p.core.LastSale().TransactionID, Reuse: true})
				return err
			}))
			methods, err = invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), a.alpha, "ListPaymentMethods", customer, billing.PaymentMethodListParams{})
			require.NoError(t, err)
			require.Len(t, methods.Items, 1)
			require.False(t, methods.Items[0].Reusable)
			require.Len(t, methods.Items[0].Mandates, len(options.Items[0].Mandates))
			p.money(t, 1, 500)
		}
	})
	t.Run("OR-J09-S91/an-approved-sale-is-booked-from-nmis-answer-while-its-query-api-is-down", func(t *testing.T) {
		// NMI's answer approving the exact sale (response 1, code 100, its
		// transaction id, no partial amount) books it at once: the customer has
		// access while NMI's Query API is down, and the read-back confirms it
		// once the Query API answers. Nothing is resent.
		a, p := newNMIWorld(t)
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		price := nmiCheckoutPrice(t, a, "booked-from-answer", false)
		p.core.QueryUnavailable(true)
		session := payNMISession(t, a, price, p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), true, "booked-from-answer")
		require.Equal(t, billing.CheckoutSessionComplete, session.Status)
		require.Equal(t, billing.PaymentIntentSucceeded, session.Payment.Status)
		access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{"booked-from-answer:owned"}})
		require.NoError(t, err)
		require.True(t, access.Entitlements["booked-from-answer:owned"])
		methods, err := invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), a.alpha, "ListPaymentMethods", customer, billing.PaymentMethodListParams{})
		require.NoError(t, err)
		require.Len(t, methods.Items, 1, "the new card is saved from its vault")
		require.Equal(t, intents.StatusUnknownNeedsVerify, nmiCheckoutOperationFor(t, a, session.ID.UUID(), false).Status, "the read-back is still to run")
		a.clock.Advance(6 * time.Minute)
		require.Equal(t, intents.StatusUnknownNeedsVerify, nmiCheckoutOperationFor(t, a, session.ID.UUID(), true).Status, "no read-back while the Query API is down")
		p.core.QueryUnavailable(false)
		a.clock.Advance(6 * time.Minute)
		require.Equal(t, intents.StatusSucceeded, nmiCheckoutOperationFor(t, a, session.ID.UUID(), true).Status)
		require.Empty(t, incidentsOf(t, a.alpha, incidents.OperationUnsettled, "", ""), "a confirmed sale raises nothing")
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Len(t, payments.Items, 1)
		require.Len(t, p.core.Attempts(), 1, "the sale is never resent")
		p.money(t, 1, 500)
	})
	t.Run("OR-J09-S92/an-unclear-answer-with-the-query-api-down-stays-processing", func(t *testing.T) {
		// A sale whose answer is lost is not booked: with the Query API down it
		// stays processing, and settles from NMI's record once it answers.
		a, p := newNMIWorld(t)
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		price := nmiCheckoutPrice(t, a, "unclear-answer", false)
		p.core.QueryUnavailable(true)
		p.core.DropSaleResponses(1)
		session := payNMISession(t, a, price, p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), false, "unclear-answer")
		unbooked := func() {
			t.Helper()
			current, err := a.alpha.Checkouts().Get(t.Context(), session.ID)
			require.NoError(t, err)
			require.Equal(t, billing.CheckoutSessionOpen, current.Status)
			require.Equal(t, billing.PaymentIntentProcessing, current.Payment.Status)
			access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{"unclear-answer:owned"}})
			require.NoError(t, err)
			require.False(t, access.Entitlements["unclear-answer:owned"])
		}
		unbooked()
		a.clock.Advance(6 * time.Minute)
		require.Equal(t, intents.StatusUnknownNeedsVerify, nmiCheckoutOperationFor(t, a, session.ID.UUID(), true).Status)
		unbooked()
		p.core.QueryUnavailable(false)
		a.clock.Advance(6 * time.Minute)
		require.Equal(t, intents.StatusSucceeded, nmiCheckoutOperationFor(t, a, session.ID.UUID(), true).Status)
		current, err := a.alpha.Checkouts().Get(t.Context(), session.ID)
		require.NoError(t, err)
		require.Equal(t, billing.CheckoutSessionComplete, current.Status)
		require.Len(t, p.core.Attempts(), 1, "the sale is never resent")
		p.money(t, 1, 500)
	})
	t.Run("OR-J09-S93/a-booked-sale-nmi-does-not-show-raises-an-incident", func(t *testing.T) {
		// A sale booked from NMI's approval stays booked when the read-back
		// later finds no such sale, or a sale of other terms: staff get an
		// incident naming it, and the operation finishes.
		a, p := newNMIWorld(t)
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		booked := func(key string, change func(*nmimock.Sale)) billing.CheckoutSession {
			t.Helper()
			price := nmiCheckoutPrice(t, a, key, false)
			session := payNMISession(t, a, price, p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), true, key)
			require.Equal(t, billing.CheckoutSessionComplete, session.Status)
			p.core.EditSale(p.core.LastSale().TransactionID, change)
			a.clock.Advance(6 * time.Minute)
			require.Equal(t, intents.StatusSucceeded, nmiCheckoutOperationFor(t, a, session.ID.UUID(), true).Status, "a checked sale stops verifying")
			current, err := a.alpha.Checkouts().Get(t.Context(), session.ID)
			require.NoError(t, err)
			require.Equal(t, billing.CheckoutSessionComplete, current.Status, "the booking stands for staff to decide")
			access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{key + ":owned"}})
			require.NoError(t, err)
			require.True(t, access.Entitlements[key+":owned"])
			return session
		}
		missing := booked("booked-missing", func(s *nmimock.Sale) { s.Hidden = true })
		other := booked("booked-other-terms", func(s *nmimock.Sale) { s.Amount = "4.00" })
		raised := incidentsOf(t, a.alpha, incidents.OperationUnsettled, checkout.SaleUnconfirmed, "")
		require.Len(t, raised, 1)
		require.Equal(t, "high", raised[0].Severity)
		require.True(t, raised[0].NeedsPerson)
		page, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), a.alpha, "ListIncidentItems", raised[0].ID, billing.IncidentItemListParams{PageRequest: billing.PageRequest{Limit: 100}})
		require.NoError(t, err)
		require.Len(t, page.Items, 2)
		var sessions []any
		for _, item := range page.Items {
			sessions = append(sessions, item.Body["checkout_session_id"])
		}
		require.ElementsMatch(t, []any{missing.ID.String(), other.ID.String()}, sessions)
		require.Len(t, p.core.Attempts(), 2, "neither sale is resent")
	})
	t.Run("OR-J09-S77/sub-cent-card-total-is-refused-before-any-charge", func(t *testing.T) {
		a, p := newNMIWorld(t)
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "sub-cent", DisplayName: "Sub-cent", Ownership: catalog.OwnershipUnique})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "sub-cent", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(999)}})
		require.NoError(t, err)
		invoice, err := a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: billing.CustomerID(uuid.MustParse(a.alice.ID)), Lines: []billing.LineParams{{PriceID: price.ID}}}, openrails.WithIdempotencyKey("sub-cent"))
		require.NoError(t, err)
		require.EqualValues(t, 999, parseUSD(t, invoice.Total))
		status, raw := a.request(t, http.MethodPost, "/v1/me/invoices/"+invoice.ID.String()+"/pay", a.aliceToken, billing.PayParams{ExpectedTotal: invoice.Total, Payment: billing.PaymentParams{Token: p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), BillingDetails: billedTo("US", "10001")}, Reusable: ptr(false)}, map[string]string{"Idempotency-Key": invoice.ID.String()})
		require.Equal(t, http.StatusUnprocessableEntity, status, string(raw))
		require.Contains(t, string(raw), `"code":"payment_option_unavailable"`)
		current, err := a.alpha.Invoices().Get(t.Context(), invoice.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceOpen, current.Status)
		var id uuid.UUID
		err = a.pool.QueryRow(t.Context(), "SELECT id FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+" WHERE payload->>'order_id'=$1", invoice.ID.UUID().String()).Scan(&id)
		require.ErrorIs(t, err, pgx.ErrNoRows)
		require.Empty(t, p.core.Attempts())
		p.money(t, 0, 0)

		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.bobToken, billing.CreateMyCheckoutSessionParams{
			Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(decUSD(999)),
			Payment: &billing.PaymentParams{Token: p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), BillingDetails: billedTo("US", "10001")}, Reusable: ptr(false),
		}, map[string]string{"Idempotency-Key": "sub-cent-buy"})
		require.Equal(t, http.StatusUnprocessableEntity, status, string(raw))
		require.Contains(t, string(raw), `"code":"payment_option_unavailable"`)
		bobs, err := invoke[*billing.ListPage[billing.CheckoutSession]](t.Context(), a.alpha, "ListCheckoutSessions", billing.CheckoutSessionListParams{CustomerID: billing.CustomerID(uuid.MustParse(a.bob.ID))})
		require.NoError(t, err)
		require.Empty(t, bobs.Items)
		require.Empty(t, p.core.Attempts())

		whole, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "whole", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(1_000_000)}})
		require.NoError(t, err)
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.bobToken, billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: whole.ID}}}, nil)
		require.Equal(t, http.StatusCreated, status, string(raw))
		var held billing.CheckoutSession
		require.NoError(t, json.Unmarshal(raw, &held))
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.bobToken, billing.CreateMyCheckoutSessionParams{
			Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(decUSD(999)),
			Payment: &billing.PaymentParams{Token: p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), BillingDetails: billedTo("US", "10001")}, Reusable: ptr(false),
		}, map[string]string{"Idempotency-Key": "sub-cent-buy-held"})
		require.Equal(t, http.StatusUnprocessableEntity, status, string(raw))
		require.Contains(t, string(raw), `"code":"payment_option_unavailable"`)
		bobs, err = invoke[*billing.ListPage[billing.CheckoutSession]](t.Context(), a.alpha, "ListCheckoutSessions", billing.CheckoutSessionListParams{CustomerID: billing.CustomerID(uuid.MustParse(a.bob.ID))})
		require.NoError(t, err)
		require.Len(t, bobs.Items, 1)
		require.Equal(t, held.ID, bobs.Items[0].ID)
		require.Equal(t, billing.CheckoutSessionOpen, bobs.Items[0].Status)
		require.Empty(t, p.core.Attempts())
	})
	t.Run("OR-J09-S78/sub-cent-hosted-checkout-is-refused-before-any-session", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "sub-cent", DisplayName: "Sub-cent", Ownership: catalog.OwnershipUnique})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "sub-cent", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(999)}})
		require.NoError(t, err)
		invoice, err := a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: billing.CustomerID(uuid.MustParse(a.alice.ID)), Lines: []billing.LineParams{{PriceID: price.ID}}}, openrails.WithIdempotencyKey("sub-cent"))
		require.NoError(t, err)
		require.EqualValues(t, 999, parseUSD(t, invoice.Total))
		status, raw := a.request(t, http.MethodPost, "/v1/me/invoices/"+invoice.ID.String()+"/pay", a.aliceToken, billing.PayParams{ExpectedTotal: invoice.Total, Payment: billing.PaymentParams{ReturnURL: alphaSite + "/paid"}}, map[string]string{"Idempotency-Key": invoice.ID.String()})
		require.Equal(t, http.StatusUnprocessableEntity, status, string(raw))
		require.Contains(t, string(raw), `"code":"payment_option_unavailable"`)
		current, err := a.alpha.Invoices().Get(t.Context(), invoice.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceOpen, current.Status)
		require.Empty(t, p.core.CheckoutSessions())
	})
}

// unsettledSales is the open operation.unsettled incident of sales NMI
// cannot settle, and its open items whose body names payable (a checkout
// session or invoice id).
func unsettledSales(t *testing.T, client *openrails.Client, payable string) (billing.Incident, []billing.IncidentItem) {
	t.Helper()
	for _, f := range incidentsOf(t, client, incidents.OperationUnsettled, checkout.SaleUnresolved, "") {
		page, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), client, "ListIncidentItems", f.ID, billing.IncidentItemListParams{PageRequest: billing.PageRequest{Limit: 100}})
		require.NoError(t, err)
		var out []billing.IncidentItem
		for _, item := range page.Items {
			if item.Body["checkout_session_id"] == payable || item.Body["invoice_id"] == payable {
				out = append(out, item)
			}
		}
		return f, out
	}
	return billing.Incident{}, nil
}
