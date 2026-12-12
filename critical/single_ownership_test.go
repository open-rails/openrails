//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/stripemock"
)

// A customer holds one live copy of a unique product, or of one product of
// its tier group. Opening a checkout refuses only what they own; starting a
// payment also refuses while another purchase of it is being paid; a
// settlement delivers what is still free and refunds the rest.

// ownershipWorld is a Stripe payment world whose purchases are not rate
// limited, with Stripe's webhooks and the intent workers running.
func ownershipWorld(t *testing.T) (*authorityWorld, *providerLedger) {
	t.Helper()
	a, p := newPaymentWorld(t, func(w *world) {
		w.cfg.RateLimits.Purchase = &billing.RateLimit{}
	})
	quietFleet(t, a.world)
	p.core.SendWebhooksTo(a.server.URL+"/v1/webhooks/stripe/acct_e2e", "whsec_critical_fixture")
	return a, p
}

// soleProduct is a unique product with one price; tierGroup puts it in one,
// and hours makes its access end.
func soleProduct(t *testing.T, a *authorityWorld, key string, amount int64, tierGroup *string, hours *int) (billing.ProductID, billing.PriceID) {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: "Sole " + key, Ownership: catalog.OwnershipUnique, TierGroup: tierGroup, Entitlements: []string{key + ":owned"}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: key, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(amount), AccessDurationHours: hours}})
	require.NoError(t, err)
	return product.ID, price.ID
}

func linesOf(prices ...billing.PriceID) []billing.LineParams {
	lines := make([]billing.LineParams, len(prices))
	for i, price := range prices {
		lines[i] = billing.LineParams{PriceID: price}
	}
	return lines
}

// newCheckout opens a checkout of prices on a device: its key keeps it apart
// from another device's checkout of the same lines.
func newCheckout(t *testing.T, a *authorityWorld, device string, prices ...billing.PriceID) billing.CheckoutSession {
	t.Helper()
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: linesOf(prices...)},
		map[string]string{"Idempotency-Key": device})
	require.Equal(t, http.StatusCreated, status, string(raw))
	session := readCheckout(t, raw)
	require.Equal(t, billing.CheckoutSessionOpen, session.Status)
	return session
}

func checkoutPath(session billing.CheckoutSession) string {
	return "/v1/me/checkout-sessions/" + session.ID.String()
}

// startHosted starts paying session on Stripe's hosted page: the payment is
// in progress until the page completes. It answers the page's id.
func startHosted(t *testing.T, a *authorityWorld, session billing.CheckoutSession, key string) string {
	t.Helper()
	status, raw := a.request(t, http.MethodPost, checkoutPath(session)+"/pay", a.aliceToken,
		billing.PayParams{ExpectedTotal: session.Total, Payment: billing.PaymentParams{ReturnURL: alphaSite + "/paid"}}, map[string]string{"Idempotency-Key": key})
	require.Equal(t, http.StatusOK, status, string(raw))
	awaiting := readCheckout(t, raw)
	require.Equal(t, billing.PaymentIntentRequiresAction, awaiting.Payment.Status)
	require.NotNil(t, awaiting.Payment.NextAction)
	return strings.TrimPrefix(*awaiting.Payment.NextAction.URL, stripemock.CheckoutURL)
}

func cardPayment(p *providerLedger, total int64) billing.PayParams {
	return billing.PayParams{ExpectedTotal: decUSD(total), Payment: billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
}

// buyNow buys prices by card in one call, as another device would.
func buyNow(t *testing.T, a *authorityWorld, p *providerLedger, device string, total int64, prices ...billing.PriceID) billing.CheckoutSession {
	t.Helper()
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
		Lines: linesOf(prices...), ExpectedTotal: ptr(decUSD(total)), Payment: &billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})},
	}, map[string]string{"Idempotency-Key": device})
	require.Equal(t, http.StatusCreated, status, string(raw))
	session := readCheckout(t, raw)
	require.Equal(t, billing.CheckoutSessionComplete, session.Status, string(raw))
	return session
}

