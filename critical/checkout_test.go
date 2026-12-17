//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/http/handlers"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/open-rails/openrails/network"
	"github.com/stretchr/testify/require"
)

func TestCheckout(t *testing.T) {
	t.Run("OR-J09-S01/real-charge-invoice-access-and-committed-event", func(t *testing.T) {
		a, provider := newPaymentWorld(t)
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "download", DisplayName: "Download", Ownership: catalog.OwnershipConsumable, Entitlements: []string{"download:owned"}})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "download", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(9_990_000)}})
		require.NoError(t, err)
		before, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{Limit: 100})
		require.NoError(t, err)
		token := provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
		input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID, Quantity: ptr(3)}}, ExpectedTotal: ptr(decUSD(29_970_000)), Reusable: ptr(true), Payment: &billing.PaymentParams{Token: token}}
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "purchase-once"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		invoice := paidCheckoutInvoice(t, a, raw)
		require.Equal(t, billing.InvoicePaid, invoice.Status)
		require.Equal(t, billing.PaymentIntentSucceeded, invoice.Payment.Status)
		require.EqualValues(t, 29_970_000, parseUSD(t, invoice.Total))
		require.Equal(t, catalog.Currency("USD"), invoice.Currency)
		require.NotNil(t, invoice.Payment.PaymentID)
		windows, err := invoke[*billing.ListPage[billing.EntitlementGrant]](t.Context(), a.alphaRemote, "ListEntitlementGrants", billing.EntitlementGrantListParams{CustomerIDs: []billing.CustomerID{invoice.CustomerID}, ProductIDs: []billing.ProductID{product.ID}})
		require.NoError(t, err)
		require.Len(t, windows.Items, 1)
		require.Equal(t, billing.EntitlementGrantSourcePurchase, windows.Items[0].SourceType)
		require.Equal(t, invoice.Lines[0].ID.String(), windows.Items[0].SourceID)
		require.Equal(t, invoice.Payment.PaymentID, windows.Items[0].PaymentID)
		money, err := a.alpha.Payments().Get(t.Context(), *invoice.Payment.PaymentID)
		require.NoError(t, err)
		require.Equal(t, billing.PaymentSucceeded, money.Status)
		require.EqualValues(t, 29_970_000, parseUSD(t, money.Amount))
		require.Equal(t, billing.PaymentCharge, money.Kind)
		require.Equal(t, invoice.ID, *money.InvoiceID)
		effects := provider.effects(t)
		require.Len(t, effects, 1)
		require.Equal(t, "charge", effects[0].Kind)
		require.EqualValues(t, 2997, effects[0].Amount)
		require.Equal(t, "usd", effects[0].Currency)
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{"download:owned", "another:unowned"}})
		require.NoError(t, err)
		require.True(t, access.Entitlements["download:owned"])
		require.False(t, access.Entitlements["another:unowned"])
		events, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{Cursor: before.NextCursor, Limit: 100})
		require.NoError(t, err)
		settled, completed := 0, 0
		for _, event := range events.Data {
			require.Equal(t, a.alpha.MerchantID(), event.MerchantID)
			if event.Type == "payment.settled" {
				settled++
				require.Contains(t, string(event.Data), money.ID.String())
			}
			if event.Type == "invoice.paid" {
				completed++
				require.Contains(t, string(event.Data), invoice.ID.String())
			}
		}
		require.Equal(t, 1, settled)
		require.Equal(t, 1, completed)
		// A card kept for this purchase only still names the card it charged.
		once := provider.core.NewPaymentMethod(stripemock.Card{Brand: "mastercard", Last4: "4444"})
		input = billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(decUSD(9_990_000)), Reusable: ptr(false), Payment: &billing.PaymentParams{Token: once}}
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "purchase-unkept-card"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		unkept := paidCheckoutInvoice(t, a, raw)
		require.Equal(t, billing.InvoicePaid, unkept.Status)
		money, err = a.alpha.Payments().Get(t.Context(), *unkept.Payment.PaymentID)
		require.NoError(t, err)
		require.NotNil(t, money.Card, "the payment names the card it charged")
		require.Equal(t, "mastercard", *money.Card.Brand)
		require.Equal(t, "4444", *money.Card.Last4)
		require.Empty(t, provider.core.Unexpected(), "every provider request must be explicitly modeled")
		// So does an NMI card kept for one purchase: its sale's report names it.
		nmi, journal := newNMIWorld(t)
		nmiProduct, err := invoke[*billing.Product](t.Context(), nmi.alpha, "CreateProduct", billing.CreateProductParams{Key: "nmi-download", DisplayName: "NMI download", Ownership: catalog.OwnershipConsumable, Entitlements: []string{"download:owned"}})
		require.NoError(t, err)
		nmiPrice, err := invoke[*billing.Price](t.Context(), nmi.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: nmiProduct.ID, Key: "nmi-download", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(9_990_000)}})
		require.NoError(t, err)
		input = billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: nmiPrice.ID}}, ExpectedTotal: ptr(decUSD(9_990_000)), Reusable: ptr(false),
			Payment: &billing.PaymentParams{Token: journal.core.Tokenize(nmimock.Card{Brand: "mastercard", Last4: "5454", Exp: "1235"}), BillingDetails: billedTo("US", "10001")}}
		status, raw = nmi.request(t, http.MethodPost, "/v1/me/checkout-sessions", nmi.aliceToken, input, map[string]string{"Idempotency-Key": "nmi-unkept-card"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		nmiInvoice := paidCheckoutInvoice(t, nmi, raw)
		require.Equal(t, billing.InvoicePaid, nmiInvoice.Status, string(raw))
		money, err = nmi.alpha.Payments().Get(t.Context(), *nmiInvoice.Payment.PaymentID)
		require.NoError(t, err)
		require.NotNil(t, money.Card, "the NMI payment names the card it charged")
		require.Equal(t, "mastercard", *money.Card.Brand)
		require.Equal(t, "5454", *money.Card.Last4)
	})

	t.Run("OR-J08-S141/partly-credited-checkout-pays-the-amount-due-by-card", func(t *testing.T) {
		a, journal := newNMIWorld(t)
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "member-s141", DisplayName: "Member S141", Ownership: catalog.OwnershipUnique, Entitlements: []string{"member:s141"},
		})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: product.ID, Key: "monthly-s141", Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(5_000_000), BillingIntervalMonths: ptr(1)},
		})
		require.NoError(t, err)
		aliceID := customerOf(a.alice)
		_, err = a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
			CustomerID: aliceID, Currency: "USD", Amount: decUSD(4_000_000), Source: "critical", SourceID: "s141",
		}})
		require.NoError(t, err)

		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines: []billing.LineParams{{PriceID: price.ID}},
		})
		require.Equal(t, http.StatusCreated, status, string(raw))
		session := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionOpen, session.Status)
		require.Equal(t, decUSD(5_000_000), session.Total)
		require.Equal(t, decUSD(4_000_000), session.CreditedAmount)
		require.Equal(t, decUSD(1_000_000), session.AmountDue)

		funds, err := invoke[*billing.CreditBalance](t.Context(), a.alpha, "GetCreditBalance", aliceID, billing.GetCreditBalanceParams{Currency: "USD"})
		require.NoError(t, err)
		require.Equal(t, decUSD(4_000_000), funds.Balance)

		pay := billing.PayParams{
			ExpectedTotal: decUSD(1_000_000),
			Payment: billing.PaymentParams{
				Token:          journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", CVV: "M", AVS: "Y"}),
				BillingDetails: billedTo("US", "10001"),
			},
			Reusable: ptr(true),
		}
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+session.ID.String()+"/pay", a.aliceToken, pay, map[string]string{"Idempotency-Key": "s141-pay"})
		require.Equal(t, http.StatusOK, status, string(raw))
		paid := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, paid.Status)
		require.NotNil(t, paid.InvoiceID)

		sales := journal.core.Sales()
		require.Len(t, sales, 1)
		require.Equal(t, "1.00", sales[0].Amount)

		invoice, err := a.alphaRemote.Invoices().Get(t.Context(), *paid.InvoiceID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, invoice.Status)
		require.Equal(t, decUSD(5_000_000), invoice.Total)
		require.Equal(t, decUSD(4_000_000), invoice.CreditedAmount)
		require.Equal(t, decUSD(0), invoice.AmountDue)
		require.NotNil(t, invoice.Payment.PaymentID)
		payment, err := a.alpha.Payments().Get(t.Context(), *invoice.Payment.PaymentID)
		require.NoError(t, err)
		require.Equal(t, decUSD(1_000_000), payment.Amount)

		access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{
			CustomerID: aliceID, Entitlements: []string{"member:s141"},
		})
		require.NoError(t, err)
		require.True(t, access.Entitlements["member:s141"])

		funds, err = invoke[*billing.CreditBalance](t.Context(), a.alpha, "GetCreditBalance", aliceID, billing.GetCreditBalanceParams{Currency: "USD"})
		require.NoError(t, err)
		require.Equal(t, decUSD(0), funds.Balance)
	})

	t.Run("OR-J08-S142/fully-credited-recurring-checkout-verifies-a-card-for-zero", func(t *testing.T) {
		a, journal := newNMIWorld(t)
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "member-s142", DisplayName: "Member S142", Ownership: catalog.OwnershipUnique, Entitlements: []string{"member:s142"},
		})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: product.ID, Key: "monthly-s142", Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(5_000_000), BillingIntervalMonths: ptr(1)},
		})
		require.NoError(t, err)
		aliceID := customerOf(a.alice)
		_, err = a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
			CustomerID: aliceID, Currency: "USD", Amount: decUSD(10_000_000), Source: "critical", SourceID: "s142",
		}})
		require.NoError(t, err)

		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines: []billing.LineParams{{PriceID: price.ID}},
		})
		require.Equal(t, http.StatusCreated, status, string(raw))
		session := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionOpen, session.Status)
		require.Equal(t, decUSD(5_000_000), session.Total)
		require.Equal(t, decUSD(5_000_000), session.CreditedAmount)
		require.Equal(t, decUSD(0), session.AmountDue)

		funds, err := invoke[*billing.CreditBalance](t.Context(), a.alpha, "GetCreditBalance", aliceID, billing.GetCreditBalanceParams{Currency: "USD"})
		require.NoError(t, err)
		require.Equal(t, decUSD(10_000_000), funds.Balance)

		pay := billing.PayParams{
			ExpectedTotal: decUSD(0),
			Payment: billing.PaymentParams{
				Token:          journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", CVV: "M", AVS: "Y"}),
				BillingDetails: billedTo("US", "10001"),
			},
			Reusable: ptr(true),
		}
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+session.ID.String()+"/pay", a.aliceToken, pay, map[string]string{"Idempotency-Key": "s142-pay"})
		require.Equal(t, http.StatusOK, status, string(raw))
		paid := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, paid.Status)
		require.NotNil(t, paid.InvoiceID)

		require.Empty(t, journal.core.Sales())
		require.Len(t, journal.core.Validations(""), 1)

		invoice, err := a.alphaRemote.Invoices().Get(t.Context(), *paid.InvoiceID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, invoice.Status)
		require.Equal(t, decUSD(5_000_000), invoice.Total)
		require.Equal(t, decUSD(5_000_000), invoice.CreditedAmount)
		require.Equal(t, decUSD(0), invoice.AmountDue)
		require.NotEmpty(t, invoice.Lines)
		require.NotNil(t, invoice.Lines[0].SubscriptionID)
		sub, err := a.alpha.Subscriptions().Get(t.Context(), *invoice.Lines[0].SubscriptionID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, sub.Status)

		access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{
			CustomerID: aliceID, Entitlements: []string{"member:s142"},
		})
		require.NoError(t, err)
		require.True(t, access.Entitlements["member:s142"])

		funds, err = invoke[*billing.CreditBalance](t.Context(), a.alpha, "GetCreditBalance", aliceID, billing.GetCreditBalanceParams{Currency: "USD"})
		require.NoError(t, err)
		require.Equal(t, decUSD(5_000_000), funds.Balance)
	})

	// Expiring a checkout returns the credit its waiting payment drew, with each
	// part lapsing at the original grant's expiry.
	t.Run("OR-J08-S143/an-expired-checkout-gives-back-credit-its-waiting-payment-drew-lapsing-with-the-grants-it-came-from", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "item-s143", DisplayName: "Item S143", Ownership: catalog.OwnershipConsumable,
		})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: product.ID, Key: "once-s143", Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000)},
		})
		require.NoError(t, err)
		aliceID := customerOf(a.alice)
		now := a.clock.Now()
		created, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{
			{CustomerID: aliceID, Currency: "USD", Amount: decUSD(3_000_000), FundingSource: billing.CreditGrantFundingPromotion, Source: "critical", SourceID: "s143-long", ExpiresAt: ptr(now.Add(10 * 24 * time.Hour))},
			{CustomerID: aliceID, Currency: "USD", Amount: decUSD(4_000_000), Source: "critical", SourceID: "s143-short", ExpiresAt: ptr(now.Add(time.Hour))},
		})
		require.NoError(t, err)
		require.Len(t, created, 2)
		longGrant, shortGrant := created[0], created[1]
		require.NotNil(t, longGrant.ExpiresAt)

		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines: []billing.LineParams{{PriceID: price.ID}},
		})
		require.Equal(t, http.StatusCreated, status, string(raw))
		session := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionOpen, session.Status)
		require.Equal(t, decUSD(10_000_000), session.Total)
		require.Equal(t, decUSD(7_000_000), session.CreditedAmount)
		require.Equal(t, decUSD(3_000_000), session.AmountDue)

		funds, err := invoke[*billing.CreditBalance](t.Context(), a.alpha, "GetCreditBalance", aliceID, billing.GetCreditBalanceParams{Currency: "USD"})
		require.NoError(t, err)
		require.Equal(t, decUSD(7_000_000), funds.Balance)

		pay := billing.PayParams{
			ExpectedTotal: decUSD(3_000_000),
			Payment:       billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242", Decline: "auth"})},
			Reusable:      ptr(false),
		}
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+session.ID.String()+"/pay", a.aliceToken, pay, map[string]string{"Idempotency-Key": "s143-challenged"})
		require.Equal(t, http.StatusOK, status, string(raw))
		waiting := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionOpen, waiting.Status)
		require.Equal(t, billing.PaymentIntentRequiresAction, waiting.Payment.Status)

		funds, err = invoke[*billing.CreditBalance](t.Context(), a.alpha, "GetCreditBalance", aliceID, billing.GetCreditBalanceParams{Currency: "USD"})
		require.NoError(t, err)
		require.Equal(t, decUSD(0), funds.Balance)

		a.clock.Advance(2 * time.Hour)
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+session.ID.String()+"/expire", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		expired := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionExpired, expired.Status)

		funds, err = invoke[*billing.CreditBalance](t.Context(), a.alpha, "GetCreditBalance", aliceID, billing.GetCreditBalanceParams{Currency: "USD"})
		require.NoError(t, err)
		require.Equal(t, decUSD(0), funds.Balance, "expiration alone does not prove the challenge can no longer charge")
		operations := actionCollectionsOf(t, a.world, "checkout_session_id", session.ID.UUID())
		require.Len(t, operations, 1)
		runToEnd(t, a.world, operations[0].ID, intents.StatusFailedTerminal)
		cancels := p.core.Mutations("/v1/payment_intents/")
		require.Len(t, cancels, 1)
		require.Equal(t, "abandoned", cancels[0].Form.Get("cancellation_reason"))
		require.Empty(t, p.effects(t))

		funds, err = invoke[*billing.CreditBalance](t.Context(), a.alpha, "GetCreditBalance", aliceID, billing.GetCreditBalanceParams{Currency: "USD"})
		require.NoError(t, err)
		require.Equal(t, decUSD(3_000_000), funds.Balance)
		require.Equal(t, decUSD(3_000_000), funds.AvailableAmount)

		grantsPage, err := invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), a.alpha, "ListCreditGrants", billing.CreditGrantListParams{
			CustomerID: aliceID, Currency: "USD",
		})
		require.NoError(t, err)
		var restoredLong *billing.CreditGrant
		for i := range grantsPage.Items {
			g := &grantsPage.Items[i]
			if g.ID == longGrant.ID || g.ID == shortGrant.ID {
				continue
			}
			if parseUSD(t, g.RemainingAmount) > 0 {
				require.NotNil(t, g.ExpiresAt)
			}
			if g.Amount == decUSD(3_000_000) {
				restoredLong = g
			}
		}
		require.NotNil(t, restoredLong)
		require.NotNil(t, restoredLong.ExpiresAt)
		sameInstant(t, *longGrant.ExpiresAt, *restoredLong.ExpiresAt)
		require.Equal(t, decUSD(3_000_000), restoredLong.RemainingAmount)
		require.Equal(t, longGrant.FundingSource, restoredLong.FundingSource)
		require.Equal(t, []string{"deposit:3000000"}, grantMoves(t, a.world, restoredLong.ID))
		require.Zero(t, revenueIn(t, a.alpha, window(a.world), "USD")["revenue_adjustments"])
	})

	t.Run("OR-J08-S145/voiding-a-renewal-returns-credit-live-at-the-business-time", func(t *testing.T) {
		a, p, sub := nmiEngineMembership(t, behindWall(14*24*time.Hour, "compare the renewal cancellation against the store's clock"))
		due := *sub.CurrentPeriodEndsAt
		expiry := due.Add(24 * time.Hour)
		issued, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
			CustomerID: sub.CustomerID, Currency: "USD", Amount: decUSD(3_000_000), Source: "critical",
			SourceID: "renewal-credit", ExpiresAt: &expiry,
		}})
		require.NoError(t, err)
		p.core.SetDecline("4242", "202")
		a.clock.advanceTo(due)
		fleet := quietFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		current := subscriptionState(t, a, sub.ID, "past_due")
		require.NotNil(t, current.Dunning)
		require.NotNil(t, current.Dunning.InvoiceID)
		invoice, err := a.alpha.Invoices().Get(t.Context(), *current.Dunning.InvoiceID)
		require.NoError(t, err)
		require.Equal(t, decUSD(3_000_000), invoice.CreditedAmount)

		_, err = a.alpha.Subscriptions().Cancel(t.Context(), sub.ID, billing.CancelSubscriptionParams{Reason: "Customer requested cancellation"})
		require.NoError(t, err)
		invoice, err = a.alpha.Invoices().Get(t.Context(), invoice.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceVoid, invoice.Status)
		grants, err := invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), a.alpha, "ListCreditGrants", billing.CreditGrantListParams{
			CustomerID: sub.CustomerID, Currency: "USD",
		})
		require.NoError(t, err)
		require.Len(t, grants.Items, 2)
		for _, g := range grants.Items {
			if g.ID == issued[0].ID {
				require.Equal(t, decUSD(0), g.RemainingAmount)
				continue
			}
			require.Equal(t, decUSD(3_000_000), g.RemainingAmount)
			require.Equal(t, issued[0].FundingSource, g.FundingSource)
			require.NotNil(t, g.ExpiresAt)
			sameInstant(t, expiry, *g.ExpiresAt)
		}
	})

	// Buying a credit pack never draws existing prepaid credit; the full price is
	// charged by card and funded as a paid purchase grant.
	t.Run("OR-J08-S144/credit-never-pays-for-a-credit-pack", func(t *testing.T) {
		a, journal := newNMIWorld(t)
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "pack-s144", DisplayName: "Credit Pack S144", Ownership: catalog.OwnershipConsumable,
			CreditGrant: &catalog.CreditGrantSpec{Currency: "USD", Amount: ptr(decUSD(10_000_000)), ExpiresAfterDays: ptr(30)},
		})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: product.ID, Key: "pack-s144", Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000)},
		})
		require.NoError(t, err)
		aliceID := customerOf(a.alice)
		created, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
			CustomerID: aliceID, Currency: "USD", Amount: decUSD(20_000_000), Source: "critical", SourceID: "s144",
		}})
		require.NoError(t, err)
		require.Len(t, created, 1)
		staffGrant := created[0]

		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines: []billing.LineParams{{PriceID: price.ID}},
		})
		require.Equal(t, http.StatusCreated, status, string(raw))
		session := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionOpen, session.Status)
		require.Equal(t, decUSD(10_000_000), session.Total)
		require.Equal(t, decUSD(0), session.CreditedAmount)
		require.Equal(t, decUSD(10_000_000), session.AmountDue)

		pay := billing.PayParams{
			ExpectedTotal: decUSD(10_000_000),
			Payment: billing.PaymentParams{
				Token:          journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", CVV: "M", AVS: "Y"}),
				BillingDetails: billedTo("US", "10001"),
			},
			Reusable: ptr(true),
		}
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+session.ID.String()+"/pay", a.aliceToken, pay, map[string]string{"Idempotency-Key": "s144-pay"})
		require.Equal(t, http.StatusOK, status, string(raw))
		paid := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, paid.Status)
		require.NotNil(t, paid.InvoiceID)

		sales := journal.core.Sales()
		require.Len(t, sales, 1)
		require.Equal(t, "10.00", sales[0].Amount)

		invoice, err := a.alphaRemote.Invoices().Get(t.Context(), *paid.InvoiceID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, invoice.Status)
		require.Equal(t, decUSD(0), invoice.CreditedAmount)

		grantsPage, err := invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), a.alpha, "ListCreditGrants", billing.CreditGrantListParams{
			CustomerID: aliceID, Currency: "USD",
		})
		require.NoError(t, err)
		require.Len(t, grantsPage.Items, 2)
		var gotStaff, gotPurchase *billing.CreditGrant
		for i := range grantsPage.Items {
			g := &grantsPage.Items[i]
			if g.ID == staffGrant.ID {
				gotStaff = g
			} else {
				gotPurchase = g
			}
		}
		require.NotNil(t, gotStaff)
		require.Equal(t, decUSD(20_000_000), gotStaff.RemainingAmount)
		require.NotNil(t, gotPurchase)
		require.Equal(t, billing.CreditFundingPurchase, gotPurchase.FundingSource)
		require.Equal(t, decUSD(10_000_000), gotPurchase.Amount)
		require.Equal(t, decUSD(10_000_000), gotPurchase.PaidAmount)

		funds, err := invoke[*billing.CreditBalance](t.Context(), a.alpha, "GetCreditBalance", aliceID, billing.GetCreditBalanceParams{Currency: "USD"})
		require.NoError(t, err)
		require.Equal(t, decUSD(30_000_000), funds.Balance)
	})

	t.Run("OR-J08-S152/an-open-checkout-holds-no-credit-and-a-changed-balance-is-re-quoted-before-the-card-is-charged", func(t *testing.T) {
		a, journal := newNMIWorld(t)
		member, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "member-s152", DisplayName: "Member S152", Ownership: catalog.OwnershipUnique, Entitlements: []string{"member:s152"},
		})
		require.NoError(t, err)
		monthly, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: member.ID, Key: "monthly-s152", Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(5_000_000), BillingIntervalMonths: ptr(1)},
		})
		require.NoError(t, err)
		item, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "item-s152", DisplayName: "Item S152", Ownership: catalog.OwnershipConsumable,
		})
		require.NoError(t, err)
		once, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: item.ID, Key: "once-s152", Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(5_000_000)},
		})
		require.NoError(t, err)
		aliceID := customerOf(a.alice)
		_, err = a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
			CustomerID: aliceID, Currency: "USD", Amount: decUSD(4_000_000), Source: "critical", SourceID: "s152",
		}})
		require.NoError(t, err)
		balance := func() catalog.Decimal {
			t.Helper()
			funds, err := invoke[*billing.CreditBalance](t.Context(), a.alpha, "GetCreditBalance", aliceID, billing.GetCreditBalanceParams{Currency: "USD"})
			require.NoError(t, err)
			return funds.Balance
		}

		open := func(price billing.PriceID) billing.CheckoutSession {
			t.Helper()
			status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
				Lines: []billing.LineParams{{PriceID: price}},
			})
			require.Equal(t, http.StatusCreated, status, string(raw))
			session := readCheckout(t, raw)
			require.Equal(t, billing.CheckoutSessionOpen, session.Status)
			require.Equal(t, decUSD(4_000_000), session.CreditedAmount)
			require.Equal(t, decUSD(1_000_000), session.AmountDue)
			return session
		}
		membership := open(monthly.ID)
		purchase := open(once.ID)
		require.Equal(t, decUSD(4_000_000), balance())

		pay := func(id billing.CheckoutSessionID, expected catalog.Decimal, key string) (int, []byte) {
			t.Helper()
			return a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+id.String()+"/pay", a.aliceToken, billing.PayParams{
				ExpectedTotal: expected,
				Payment: billing.PaymentParams{
					Token:          journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", CVV: "M", AVS: "Y"}),
					BillingDetails: billedTo("US", "10001"),
				},
				Reusable: ptr(true),
			}, map[string]string{"Idempotency-Key": key})
		}
		status, raw := pay(purchase.ID, decUSD(1_000_000), "s152-pay-b")
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Equal(t, billing.CheckoutSessionComplete, readCheckout(t, raw).Status)
		sales := journal.core.Sales()
		require.Len(t, sales, 1)
		require.Equal(t, "1.00", sales[0].Amount)
		require.Equal(t, decUSD(0), balance())

		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: once.ID}},
			ExpectedTotal: ptr(decUSD(1_000_000)),
			Payment:       &billing.PaymentParams{Token: journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"})},
		}, map[string]string{"Idempotency-Key": "s152-create-and-pay-stale"})
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Equal(t, billing.CodeTotalChanged, wireErrorCode(t, raw))
		sessions, err := invoke[*billing.ListPage[billing.CheckoutSession]](t.Context(), a.alphaRemote, "ListCheckoutSessions", billing.CheckoutSessionListParams{CustomerID: aliceID})
		require.NoError(t, err)
		require.Len(t, sessions.Items, 2, "a stale create-and-pay leaves only the previously opened sessions")
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/preview", a.aliceToken, billing.PreviewMyCheckoutSessionParams{
			Lines: []billing.LineParams{{PriceID: once.ID}},
		})
		require.Equal(t, http.StatusOK, status, string(raw))
		var preview billing.Preview
		require.NoError(t, json.Unmarshal(raw, &preview))
		require.Equal(t, decUSD(5_000_000), preview.AmountDue)
		require.Len(t, journal.core.Sales(), 1)

		checkRequote := func(expected catalog.Decimal, key string, credited, due catalog.Decimal) {
			t.Helper()
			status, raw := pay(membership.ID, expected, key)
			require.Equal(t, http.StatusConflict, status, string(raw))
			var refused struct {
				Error billing.ErrorDetails `json:"error"`
			}
			require.NoError(t, json.Unmarshal(raw, &refused), string(raw))
			require.Equal(t, billing.CodeTotalChanged, refused.Error.Code)
			requoted := refused.Error.CheckoutSession
			require.NotNil(t, requoted)
			require.Equal(t, membership.ID, requoted.ID)
			require.Equal(t, credited, requoted.CreditedAmount)
			require.Equal(t, due, requoted.AmountDue)
			require.Len(t, journal.core.Sales(), 1)
			require.Empty(t, journal.core.Validations(""))
		}
		checkRequote(decUSD(1_000_000), "s152-pay-a-stale", decUSD(0), decUSD(5_000_000))

		_, err = a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
			CustomerID: aliceID, Currency: "USD", Amount: decUSD(10_000_000), Source: "critical", SourceID: "s152-more",
		}})
		require.NoError(t, err)
		checkRequote(decUSD(5_000_000), "s152-pay-a-five", decUSD(5_000_000), decUSD(0))
		require.Equal(t, decUSD(10_000_000), balance())

		status, raw = pay(membership.ID, decUSD(0), "s152-pay-a")
		require.Equal(t, http.StatusOK, status, string(raw))
		paid := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, paid.Status)
		require.Len(t, journal.core.Sales(), 1)
		require.Len(t, journal.core.Validations(""), 1)
		require.NotNil(t, paid.InvoiceID)
		invoice, err := a.alphaRemote.Invoices().Get(t.Context(), *paid.InvoiceID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, invoice.Status)
		require.Equal(t, decUSD(5_000_000), invoice.CreditedAmount)
		access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{
			CustomerID: aliceID, Entitlements: []string{"member:s152"},
		})
		require.NoError(t, err)
		require.True(t, access.Entitlements["member:s152"])
		require.Equal(t, decUSD(5_000_000), balance())
	})

	t.Run("OR-J08-S146/a-declined-card-gives-the-drawn-credit-back-once-and-a-lost-answer-keeps-it-drawn", func(t *testing.T) {
		a, journal := newNMIWorld(t)
		fleet := quietFleet(t, a.world)
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "item-s146", DisplayName: "Item S146", Ownership: catalog.OwnershipConsumable,
		})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: product.ID, Key: "once-s146", Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000)},
		})
		require.NoError(t, err)
		aliceID := customerOf(a.alice)
		created, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
			CustomerID: aliceID, Currency: "USD", Amount: decUSD(4_000_000), Source: "critical", SourceID: "s146",
			ExpiresAt: ptr(a.clock.Now().Add(10 * 24 * time.Hour)),
		}})
		require.NoError(t, err)
		require.Len(t, created, 1)
		original := created[0]
		require.NotNil(t, original.ExpiresAt)
		balance := func() catalog.Decimal {
			t.Helper()
			funds, err := invoke[*billing.CreditBalance](t.Context(), a.alpha, "GetCreditBalance", aliceID, billing.GetCreditBalanceParams{Currency: "USD"})
			require.NoError(t, err)
			return funds.Balance
		}

		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines: []billing.LineParams{{PriceID: price.ID}},
		})
		require.Equal(t, http.StatusCreated, status, string(raw))
		session := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionOpen, session.Status)
		require.Equal(t, decUSD(4_000_000), session.CreditedAmount)
		require.Equal(t, decUSD(6_000_000), session.AmountDue)
		require.Equal(t, decUSD(4_000_000), balance())

		payPath := "/v1/me/checkout-sessions/" + session.ID.String() + "/pay"
		pay := billing.PayParams{
			ExpectedTotal: decUSD(6_000_000),
			Payment: billing.PaymentParams{
				Token:          journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "1111", AVS: "Z", CVV: "M", Decline: "200"}),
				BillingDetails: billedTo("US", "10001"),
			},
			Reusable: ptr(false),
		}
		declinedKey := map[string]string{"Idempotency-Key": "s146-declined"}
		status, raw = a.request(t, http.MethodPost, payPath, a.aliceToken, pay, declinedKey)
		require.Equal(t, http.StatusPaymentRequired, status, string(raw))
		var refused struct {
			Error billing.ErrorDetails `json:"error"`
		}
		require.NoError(t, json.Unmarshal(raw, &refused), string(raw))
		require.Equal(t, billing.CodePaymentFailed, refused.Error.Code)
		require.NotNil(t, refused.Error.CheckoutSession)
		require.Equal(t, session.ID, refused.Error.CheckoutSession.ID)
		current, err := a.alpha.Checkouts().Get(t.Context(), session.ID)
		require.NoError(t, err)
		require.Equal(t, billing.CheckoutSessionOpen, current.Status)
		require.Equal(t, billing.PaymentIntentRequiresPaymentMethod, current.Payment.Status)
		require.Equal(t, decUSD(4_000_000), balance())

		grants, err := invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), a.alpha, "ListCreditGrants", billing.CreditGrantListParams{
			CustomerID: aliceID, Currency: "USD",
		})
		require.NoError(t, err)
		var restored *billing.CreditGrant
		for i := range grants.Items {
			grant := &grants.Items[i]
			if grant.ID != original.ID && grant.RemainingAmount == decUSD(4_000_000) {
				restored = grant
				break
			}
		}
		require.NotNil(t, restored)
		require.NotNil(t, restored.ExpiresAt)
		sameInstant(t, *original.ExpiresAt, *restored.ExpiresAt)

		status, raw = a.request(t, http.MethodPost, payPath, a.aliceToken, pay, declinedKey)
		require.Contains(t, []int{http.StatusPaymentRequired, http.StatusOK}, status, string(raw))
		require.Equal(t, decUSD(4_000_000), balance())

		journal.core.DropSaleResponses(1)
		pay.Payment.Token = journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", CVV: "M", AVS: "Y"})
		status, raw = a.request(t, http.MethodPost, payPath, a.aliceToken, pay, map[string]string{"Idempotency-Key": "s146-lost"})
		require.Equal(t, http.StatusOK, status, string(raw))
		waiting := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionOpen, waiting.Status)
		require.Equal(t, billing.PaymentIntentProcessing, waiting.Payment.Status)
		require.Nil(t, waiting.Payment.PaymentID)
		require.Nil(t, waiting.InvoiceID)
		require.Equal(t, decUSD(0), balance())
		sale := journal.core.LastSale()
		require.NotNil(t, sale)
		require.Equal(t, "4242", sale.Card.Last4)
		require.Equal(t, "6.00", sale.Amount)

		a.clock.Advance(6 * time.Minute)
		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.provider_operation")
			current, err = a.alpha.Checkouts().Get(t.Context(), session.ID)
			return err == nil && current.Status == billing.CheckoutSessionComplete
		}, 20*time.Second, 50*time.Millisecond)
		require.NotNil(t, current.InvoiceID)
		invoice, err := a.alphaRemote.Invoices().Get(t.Context(), *current.InvoiceID)
		require.NoError(t, err)
		require.Equal(t, decUSD(4_000_000), invoice.CreditedAmount)
		require.NotNil(t, invoice.Payment.PaymentID)
		payment, err := a.alpha.Payments().Get(t.Context(), *invoice.Payment.PaymentID)
		require.NoError(t, err)
		require.Equal(t, decUSD(6_000_000), payment.Amount)
		require.Equal(t, decUSD(0), balance())

		checkFailoverCredit := func(t *testing.T, approveBackup bool) {
			h := newFailoverHarness(t)
			h.configureFailover(t, []string{"nmi-primary", "nmi-backup"}, &billing.PaymentFailoverSettings{
				Enabled: true, MaxHops: ptr(1), FailoverPSPKeys: []string{"nmi-backup"},
			})
			customer := customerOf(h.a.alice)
			expires := h.a.clock.Now().Add(10 * 24 * time.Hour)
			grants, err := h.a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
				CustomerID: customer, Currency: "USD", Amount: decUSD(4_000_000), Source: "critical", SourceID: "failover-credit",
				FundingSource: billing.CreditGrantFundingPromotion, ExpiresAt: &expires,
			}})
			require.NoError(t, err)
			require.Len(t, grants, 1)
			original := grants[0]
			require.NotNil(t, original.ExpiresAt)
			var price billing.PriceID
			if approveBackup {
				product, err := invoke[*billing.Product](t.Context(), h.a.alpha, "CreateProduct", billing.CreateProductParams{
					Key: "failover-membership", DisplayName: "Failover membership", Entitlements: []string{"member:failover"},
				})
				require.NoError(t, err)
				monthly, err := invoke[*billing.Price](t.Context(), h.a.alpha, "CreatePrice", billing.CreatePriceParams{
					ProductID: product.ID, Key: "monthly", Currency: "USD", Kind: "fixed",
					FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(14_000_000), BillingIntervalMonths: ptr(1)},
				})
				require.NoError(t, err)
				price = monthly.ID
			} else {
				price = oneTimePrice(t, h.a, "failover-credit", amount("14 USD"))
			}
			session := newCheckout(t, h.a, "failover-credit", price)
			require.Equal(t, decUSD(4_000_000), session.CreditedAmount)
			require.Equal(t, decUSD(10_000_000), session.AmountDue)
			h.nmiPrimary.SetDecline("4242", "201")
			if !approveBackup {
				h.nmiBackup.SetDecline("4242", "201")
			}
			pay := billing.PayParams{ExpectedTotal: decUSD(10_000_000), Reusable: &approveBackup, Payment: billing.PaymentParams{
				Token: h.vendor.collect(merchantBTTenant), PSPID: &h.pspPrimary.ID, BillingDetails: billedTo("US", "10001"),
			}}
			headers := map[string]string{"Idempotency-Key": "failover-credit-pay"}
			path := checkoutPath(session) + "/pay"
			status, raw := h.a.request(t, http.MethodPost, path, h.a.aliceToken, pay, headers)
			require.Equal(t, 1, saleAttemptCount(h.nmiPrimary))
			require.Equal(t, 1, saleAttemptCount(h.nmiBackup))
			attempts, err := invoke[*billing.ListPage[billing.PaymentAttempt]](t.Context(), h.a.alpha, "ListPaymentAttempts", billing.PaymentAttemptListParams{CustomerID: customer})
			require.NoError(t, err)
			require.Len(t, attempts.Items, 2)

			if approveBackup {
				require.Equal(t, http.StatusOK, status, string(raw))
				sorted := sortedAttemptsByIndex(attempts.Items)
				require.Equal(t, h.pspPrimary.ID, sorted[0].PSPID)
				require.Equal(t, billing.AttemptDeclined, sorted[0].Outcome)
				require.Equal(t, h.pspBackup.ID, sorted[1].PSPID)
				require.Equal(t, billing.AttemptApproved, sorted[1].Outcome)
				invoice := paidCheckoutInvoice(t, h.a, raw)
				require.Equal(t, decUSD(4_000_000), invoice.CreditedAmount)
				require.Len(t, invoice.Lines, 1)
				require.NotNil(t, invoice.Lines[0].SubscriptionID)
				armDestructive(t, h.a, true)
				note, err := h.a.alphaRemote.CreditNotes().Create(t.Context(), billing.CreateCreditNoteParams{
					InvoiceID: invoice.ID, Reason: billing.CreditNoteReasonOrderChange,
					Lines:               []billing.CreditNoteLineParams{{Description: "Return membership period", Amount: ptr(decUSD(14_000_000))}},
					CreditAmount:        ptr(decUSD(4_000_000)),
					RefundAmount:        ptr(decUSD(10_000_000)),
					ReturnPrepaidCredit: true,
				}, openrails.WithIdempotencyKey("failover-credit-refund"))
				require.NoError(t, err, "credit note must find the draw made by the primary")
				require.NotNil(t, note.CreditGrantID)
				require.NotNil(t, note.RefundActionID)
				require.NotNil(t, note.RefundPaymentID)
				runToEnd(t, h.a.world, note.RefundActionID.UUID(), intents.StatusSucceeded)
				refund, err := h.a.alpha.Payments().Get(t.Context(), *note.RefundPaymentID)
				require.NoError(t, err)
				require.Equal(t, decUSD(-10_000_000), refund.Amount)
				require.Equal(t, ptr(h.pspBackup.ID), refund.PSPID)
			} else {
				require.Equal(t, http.StatusPaymentRequired, status, string(raw))
				open, err := h.a.alpha.Checkouts().Get(t.Context(), session.ID)
				require.NoError(t, err)
				require.Equal(t, billing.PaymentIntentRequiresPaymentMethod, open.Payment.Status)
				require.Empty(t, collect(t, h.a.alpha.Payments().List(t.Context(), billing.PaymentListParams{CustomerID: customer})))
			}
			h.a.request(t, http.MethodPost, path, h.a.aliceToken, pay, headers)
			require.Equal(t, 1, saleAttemptCount(h.nmiPrimary))
			require.Equal(t, 1, saleAttemptCount(h.nmiBackup))
			funds, err := invoke[*billing.CreditBalance](t.Context(), h.a.alpha, "GetCreditBalance", customer, billing.GetCreditBalanceParams{Currency: "USD"})
			require.NoError(t, err)
			require.Equal(t, decUSD(4_000_000), funds.Balance, "return the original draw exactly once")
			list, err := invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), h.a.alpha, "ListCreditGrants", billing.CreditGrantListParams{CustomerID: customer, Currency: "USD"})
			require.NoError(t, err)
			require.Len(t, list.Items, 2)
			for _, grant := range list.Items {
				if grant.ID == original.ID {
					require.Equal(t, decUSD(0), grant.RemainingAmount)
				} else {
					require.Equal(t, decUSD(4_000_000), grant.RemainingAmount)
					require.Equal(t, original.FundingSource, grant.FundingSource)
					require.NotNil(t, grant.ExpiresAt)
					sameInstant(t, *original.ExpiresAt, *grant.ExpiresAt)
				}
			}
		}
		t.Run("both-psps-decline", func(t *testing.T) { checkFailoverCredit(t, false) })
		t.Run("credit-note-after-backup-settles", func(t *testing.T) { checkFailoverCredit(t, true) })
	})

	t.Run("OR-J08-S147/a-one-off-paid-wholly-from-credit-opens-without-spending-and-confirms-once", func(t *testing.T) {
		a, journal := newNMIWorld(t)
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "item-s147", DisplayName: "Item S147", Ownership: catalog.OwnershipConsumable,
		})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: product.ID, Key: "once-s147", Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(2_000_000)},
		})
		require.NoError(t, err)
		aliceID := customerOf(a.alice)
		_, err = a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
			CustomerID: aliceID, Currency: "USD", Amount: decUSD(10_000_000), Source: "critical", SourceID: "s147",
		}})
		require.NoError(t, err)
		balance := func() catalog.Decimal {
			t.Helper()
			funds, err := invoke[*billing.CreditBalance](t.Context(), a.alpha, "GetCreditBalance", aliceID, billing.GetCreditBalanceParams{Currency: "USD"})
			require.NoError(t, err)
			return funds.Balance
		}

		input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}}
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input)
		require.Equal(t, http.StatusCreated, status, string(raw))
		session := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionOpen, session.Status)
		require.Equal(t, decUSD(2_000_000), session.CreditedAmount)
		require.Equal(t, decUSD(0), session.AmountDue)
		require.Equal(t, decUSD(10_000_000), balance())

		path := "/v1/me/checkout-sessions/" + session.ID.String() + "/pay"
		pay := billing.PayParams{ExpectedTotal: decUSD(0)}
		status, raw = a.request(t, http.MethodPost, path, a.aliceToken, pay)
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), `"code":"idempotency_key_required"`)
		require.Equal(t, decUSD(10_000_000), balance())

		key := map[string]string{"Idempotency-Key": "s147-buy"}
		status, raw = a.request(t, http.MethodPost, path, a.aliceToken, pay, key)
		require.Equal(t, http.StatusOK, status, string(raw))
		paid := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, paid.Status)
		require.NotNil(t, paid.InvoiceID)
		require.Equal(t, decUSD(8_000_000), balance())
		require.Empty(t, journal.core.Sales())

		status, raw = a.request(t, http.MethodPost, path, a.aliceToken, pay, key)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Equal(t, *paid.InvoiceID, *readCheckout(t, raw).InvoiceID)
		require.Equal(t, decUSD(8_000_000), balance())
	})

	t.Run("OR-J08-S153/shared-checkout-paid-from-credit-needs-no-vault-or-card", func(t *testing.T) {
		a := newAuthorityWorld(t, func(w *world) {
			w.posture = "full"
			w.cfg.Network.Enabled = true
			m := cfgMerchant(w.cfg, "alpha")
			m.CustomerAccountMode = billing.CustomerAccountModeShared
			setCfgMerchant(&w.cfg, "alpha", m)
			t.Cleanup(func() {
				_, err := w.pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{w.schema + "_network"}.Sanitize()+" CASCADE")
				require.NoError(t, err)
			})
		})
		status, raw := a.request(t, http.MethodGet, "/v1/network/profile", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var profile handlers.NetworkProfile
		require.NoError(t, json.Unmarshal(raw, &profile))
		require.Nil(t, profile.DefaultPaymentMethodID)
		net := internalengine.Graph(a.engine).Runtime.Network
		link, err := net.EnsureLink(t.Context(), network.EnsureLinkParams{
			ProfileID: profile.ID, MerchantID: a.alpha.MerchantID(), Method: network.LinkMethodCheckout,
		})
		require.NoError(t, err)
		_, err = a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
			CustomerID: link.CustomerID, Currency: "USD", Amount: decUSD(5_000_000), Source: "critical", SourceID: "s153",
		}})
		require.NoError(t, err)
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "shared-item", DisplayName: "Shared item", Ownership: catalog.OwnershipConsumable,
		})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: product.ID, Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(5_000_000)},
		})
		require.NoError(t, err)
		session, err := a.alpha.Checkouts().Create(t.Context(), billing.CreateCheckoutSessionParams{
			CustomerID: link.CustomerID, Lines: []billing.LineParams{{PriceID: price.ID}},
		}, openrails.WithIdempotencyKey("network-credit-session"))
		require.NoError(t, err)
		require.Equal(t, decUSD(0), session.AmountDue)

		status, raw = a.request(t, http.MethodPost, "/v1/network/checkout-sessions/"+session.ID.String()+"/pay", a.aliceToken,
			map[string]any{"expected_total": "0"}, map[string]string{"Idempotency-Key": "network-credit"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var result handlers.PayNetworkCheckoutResponse
		require.NoError(t, json.Unmarshal(raw, &result))
		require.Equal(t, billing.CheckoutSessionComplete, result.CheckoutSession.Status)
		require.Nil(t, result.PaymentMethodID)
		funds, err := invoke[*billing.CreditBalance](t.Context(), a.alpha, "GetCreditBalance", link.CustomerID, billing.GetCreditBalanceParams{Currency: "USD"})
		require.NoError(t, err)
		require.Equal(t, decUSD(0), funds.Balance)
	})

	t.Run("OR-J08-S150/a-credit-top-up-leaves-existing-promotional-credit-in-the-wallet", func(t *testing.T) {
		a, journal := newNMIWorld(t)
		customer := customerOf(a.alice)
		_, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
			CustomerID: customer, Currency: "USD", Amount: decUSD(4_000_000), FundingSource: billing.CreditGrantFundingPromotion,
			Source: "critical", SourceID: "s150",
		}})
		require.NoError(t, err)
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "deposit-s150", DisplayName: "Deposit S150", Ownership: catalog.OwnershipConsumable,
			CreditGrant: &catalog.CreditGrantSpec{Currency: "USD", FromPayment: true},
		})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: product.ID, Key: "top-up-s150", Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(5_000_000)},
		})
		require.NoError(t, err)
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines: []billing.LineParams{{PriceID: price.ID}},
		})
		require.Equal(t, http.StatusCreated, status, string(raw))
		session := readCheckout(t, raw)
		require.Equal(t, decUSD(0), session.CreditedAmount)
		require.Equal(t, decUSD(5_000_000), session.AmountDue)
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+session.ID.String()+"/pay", a.aliceToken, billing.PayParams{
			ExpectedTotal: session.AmountDue, Reusable: ptr(false),
			Payment: billing.PaymentParams{
				Token:          journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", CVV: "M", AVS: "Y"}),
				BillingDetails: billedTo("US", "10001"),
			},
		}, map[string]string{"Idempotency-Key": "s150-top-up"})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Equal(t, billing.CheckoutSessionComplete, readCheckout(t, raw).Status)
		sales := journal.core.Sales()
		require.Len(t, sales, 1)
		require.Equal(t, "5.00", sales[0].Amount)
		funds, err := invoke[*billing.CreditBalance](t.Context(), a.alpha, "GetCreditBalance", customer, billing.GetCreditBalanceParams{Currency: "USD"})
		require.NoError(t, err)
		require.Equal(t, decUSD(9_000_000), funds.Balance)
	})

	t.Run("OR-J08-S155/refunding-a-pack-withdraws-its-credit-across-checkout-returns", func(t *testing.T) {
		run := func(t *testing.T, order string) {
			a, journal := newNMIWorld(t)
			armDestructive(t, a, true)
			customer := customerOf(a.alice)
			pack, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
				Key: "lineage-pack", DisplayName: "Pack", Ownership: catalog.OwnershipConsumable,
				CreditGrant: &catalog.CreditGrantSpec{Currency: "USD", FromPayment: true, ExpiresAfterDays: ptr(30)},
			})
			require.NoError(t, err)
			price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
				ProductID: pack.ID, Key: "pack", Currency: "USD", Kind: "fixed",
				FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000)},
			})
			require.NoError(t, err)
			status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
				Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(decUSD(10_000_000)), Reusable: ptr(false),
				Payment: &billing.PaymentParams{
					Token:          journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", CVV: "M", AVS: "Y"}),
					BillingDetails: billedTo("US", "10001"),
				},
			}, map[string]string{"Idempotency-Key": "buy-pack"})
			require.Equal(t, http.StatusCreated, status, string(raw))
			purchase := readCheckout(t, raw)
			require.NotNil(t, purchase.Payment.PaymentID)
			grants := func() []billing.CreditGrant {
				t.Helper()
				page, err := invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), a.alpha, "ListCreditGrants", billing.CreditGrantListParams{
					CustomerID: customer, Currency: "USD",
				})
				require.NoError(t, err)
				return page.Items
			}
			original := grants()
			require.Len(t, original, 1)
			require.NotNil(t, original[0].ExpiresAt)
			credit := int64(10_000_000)
			if order == "partial-refund-then-two-returns" {
				partial, err := a.alpha.Payments().Refund(t.Context(), *purchase.Payment.PaymentID, billing.RefundPaymentParams{
					Amount: decUSD(2_000_000), Reason: "refund part of the pack",
				}, openrails.WithIdempotencyKey("partial-pack-refund"))
				require.NoError(t, err)
				require.Equal(t, billing.PaymentSucceeded, partial.Status)
				credit = 8_000_000
			}
			_, item := soleProduct(t, a, "lineage-item", amount("15 USD"), nil, nil)
			quote := func(key string) (string, billing.PayParams) {
				t.Helper()
				status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
					Lines: []billing.LineParams{{PriceID: item}},
				}, map[string]string{"Idempotency-Key": key})
				require.Equal(t, http.StatusCreated, status, string(raw))
				checkout := readCheckout(t, raw)
				require.Equal(t, decUSD(credit), checkout.CreditedAmount)
				require.Equal(t, decUSD(15_000_000-credit), checkout.AmountDue)
				return "/v1/me/checkout-sessions/" + checkout.ID.String() + "/pay", billing.PayParams{
					ExpectedTotal: checkout.AmountDue, Reusable: ptr(false), Payment: billing.PaymentParams{
						Token:          journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "1111", CVV: "M", AVS: "Z", Decline: "200"}),
						BillingDetails: billedTo("US", "10001"),
					},
				}
			}
			refund := func() billing.PaymentID {
				t.Helper()
				r, err := a.alpha.Payments().Refund(t.Context(), *purchase.Payment.PaymentID, billing.RefundPaymentParams{
					Full: true, Reason: "refund the pack",
				}, openrails.WithIdempotencyKey("refund-pack"))
				require.NoError(t, err)
				require.Equal(t, billing.PaymentSucceeded, r.Status)
				return r.ID
			}
			refundWhileDrawn := func(path string, pay billing.PayParams, key map[string]string, drawn billing.CreditGrant) billing.PaymentID {
				t.Helper()
				hold := journal.core.Hold(nmiSaleRequest, nmimock.HoldResponse)
				defer hold.Release()
				type reply struct {
					status int
					raw    []byte
					err    error
				}
				done := make(chan reply, 1)
				go func() {
					status, raw, err := a.do(t.Context(), http.MethodPost, path, a.aliceToken, pay, key)
					done <- reply{status, raw, err}
				}()
				select {
				case <-hold.Arrived():
				case <-time.After(5 * time.Second):
					t.Fatal("checkout sale did not arrive")
				}
				current := grants()[0]
				require.Equal(t, drawn.ID, current.ID)
				require.Equal(t, decUSD(0), current.RemainingAmount)
				reversed := refund()
				hold.Release()
				result := <-done
				require.NoError(t, result.err)
				require.Equal(t, http.StatusPaymentRequired, result.status, string(result.raw))
				return reversed
			}
			path, pay := quote("quote-first-draw")
			key := map[string]string{"Idempotency-Key": "decline-draw"}
			grantCount := 2
			var reversed billing.PaymentID
			if order == "refund-first" {
				reversed = refundWhileDrawn(path, pay, key, original[0])
			} else {
				status, raw = a.request(t, http.MethodPost, path, a.aliceToken, pay, key)
				require.Equal(t, http.StatusPaymentRequired, status, string(raw))
				returned := grants()
				require.Len(t, returned, 2)
				require.Equal(t, decUSD(credit), returned[0].RemainingAmount)
				switch order {
				case "partial-refund-then-two-returns":
					path, pay := quote("quote-second-draw")
					status, raw := a.request(t, http.MethodPost, path, a.aliceToken, pay,
						map[string]string{"Idempotency-Key": "decline-replacement-draw"})
					require.Equal(t, http.StatusPaymentRequired, status, string(raw))
					grantCount++
					again := grants()
					require.Len(t, again, grantCount)
					require.Equal(t, returned[0].ID, again[1].ID)
					require.Equal(t, decUSD(0), again[1].RemainingAmount)
					require.Equal(t, decUSD(credit), again[0].RemainingAmount)
					reversed = refund()
				case "refund-while-replacement-is-drawn":
					path, pay := quote("quote-second-draw")
					grantCount++
					reversed = refundWhileDrawn(path, pay, map[string]string{"Idempotency-Key": "decline-replacement-draw"}, returned[0])
				default:
					reversed = refund()
				}
			}
			require.Equal(t, reversed, refund())
			returned := grants()
			require.Len(t, returned, grantCount)
			require.NotEqual(t, original[0].ID, returned[0].ID)
			require.Equal(t, original[0].FundingSource, returned[0].FundingSource)
			require.NotNil(t, returned[0].ExpiresAt)
			sameInstant(t, *original[0].ExpiresAt, *returned[0].ExpiresAt)
			require.Equal(t, decUSD(credit), returned[0].RefundedAmount)
			for _, grant := range returned {
				require.Equal(t, decUSD(0), grant.RemainingAmount)
			}
			funds, err := a.alpha.Customers().GetCreditBalance(t.Context(), customer, billing.GetCreditBalanceParams{Currency: "USD"})
			require.NoError(t, err)
			require.Equal(t, decUSD(0), funds.Balance)
			booksAudited(t, a.world)
		}
		t.Run("return-first", func(t *testing.T) { run(t, "return-first") })
		t.Run("refund-first", func(t *testing.T) { run(t, "refund-first") })
		t.Run("partial-refund-then-two-returns", func(t *testing.T) { run(t, "partial-refund-then-two-returns") })
		t.Run("refund-while-replacement-is-drawn", func(t *testing.T) { run(t, "refund-while-replacement-is-drawn") })
	})

	t.Run("OR-J08-S151/a-late-checkout-charge-returns-credit-when-its-cash-refund-settles", func(t *testing.T) {
		a, provider := newPaymentWorld(t)
		armDestructive(t, a, true)
		fleet := quietFleet(t, a.world)
		provider.core.SendWebhooksTo(a.server.URL+"/v1/webhooks/stripe/acct_e2e", "whsec_critical_fixture")
		customer := customerOf(a.alice)
		_, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
			CustomerID: customer, Currency: "USD", Amount: decUSD(4_000_000), Source: "critical", SourceID: "s151",
		}})
		require.NoError(t, err)
		_, price := soleProduct(t, a, "late-credit-s151", amount("10 USD"), nil, nil)
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines: []billing.LineParams{{PriceID: price}},
		})
		require.Equal(t, http.StatusCreated, status, string(raw))
		session := readCheckout(t, raw)
		path := "/v1/me/checkout-sessions/" + session.ID.String()
		status, raw = a.request(t, http.MethodPost, path+"/pay", a.aliceToken, billing.PayParams{
			ExpectedTotal: decUSD(6_000_000), Payment: billing.PaymentParams{ReturnURL: alphaSite + "/paid"},
		}, map[string]string{"Idempotency-Key": "s151-hosted"})
		require.Equal(t, http.StatusOK, status, string(raw))
		waiting := readCheckout(t, raw)
		require.NotNil(t, waiting.Payment.NextAction)
		page := strings.TrimPrefix(*waiting.Payment.NextAction.URL, stripemock.CheckoutURL)

		refund := provider.core.Hold(stripeRefundPosts, stripemock.HoldRequest)
		t.Cleanup(refund.Release)
		a.clock.Advance(invoiceTTL)
		_, err = provider.core.CompleteCheckoutSession(t.Context(), page)
		require.NoError(t, err)
		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.provider_operation")
			select {
			case <-refund.Arrived():
				return true
			default:
				return false
			}
		}, 20*time.Second, 50*time.Millisecond)
		balance := func() catalog.Decimal {
			t.Helper()
			funds, err := invoke[*billing.CreditBalance](t.Context(), a.alpha, "GetCreditBalance", customer, billing.GetCreditBalanceParams{Currency: "USD"})
			require.NoError(t, err)
			return funds.Balance
		}
		require.Equal(t, decUSD(0), balance())
		closed, err := a.alpha.Checkouts().Get(t.Context(), session.ID)
		require.NoError(t, err)
		require.Equal(t, billing.CheckoutSessionExpired, closed.Status)
		require.Nil(t, closed.InvoiceID)

		refund.Release()
		eventually(t, func() bool { return balance() == decUSD(4_000_000) }, 20*time.Second, 50*time.Millisecond)
		require.Len(t, provider.core.Refunds(), 1)
	})
}
