//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/solanafake"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/stretchr/testify/require"
)

// Each scenario acts just past an expiry with no expiry pass run, and gets
// the outcome the pass would have left.

func myCheckoutSession(t *testing.T, a *authorityWorld, id billing.CheckoutSessionID) billing.CheckoutSession {
	t.Helper()
	status, raw := a.request(t, http.MethodGet, "/v1/me/checkout-sessions/"+id.String(), a.aliceToken, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	return readCheckout(t, raw)
}

func confirmMyCheckoutSession(t *testing.T, a *authorityWorld, id billing.CheckoutSessionID) billing.CheckoutSession {
	t.Helper()
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+id.String()+"/confirm", a.aliceToken, billing.ConfirmParams{})
	require.Equal(t, http.StatusOK, status, string(raw))
	return readCheckout(t, raw)
}

func expiredAsThePassLeavesIt(t *testing.T, session billing.CheckoutSession) {
	t.Helper()
	require.Equal(t, billing.CheckoutSessionExpired, session.Status)
	require.Equal(t, billing.PaymentIntentRequiresPaymentMethod, session.Payment.Status)
	require.Nil(t, session.Payment.NextAction)
	require.Empty(t, session.PaymentOptions)
	require.Nil(t, session.InvoiceID)
	require.NotNil(t, session.ExpiredAt)
	require.True(t, session.ExpiredAt.Equal(session.ExpiresAt), "expired at its expiry, before the pass writes it")
}

func uniqueSale(t *testing.T, a *authorityWorld, key string) billing.PriceID {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: "Unique " + key, Ownership: catalog.OwnershipUnique, Entitlements: []string{key + ":owned"}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: key, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(5_000_000)}})
	require.NoError(t, err)
	return price.ID
}