// heldBy reads an already_owned refusal: what holds the line and the hint.
func heldBy(t *testing.T) func(int, []byte) (string, string) {
	return func(status int, raw []byte) (string, string) {
		t.Helper()
		return refusalHolder(t, status, raw)
	}
}

func refusalHolder(t *testing.T, status int, raw []byte) (string, string) {
	t.Helper()
	require.Equal(t, http.StatusConflict, status, string(raw))
	var body struct {
		Error billing.ErrorDetails `json:"error"`
	}
	require.NoError(t, json.Unmarshal(raw, &body), string(raw))
	require.Equal(t, billing.CodeAlreadyOwned, body.Error.Code, string(raw))
	owner, _ := body.Error.Metadata["owned_by"].(string)
	hint, _ := body.Error.Metadata["hint"].(string)
	require.NotEmpty(t, owner, string(raw))
	return owner, hint
}

// stripeRefunds are the refunds Stripe made, in its minor units.
func stripeRefunds(t *testing.T, p *providerLedger) []int64 {
	t.Helper()
	var out []int64
	for _, effect := range p.effects(t) {
		if effect.Kind == "refund" {
			out = append(out, effect.Amount)
		}
	}
	return out
}

func awaitStripeRefunds(t *testing.T, p *providerLedger, want ...int64) {
	t.Helper()
	eventually(t, func() bool { return len(stripeRefunds(t, p)) >= len(want) }, 20*time.Second, 50*time.Millisecond)
	require.Equal(t, want, stripeRefunds(t, p))
}

// windows counts the customer's access windows of product.
func windows(t *testing.T, a *authorityWorld, product billing.ProductID) int {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.EntitlementGrant]](t.Context(), a.alpha, "ListEntitlementGrants", billing.EntitlementGrantListParams{CustomerIDs: []billing.CustomerID{customerOf(a.alice)}, ProductIDs: []billing.ProductID{product}})
	require.NoError(t, err)
	return len(page.Items)
}

// lateIncident is alpha's one charge.unexpected incident about subject, its
// item the payment.
func lateIncident(t *testing.T, a *authorityWorld, subject string, payment billing.PaymentID) billing.Incident {
	t.Helper()
	found := incidentsOf(t, a.alpha, incidents.ChargeUnexpected, subject, "")
	require.Len(t, found, 1)
	require.Equal(t, payment.UUID().String(), found[0].ItemKey)
	return found[0]
}

