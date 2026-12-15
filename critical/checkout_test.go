//go:build integration

package critical_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/stripemock"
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

		funds, err := invoke[*billing.CreditBalance](t.Context(), a.alpha, "GetCreditBalance", aliceID, billing.GetCreditBalanceParams{Currency: "USD"})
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

		funds, err := invoke[*billing.CreditBalance](t.Context(), a.alpha, "GetCreditBalance", aliceID, billing.GetCreditBalanceParams{Currency: "USD"})
		require.NoError(t, err)
		require.Equal(t, decUSD(5_000_000), funds.Balance)
	})

	// Expiring an abandoned checkout returns credit lapsing with each drawn grant
	// and never revives a grant that has already expired.
	t.Run("OR-J08-S143/an-abandoned-checkout-gives-credit-back-lapsing-with-the-grant-it-came-from", func(t *testing.T) {
		a, _ := newNMIWorld(t)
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
			{CustomerID: aliceID, Currency: "USD", Amount: decUSD(3_000_000), Source: "critical", SourceID: "s143-long", ExpiresAt: ptr(now.Add(10 * 24 * time.Hour))},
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
		require.Equal(t, decUSD(0), funds.Balance)

		a.clock.Advance(2 * time.Hour)
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+session.ID.String()+"/expire", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		expired := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionExpired, expired.Status)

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
}