func TestInvoiceExpiryClock(t *testing.T) {
	t.Run("OR-J37-S70/transfer-after-invoice-expiry-goes-to-review-before-the-pass", func(t *testing.T) {
		s := newSolanaWorld(t, false, solanaFixtureOptions{manualFleet: true})
		quietFleet(t, s.world)
		product, err := invoke[*billing.Product](t.Context(), s.alpha, "CreateProduct", billing.CreateProductParams{Key: "chain-expiring", DisplayName: "Chain purchase", Ownership: catalog.OwnershipUnique, Entitlements: []string{"chain:paid"}})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), s.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), SellVia: []catalog.SellVia{catalog.SellViaSolana}}})
		require.NoError(t, err)
		customer := billing.CustomerID(uuid.MustParse(s.alice.ID))
		created := openPurchase(t, s.authorityWorld, price.ID, 1)
		// Quoted ten minutes before the purchase expires: the quote and its late
		// window outlive it.
		s.clock.advanceTo(created.ExpiresAt.Add(-10 * time.Minute))
		pay := billing.PayParams{ExpectedTotal: decUSD(10_000_000), Payment: billing.PaymentParams{TokenSymbol: "USDC"}}
		status, raw := s.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+created.ID.String()+"/pay", s.aliceToken, pay, map[string]string{"Idempotency-Key": "solana-expiring-pay"})
		require.Equal(t, http.StatusOK, status, string(raw))
		waiting := readCheckout(t, raw)
		require.NotNil(t, waiting.Payment.NextAction)
		require.Equal(t, "solana_pay", waiting.Payment.NextAction.Type)
		prepared := s.walletPayable(t, "/v1/checkout-sessions/"+waiting.ID.String()+"/solana-pay")
		s.clock.Advance(11 * time.Minute)
		// Past the cutoff, before the expiry pass, the merchant grants the
		// product: the late transfer finds it owned and fulfils nothing.
		_, err = s.alpha.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{CustomerID: customer, ProductID: product.ID, Reason: billing.GrantReasonComp}}, openrails.WithIdempotencyKey("grant-before-late-transfer"))
		require.NoError(t, err)
		sig, err := s.node.Pay(solanafake.Transfer{Payer: s.payer.PublicKey(), Recipient: s.treasury.PublicKey().String(), Mint: solanafake.DevnetUSDCMint, Amount: 10_000_000,
			Reference: waiting.Payment.NextAction.Payload["reference"], BlockTime: s.clock.Now(), Memo: solanaMemo(t, prepared)})
		require.NoError(t, err)
		var review *billing.IncidentItem
		eventually(t, func() bool {
			s.clock.Advance(time.Second)
			for _, f := range incidentsOf(t, s.alpha, incidents.ChargeUnexpected, incidents.ChargeLateCheckout, "") {
				items, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), s.alpha, "ListIncidentItems", f.ID, billing.IncidentItemListParams{PageRequest: billing.PageRequest{Limit: 100}})
				require.NoError(t, err)
				for i, item := range items.Items {
					if item.Body["transaction_id"] == sig {
						review = &items.Items[i]
					}
				}
			}
			return review != nil
		}, 20*time.Second, 100*time.Millisecond, "the poller must settle the landed transfer")
		require.Equal(t, created.ID.UUID().String(), review.Body["checkout_session_id"])
		expired, err := s.alpha.Checkouts().Get(t.Context(), created.ID)
		require.NoError(t, err)
		require.Equal(t, billing.CheckoutSessionExpired, expired.Status)
		require.Nil(t, expired.InvoiceID)
		require.NotNil(t, expired.Payment.PaymentID)
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), s.alpha, "ListPayments", billing.PaymentListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Len(t, payments.Items, 1)
		require.Equal(t, *expired.Payment.PaymentID, payments.Items[0].ID)
		require.Equal(t, &expired.ID, payments.Items[0].CheckoutSessionID)
		require.Nil(t, payments.Items[0].InvoiceID, "the late payment is held on the expired session")
		require.Equal(t, 1, windows(t, s.authorityWorld, product.ID), "the grant alone: the late transfer delivered nothing")
		events, err := invoke[*billing.EventPage](t.Context(), s.alpha, "ListEvents", billing.EventListParams{Types: []string{"checkout.session.completed", "invoice.paid"}, Limit: 100})
		require.NoError(t, err)
		require.Empty(t, events.Data)
	})

	t.Run("OR-J09-S70/challenge-and-hosted-confirm-after-expiry-close-the-invoice-before-the-pass", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		quietFleet(t, a.world)
		p.core.SendWebhooksTo(a.server.URL+"/v1/webhooks/stripe/acct_e2e", "whsec_critical_fixture")
		input := saleInput(t, a, p)
		p.core.SetDecline("4242", "auth")
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "challenged-expiring"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		challenged := readCheckout(t, raw)
		require.NotNil(t, challenged.Payment.NextAction)
		hostedInput := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: input.Lines[0].PriceID, Quantity: ptr(2)}}, ExpectedTotal: ptr(decUSD(60_000_000)),
			Payment: &billing.PaymentParams{ReturnURL: alphaSite + "/paid"}}
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, hostedInput, map[string]string{"Idempotency-Key": "hosted-expiring"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		hosted := readCheckout(t, raw)
		require.NotNil(t, hosted.Payment.NextAction)
		require.Equal(t, "redirect_to_url", hosted.Payment.NextAction.Type)
		hostedInput.Lines[0].Quantity = ptr(3)
		hostedInput.ExpectedTotal = ptr(decUSD(90_000_000))
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, hostedInput, map[string]string{"Idempotency-Key": "hosted-paid-late"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		paidLate := readCheckout(t, raw)
		require.Len(t, p.core.CheckoutSessions(), 2)
		providerSession := func(checkout billing.CheckoutSession) map[string]any {
			id := strings.TrimPrefix(*checkout.Payment.NextAction.URL, stripemock.CheckoutURL)
			for _, s := range p.core.CheckoutSessions() {
				if s["id"] == id {
					return s
				}
			}
			t.Fatalf("no Checkout Session %s", id)
			return nil
		}
		a.clock.Advance(invoiceTTL)

		// Confirm at the cutoff closes the checkout and abandons its challenge.
		expiredAsThePassLeavesIt(t, confirmMyCheckoutSession(t, a, challenged.ID))
		// The hosted return also closes Stripe's page before the pass.
		expiredAsThePassLeavesIt(t, confirmMyCheckoutSession(t, a, hosted.ID))
		require.Equal(t, "expired", providerSession(hosted)["status"])
		require.Empty(t, p.effects(t))

		// A late charge on the still-buyable checkout completes it and issues its invoice.
		_, err := p.core.CompleteCheckoutSession(t.Context(), providerSession(paidLate)["id"].(string))
		require.NoError(t, err)
		var settled *billing.CheckoutSession
		eventually(t, func() bool {
			settled, err = a.alpha.Checkouts().Get(t.Context(), paidLate.ID)
			return err == nil && settled.Status == billing.CheckoutSessionComplete
		}, 20*time.Second, 50*time.Millisecond)
		require.NotNil(t, settled.ExpiredAt)
		require.True(t, settled.ExpiredAt.Equal(settled.ExpiresAt))
		require.NotNil(t, settled.InvoiceID)
		invoice, err := a.alpha.Invoices().Get(t.Context(), *settled.InvoiceID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, invoice.Status)
		require.Equal(t, &settled.ID, invoice.CheckoutSessionID)
		require.NotNil(t, settled.Payment.PaymentID)
		payment, err := a.alpha.Payments().Get(t.Context(), *settled.Payment.PaymentID)
		require.NoError(t, err)
		require.Equal(t, billing.PaymentSucceeded, payment.Status)
		require.Equal(t, decUSD(90_000_000), payment.Amount)
		require.Equal(t, settled.InvoiceID, payment.InvoiceID)
		events, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{Types: []string{"checkout.session.expired", "invoice.paid", "checkout.session.completed"}, Limit: 100})
		require.NoError(t, err)
		var trail []string
		for _, e := range events.Data {
			if e.Subject.ID == paidLate.ID.String() || e.Subject.ID == invoice.ID.String() {
				trail = append(trail, e.Type)
			}
		}
		require.Equal(t, []string{"checkout.session.expired", "invoice.paid", "checkout.session.completed"}, trail)
	})

	t.Run("OR-J08-S70/an-open-checkout-holds-nothing-before-or-after-its-expiry", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		forMerchant, forCart := uniqueSale(t, a, "lapsed-merchant"), uniqueSale(t, a, "lapsed-cart")
		var lapsed []billing.CheckoutSessionID
		for _, price := range []billing.PriceID{forMerchant, forCart} {
			status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price}}})
			require.Equal(t, http.StatusCreated, status, string(raw))
			lapsed = append(lapsed, readCheckout(t, raw).ID)
		}
		whileOpen, err := a.alphaRemote.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: customer, Lines: []billing.LineParams{{PriceID: forMerchant}}}, openrails.WithIdempotencyKey("while-open"))
		require.NoError(t, err, "before its expiry an open checkout holds nothing")
		require.Equal(t, billing.InvoiceOpen, whileOpen.Status)
		a.clock.Advance(invoiceTTL)

		preview, err := invoke[*billing.Preview](t.Context(), a.alpha, "PreviewInvoice", billing.PreviewParams{CustomerID: customer, Lines: []billing.LineParams{{PriceID: forMerchant}, {PriceID: forCart}}})
		require.NoError(t, err)
		for _, line := range preview.Lines {
			require.Nil(t, line.Refusal)
		}
		merchantInvoice, err := a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: customer, Lines: []billing.LineParams{{PriceID: forMerchant}}}, openrails.WithIdempotencyKey("after-expiry"))
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceOpen, merchantInvoice.Status)
		draft := setDraftLine(t, a, a.aliceToken, forCart, nil)
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{DraftID: draft.ID, ExpectedRevision: &draft.Revision})
		require.Equal(t, http.StatusCreated, status, string(raw))
		cartSession := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionOpen, cartSession.Status)
		require.Nil(t, cartSession.InvoiceID)
		for _, id := range lapsed {
			session, err := a.alpha.Checkouts().Get(t.Context(), id)
			require.NoError(t, err)
			expiredAsThePassLeavesIt(t, *session)
		}
		open, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer, Status: billing.InvoiceOpen})
		require.NoError(t, err)
		require.Len(t, open.Items, 2, "an open bill holds nothing either")
		require.ElementsMatch(t, []billing.InvoiceID{whileOpen.ID, merchantInvoice.ID}, []billing.InvoiceID{open.Items[0].ID, open.Items[1].ID})
		sessions, err := invoke[*billing.ListPage[billing.CheckoutSession]](t.Context(), a.alpha, "ListCheckoutSessions", billing.CheckoutSessionListParams{CustomerID: customer, Status: billing.CheckoutSessionOpen})
		require.NoError(t, err)
		require.Len(t, sessions.Items, 1)
		require.Equal(t, cartSession.ID, sessions.Items[0].ID)
	})

	t.Run("OR-J08-S71/expired-open-invoice-reads-expired-everywhere-before-the-pass", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		input := saleInput(t, a, p)
		p.core.SetDecline("4242", "auth")
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "challenged-read"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		created := readCheckout(t, raw)
		live := myCheckoutSession(t, a, created.ID)
		require.Equal(t, billing.CheckoutSessionOpen, live.Status)
		require.NotNil(t, live.Payment.NextAction)
		require.NotEmpty(t, live.PaymentOptions)
		a.clock.Advance(invoiceTTL)

		expiredAsThePassLeavesIt(t, myCheckoutSession(t, a, created.ID))
		staff, err := a.alphaRemote.Checkouts().Get(t.Context(), created.ID)
		require.NoError(t, err)
		expiredAsThePassLeavesIt(t, *staff)
		customer := created.CustomerID
		open, err := invoke[*billing.ListPage[billing.CheckoutSession]](t.Context(), a.alphaRemote, "ListCheckoutSessions", billing.CheckoutSessionListParams{CustomerID: customer, Status: billing.CheckoutSessionOpen})
		require.NoError(t, err)
		require.Empty(t, open.Items)
		expired, err := invoke[*billing.ListPage[billing.CheckoutSession]](t.Context(), a.alphaRemote, "ListCheckoutSessions", billing.CheckoutSessionListParams{CustomerID: customer, Status: billing.CheckoutSessionExpired})
		require.NoError(t, err)
		require.Len(t, expired.Items, 1)
		expiredAsThePassLeavesIt(t, expired.Items[0])
		require.Equal(t, created.ID, expired.Items[0].ID)
		status, raw = a.request(t, http.MethodGet, "/v1/me/checkout-sessions?status=expired", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var mine billing.ListPage[billing.CheckoutSession]
		require.NoError(t, json.Unmarshal(raw, &mine))
		require.Len(t, mine.Items, 1)
		require.Equal(t, created.ID, mine.Items[0].ID)
		expiredAsThePassLeavesIt(t, mine.Items[0])
		status, raw = a.request(t, http.MethodGet, "/v1/me/invoices", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var invoices billing.ListPage[billing.Invoice]
		require.NoError(t, json.Unmarshal(raw, &invoices))
		require.Empty(t, invoices.Items, "an expired checkout never issued a bill")
		var expiries []*time.Time
		for range 2 {
			status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+created.ID.String()+"/expire", a.aliceToken, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			session := readCheckout(t, raw)
			expiredAsThePassLeavesIt(t, session)
			expiries = append(expiries, session.ExpiredAt)
		}
		same(t, expiries[0], expiries[1])
		expiredAsThePassLeavesIt(t, myCheckoutSession(t, a, created.ID))
		require.Empty(t, p.effects(t))
	})

	t.Run("OR-J12-S70/card-save-past-its-cutoff-is-removed-before-the-pass", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		confirmed := saveMethod(t, a, p, a.aliceToken, "4242", "auth")
		require.Equal(t, billing.PaymentMethodRequiresAction, confirmed.Status)
		resaved := saveMethod(t, a, p, a.aliceToken, "5556", "auth")
		require.Equal(t, billing.PaymentMethodRequiresAction, resaved.Status)
		// The bank finished both challenges; the customer came back too late.
		for _, saved := range []*billing.PaymentMethod{confirmed, resaved} {
			setup, _, ok := strings.Cut(saved.NextAction.Payload["client_secret"], "_secret_")
			require.True(t, ok)
			require.True(t, p.core.AuthenticateSetup(setup))
		}
		a.clock.Advance(24*time.Hour + time.Second)

		status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods/"+confirmed.ID.String()+"/confirm", a.aliceToken, billing.ConfirmPaymentMethodParams{})
		require.Equal(t, http.StatusOK, status, string(raw))
		var removed billing.PaymentMethod
		require.NoError(t, json.Unmarshal(raw, &removed))
		require.Equal(t, confirmed.ID, removed.ID)
		require.Equal(t, billing.PaymentMethodRemoved, removed.Status)
		require.Nil(t, removed.NextAction)
		setups := p.core.Submitted("/v1/setup_intents")
		require.Len(t, setups, 2)
		status, raw = a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, billing.CreatePaymentMethodParams{PSPID: *resaved.PSPID, Token: setups[1].Form.Get("payment_method")})
		require.Equal(t, http.StatusCreated, status, string(raw))
		require.NoError(t, json.Unmarshal(raw, &removed))
		require.Equal(t, resaved.ID, removed.ID)
		require.Equal(t, billing.PaymentMethodRemoved, removed.Status)
		status, raw = a.request(t, http.MethodGet, "/v1/me/payment-methods", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var methods billing.ListPage[billing.PaymentMethod]
		require.NoError(t, json.Unmarshal(raw, &methods))
		require.Empty(t, methods.Items, "lapsed setups are erased and hidden from the customer's card list")
		adminMethods, err := invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), a.alpha, "ListPaymentMethods", customerOf(a.alice), billing.PaymentMethodListParams{})
		require.NoError(t, err)
		require.Len(t, adminMethods.Items, 2)
		for _, method := range adminMethods.Items {
			require.Equal(t, billing.PaymentMethodRemoved, method.Status)
			require.NotNil(t, method.ErasedAt)
		}
		require.Len(t, p.core.Submitted("/v1/setup_intents"), 2, "a lapsed save is never set up again")
		require.Empty(t, p.effects(t))
	})
}

// invoiceTTL is the customer checkout lifetime, plus the instant that ends it.
const invoiceTTL = 24*time.Hour + time.Second