func TestSingleOwnership(t *testing.T) {
	t.Run("OR-J08-S90/two-devices-start-paying-one-product-at-once-and-one-proceeds", func(t *testing.T) {
		a, _ := ownershipWorld(t)
		_, price := soleProduct(t, a, "race", amount("5 USD"), nil, nil)
		sessions := []billing.CheckoutSession{newCheckout(t, a, "phone", price), newCheckout(t, a, "laptop", price)}
		require.NotEqual(t, sessions[0].ID, sessions[1].ID, "a checkout is free: another open one refuses nothing")
		type answer struct {
			status int
			raw    []byte
		}
		answers := make([]answer, 2)
		var wg sync.WaitGroup
		for i, session := range sessions {
			wg.Add(1)
			go func() {
				defer wg.Done()
				pay := billing.PayParams{ExpectedTotal: session.Total, Payment: billing.PaymentParams{ReturnURL: alphaSite + "/paid"}}
				status, raw, err := a.do(context.WithoutCancel(t.Context()), http.MethodPost, checkoutPath(session)+"/pay", a.aliceToken, pay,
					map[string]string{"Idempotency-Key": "race-" + session.ID.String()})
				if err != nil {
					status = -1
				}
				answers[i] = answer{status, raw}
			}()
		}
		wg.Wait()
		proceeded, refused := -1, -1
		for i, got := range answers {
			switch got.status {
			case http.StatusOK:
				proceeded = i
			case http.StatusConflict:
				refused = i
			}
		}
		require.True(t, proceeded >= 0 && refused >= 0, "one proceeds and one is refused: %d %s / %d %s", answers[0].status, answers[0].raw, answers[1].status, answers[1].raw)
		owner, hint := refusalHolder(t, answers[refused].status, answers[refused].raw)
		require.Equal(t, sessions[proceeded].ID.String(), owner, "the refusal names the other purchase")
		require.Equal(t, "resume", hint)
		waiting := readCheckout(t, answers[proceeded].raw)
		require.Equal(t, billing.PaymentIntentRequiresAction, waiting.Payment.Status)
	})

	t.Run("OR-J08-S91/a-payment-in-progress-refuses-another-payment-start-but-not-a-checkout", func(t *testing.T) {
		a, p := ownershipWorld(t)
		_, price := soleProduct(t, a, "in-flight", amount("5 USD"), nil, nil)
		first := newCheckout(t, a, "phone", price)
		startHosted(t, a, first, "phone-pay")
		second := newCheckout(t, a, "laptop", price)
		require.NotEqual(t, first.ID, second.ID)
		owner, hint := heldBy(t)(a.request(t, http.MethodPost, checkoutPath(second)+"/pay", a.aliceToken, cardPayment(p, parseUSD(t, second.Total)), map[string]string{"Idempotency-Key": "laptop-pay"}))
		require.Equal(t, first.ID.String(), owner)
		require.Equal(t, "resume", hint)
		bill := billFor(t, a, "in-flight-bill", price)
		require.Equal(t, billing.InvoiceOpen, bill.Status, "a bill opens beside the payment in progress")
		owner, _ = heldBy(t)(a.request(t, http.MethodPost, "/v1/me/invoices/"+bill.ID.String()+"/pay", a.aliceToken, cardPayment(p, parseUSD(t, bill.Total)), map[string]string{"Idempotency-Key": "bill-pay"}))
		require.Equal(t, first.ID.String(), owner)
		require.Empty(t, p.effects(t), "nothing was charged")
	})

	t.Run("OR-J08-S92/a-stale-attempt-stops-refusing-and-its-late-money-is-refunded-when-everything-is-owned", func(t *testing.T) {
		a, p := ownershipWorld(t)
		armDestructive(t, a, true)
		bookProduct, book := soleProduct(t, a, "stale-book", amount("5 USD"), nil, nil)
		filmProduct, film := soleProduct(t, a, "stale-film", amount("3 USD"), nil, nil)
		stalled := newCheckout(t, a, "phone", book, film)
		page := startHosted(t, a, stalled, "phone-pay")
		// An unexpired hosted page holds the product past 15m (#1758 B7).
		a.clock.Advance(16 * time.Minute)
		owner, _ := heldBy(t)(a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines: linesOf(book, film), ExpectedTotal: ptr(decUSD(8_000_000)), Payment: &billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})},
		}, map[string]string{"Idempotency-Key": "laptop-early"}))
		require.Equal(t, stalled.ID.String(), owner)
		// Once the hosted page's TTL expires, another device may purchase; late money is refunded.
		a.clock.Advance(24 * time.Hour)
		buyNow(t, a, p, "laptop", 8_000_000, book, film)
		require.Empty(t, stripeRefunds(t, p))

		// The stalled page completes: its customer owns both lines by then.
		event, err := p.core.CompleteCheckoutSession(t.Context(), page)
		require.NoError(t, err)
		held, err := a.alpha.Checkouts().Get(t.Context(), stalled.ID)
		require.NoError(t, err)
		require.Equal(t, billing.CheckoutSessionExpired, held.Status, "nothing it bought was free")
		require.Nil(t, held.InvoiceID)
		require.NotNil(t, held.Payment.PaymentID)
		awaitStripeRefunds(t, p, 800)
		lateIncident(t, a, incidents.ChargeLateCheckout, *held.Payment.PaymentID)
		require.Equal(t, 1, windows(t, a, bookProduct))
		require.Equal(t, 1, windows(t, a, filmProduct))

		// A replay delivers nothing and refunds nothing again.
		require.NoError(t, p.core.Redeliver(t.Context(), event))
		holds(t, func() bool { return len(stripeRefunds(t, p)) <= 1 }, time.Second, 100*time.Millisecond)
		require.Equal(t, []int64{800}, stripeRefunds(t, p))
		require.Equal(t, 1, windows(t, a, bookProduct))
	})

	t.Run("OR-J08-S93/an-owned-product-is-refused-at-checkout-and-at-payment-start", func(t *testing.T) {
		a, p := ownershipWorld(t)
		_, price := soleProduct(t, a, "owned", amount("5 USD"), nil, nil)
		before := newCheckout(t, a, "before", price)
		bought := buyNow(t, a, p, "bought", 5_000_000, price)
		require.NotEqual(t, before.ID, bought.ID)
		owner, _ := heldBy(t)(a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: linesOf(price)},
			map[string]string{"Idempotency-Key": "after"}))
		require.True(t, strings.HasPrefix(owner, "eg_"), owner)
		preview, err := invoke[*billing.Preview](t.Context(), a.alpha, "PreviewInvoice", billing.PreviewParams{CustomerID: customerOf(a.alice), Lines: linesOf(price)})
		require.NoError(t, err)
		require.NotNil(t, preview.Lines[0].Refusal)
		require.Equal(t, owner, *preview.Lines[0].Refusal.OwnedBy)
		again, _ := heldBy(t)(a.request(t, http.MethodPost, checkoutPath(before)+"/pay", a.aliceToken, cardPayment(p, parseUSD(t, before.Total)), map[string]string{"Idempotency-Key": "before-pay"}))
		require.Equal(t, owner, again)
		require.Len(t, p.effects(t), 1, "only the purchase was charged")
	})

	t.Run("OR-J08-S94/a-tier-group-sibling-is-refused-at-payment-start", func(t *testing.T) {
		a, p := ownershipWorld(t)
		group := ptr("plans")
		_, basic := soleProduct(t, a, "basic", amount("5 USD"), group, nil)
		_, pro := soleProduct(t, a, "pro", amount("9 USD"), group, nil)
		upgrade := newCheckout(t, a, "pro", pro)
		buyNow(t, a, p, "basic", 5_000_000, basic)
		owner, _ := heldBy(t)(a.request(t, http.MethodPost, checkoutPath(upgrade)+"/pay", a.aliceToken, cardPayment(p, parseUSD(t, upgrade.Total)), map[string]string{"Idempotency-Key": "pro-pay"}))
		require.True(t, strings.HasPrefix(owner, "eg_"), owner)
		created, _ := heldBy(t)(a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: linesOf(pro)},
			map[string]string{"Idempotency-Key": "pro-again"}))
		require.Equal(t, owner, created)
		require.False(t, entitledTo(t, a.alpha, customerOf(a.alice), "pro:owned"))
	})

	t.Run("OR-J08-S95/a-product-is-bought-again-once-its-access-ends-or-is-revoked", func(t *testing.T) {
		a, p := ownershipWorld(t)
		_, pass := soleProduct(t, a, "day-pass", amount("2 USD"), nil, ptr(24))
		buyNow(t, a, p, "first", 2_000_000, pass)
		owner, _ := heldBy(t)(a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: linesOf(pass)},
			map[string]string{"Idempotency-Key": "while-live"}))
		require.True(t, strings.HasPrefix(owner, "eg_"), owner)
		a.clock.Advance(25 * time.Hour)
		buyNow(t, a, p, "after-it-ended", 2_000_000, pass)
		owner, _ = heldBy(t)(a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: linesOf(pass)},
			map[string]string{"Idempotency-Key": "while-live-again"}))
		id, err := billing.ParseEntitlementGrantID(owner)
		require.NoError(t, err)
		{
			_, err := a.alpha.Entitlements().Revoke(t.Context(), id, billing.RevokeEntitlementGrantParams{Reason: "support"})
			require.NoError(t, err)
		}
		buyNow(t, a, p, "after-revoke", 2_000_000, pass)
		require.True(t, entitledTo(t, a.alpha, customerOf(a.alice), "day-pass:owned"))
	})

	t.Run("OR-J08-S96/a-stale-card-sale-on-nmi-delivers-the-free-line-and-refunds-the-owned-one", func(t *testing.T) {
		nmi, journal := newNMIWorld(t, func(w *world) { w.cfg.RateLimits.Purchase = &billing.RateLimit{} })
		armDestructive(t, nmi, true)
		fleet := quietFleet(t, nmi.world)
		bookProduct, book := soleProduct(t, nmi, "nmi-book", amount("5 USD"), nil, nil)
		filmProduct, film := soleProduct(t, nmi, "nmi-film", amount("3 USD"), nil, nil)
		card := func() billing.PaymentParams {
			return billing.PaymentParams{Token: journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", AVS: "Z", CVV: "M"}), BillingDetails: billedTo("US", "10001")}
		}
		cart := newCheckout(t, nmi, "phone", book, film)
		journal.core.DropSaleResponses(1)
		journal.core.HideSales(1)
		status, raw := nmi.request(t, http.MethodPost, checkoutPath(cart)+"/pay", nmi.aliceToken,
			billing.PayParams{ExpectedTotal: cart.Total, Payment: card(), Reusable: ptr(false)}, map[string]string{"Idempotency-Key": "phone-pay"})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Equal(t, billing.PaymentIntentProcessing, readCheckout(t, raw).Payment.Status)

		// A live processing sale keeps holding its products past 15m (#1758 B7).
		nmi.clock.Advance(16 * time.Minute)
		owner, _ := heldBy(t)(nmi.request(t, http.MethodPost, "/v1/me/checkout-sessions", nmi.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines: linesOf(book), ExpectedTotal: ptr(decUSD(5_000_000)), Payment: ptr(card()), Reusable: ptr(false),
		}, map[string]string{"Idempotency-Key": "laptop"}))
		require.Equal(t, cart.ID.String(), owner)
		// Meanwhile the customer receives indefinite access to the book via admin grant.
		_, err := nmi.alpha.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{
			{CustomerID: customerOf(nmi.alice), ProductID: bookProduct, Reason: billing.GrantReasonComp},
		}, openrails.WithIdempotencyKey("owned-while-stalled"))
		require.NoError(t, err)

		// An empty order search proves nothing: the stalled sale stays unresolved.
		unresolved := func(t *testing.T) int {
			return len(incidentsOf(t, nmi.alpha, incidents.OperationUnsettled, checkout.SaleUnresolved, ""))
		}
		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.provider_operation")
			return unresolved(t) == 1
		}, 20*time.Second, 100*time.Millisecond)
		stalled, err := nmi.alpha.Checkouts().Get(t.Context(), cart.ID)
		require.NoError(t, err)
		require.Equal(t, billing.PaymentIntentProcessing, stalled.Payment.Status)

		// NMI shows the stalled sale: the film is delivered and the book refunded.
		// The verifier reads again once half the sale's 16-minute age has passed.
		journal.core.Reveal()
		nmi.clock.Advance(9 * time.Minute)
		var settled *billing.CheckoutSession
		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.provider_operation")
			var err error
			settled, err = nmi.alpha.Checkouts().Get(t.Context(), cart.ID)
			return err == nil && settled.Status == billing.CheckoutSessionComplete
		}, 30*time.Second, 100*time.Millisecond)
		require.Zero(t, unresolved(t), "the settled sale resolves its incident")
		payment, err := nmi.alpha.Payments().Get(t.Context(), *settled.Payment.PaymentID)
		require.NoError(t, err)
		require.Equal(t, decUSD(8_000_000), payment.Amount)
		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.provider_operation")
			sale, ok := journal.core.Sale(payment.TransactionID)
			return ok && sale.RefundedCents > 0
		}, 20*time.Second, 100*time.Millisecond)
		sale, _ := journal.core.Sale(payment.TransactionID)
		require.EqualValues(t, 500, sale.RefundedCents, "NMI refunds the book's $5.00 of the $8.00 sale")
		require.Equal(t, 1, windows(t, nmi, bookProduct), "the book is not delivered twice")
		require.Equal(t, 1, windows(t, nmi, filmProduct))
		incident := lateIncident(t, nmi, incidents.ChargeLateInvoice, payment.ID)
		require.Equal(t, "5000000", incident.Evidence["refund_amount"])
		refunded, ok := incident.Evidence["refunded_lines"].([]any)
		require.True(t, ok, "%v", incident.Evidence)
		require.Len(t, refunded, 1)
		require.Equal(t, "5000000", refunded[0].(map[string]any)["amount"])
	})

	t.Run("OR-J08-S97/a-cart-paid-after-a-tier-group-sibling-was-bought-refunds-that-line-once", func(t *testing.T) {
		a, p := ownershipWorld(t)
		armDestructive(t, a, true)
		group := ptr("plans")
		_, basic := soleProduct(t, a, "cart-basic", amount("5 USD"), group, nil)
		_, pro := soleProduct(t, a, "cart-pro", amount("9 USD"), group, nil)
		addonProduct, addon := soleProduct(t, a, "cart-addon", amount("3 USD"), nil, nil)
		cart := newCheckout(t, a, "phone", pro, addon)
		page := startHosted(t, a, cart, "phone-pay")
		a.clock.Advance(16 * time.Minute)
		owner, _ := heldBy(t)(a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines: linesOf(basic), ExpectedTotal: ptr(decUSD(5_000_000)), Payment: &billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})},
		}, map[string]string{"Idempotency-Key": "laptop-early"}))
		require.Equal(t, cart.ID.String(), owner)
		a.clock.Advance(24 * time.Hour)
		buyNow(t, a, p, "laptop", 5_000_000, basic)
		event, err := p.core.CompleteCheckoutSession(t.Context(), page)
		require.NoError(t, err)
		settled, err := a.alpha.Checkouts().Get(t.Context(), cart.ID)
		require.NoError(t, err)
		require.Equal(t, billing.CheckoutSessionComplete, settled.Status)
		invoice, err := a.alpha.Invoices().Get(t.Context(), *settled.InvoiceID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, invoice.Status)
		require.Equal(t, decUSD(12_000_000), invoice.Total)
		awaitStripeRefunds(t, p, 900)
		require.False(t, entitledTo(t, a.alpha, customerOf(a.alice), "cart-pro:owned"), "the sibling's tier group was held")
		require.True(t, entitledTo(t, a.alpha, customerOf(a.alice), "cart-addon:owned"))
		incident := lateIncident(t, a, incidents.ChargeLateInvoice, *settled.Payment.PaymentID)
		require.Equal(t, "9000000", incident.Evidence["refund_amount"])

		require.NoError(t, p.core.Redeliver(t.Context(), event))
		holds(t, func() bool { return len(stripeRefunds(t, p)) <= 1 }, time.Second, 100*time.Millisecond)
		require.Equal(t, []int64{900}, stripeRefunds(t, p), "a replay refunds once")
		require.Equal(t, 1, windows(t, a, addonProduct), "and delivers nothing twice")
	})

	t.Run("OR-J08-S103/a-free-line-owned-meanwhile-beside-a-paid-line-refunds-nothing", func(t *testing.T) {
		a, p := ownershipWorld(t)
		freeProduct, free := soleProduct(t, a, "free-perk", 0, nil, nil)
		paidProduct, paid := soleProduct(t, a, "paid-pack", amount("5 USD"), nil, nil)
		cart := newCheckout(t, a, "phone", free, paid)
		page := startHosted(t, a, cart, "phone-pay")
		a.clock.Advance(16 * time.Minute)
		owner, _ := heldBy(t)(a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: linesOf(free), ExpectedTotal: ptr(decUSD(0))},
			map[string]string{"Idempotency-Key": "laptop-early"}))
		require.Equal(t, cart.ID.String(), owner)
		a.clock.Advance(24 * time.Hour)
		// Meanwhile the customer takes the free product alone, paid as created.
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: linesOf(free), ExpectedTotal: ptr(decUSD(0))},
			map[string]string{"Idempotency-Key": "laptop"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		require.Equal(t, billing.CheckoutSessionComplete, readCheckout(t, raw).Status, string(raw))
		_, err := p.core.CompleteCheckoutSession(t.Context(), page)
		require.NoError(t, err)
		settled, err := a.alpha.Checkouts().Get(t.Context(), cart.ID)
		require.NoError(t, err)
		require.Equal(t, billing.CheckoutSessionComplete, settled.Status)
		invoice, err := a.alpha.Invoices().Get(t.Context(), *settled.InvoiceID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, invoice.Status)
		require.Equal(t, 1, windows(t, a, freeProduct), "the free product is not delivered twice")
		require.Equal(t, 1, windows(t, a, paidProduct), "the paid product is delivered")
		require.True(t, entitledTo(t, a.alpha, customerOf(a.alice), "paid-pack:owned"))
		// The owned line cost nothing: nothing is refunded or reported.
		holds(t, func() bool { return len(stripeRefunds(t, p)) == 0 }, time.Second, 100*time.Millisecond, "the paid line's charge is kept")
		require.Empty(t, incidentsOf(t, a.alpha, incidents.ChargeUnexpected, "", ""))
	})

	t.Run("OR-J08-S98/an-open-bill-blocks-nothing-and-its-late-payment-is-refunded-as-owned", func(t *testing.T) {
		a, p := ownershipWorld(t)
		armDestructive(t, a, true)
		product, price := soleProduct(t, a, "billed", amount("5 USD"), nil, nil)
		bill := billFor(t, a, "billed", price)
		require.NotNil(t, bill.Number)
		status, raw := a.request(t, http.MethodPost, "/v1/me/invoices/"+bill.ID.String()+"/pay", a.aliceToken,
			billing.PayParams{ExpectedTotal: bill.Total, Payment: billing.PaymentParams{ReturnURL: alphaSite + "/paid"}}, map[string]string{"Idempotency-Key": "bill-page"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var waiting billing.Invoice
		require.NoError(t, json.Unmarshal(raw, &waiting))
		page := strings.TrimPrefix(*waiting.Payment.NextAction.URL, stripemock.CheckoutURL)
		a.clock.Advance(16 * time.Minute)
		owner, _ := heldBy(t)(a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines: linesOf(price), ExpectedTotal: ptr(decUSD(5_000_000)), Payment: &billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})},
		}, map[string]string{"Idempotency-Key": "checkout-early"}))
		require.Equal(t, bill.ID.String(), owner)
		a.clock.Advance(24 * time.Hour)
		buyNow(t, a, p, "checkout", 5_000_000, price)
		_, err := p.core.CompleteCheckoutSession(t.Context(), page)
		require.NoError(t, err)
		closed, err := a.alpha.Invoices().Get(t.Context(), bill.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceVoid, closed.Status, "the bill closes holding its payment")
		require.Equal(t, bill.Number, closed.Number)
		require.NotNil(t, closed.Payment.PaymentID)
		awaitStripeRefunds(t, p, 500)
		lateIncident(t, a, incidents.ChargeLateInvoice, *closed.Payment.PaymentID)
		require.Equal(t, 1, windows(t, a, product))
	})
}
