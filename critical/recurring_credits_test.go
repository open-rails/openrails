//go:build integration

package critical_test

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"
)

// The money charged and the service credit granted are deliberately different.
// Exercise the public purchase API and registered renewal/expiry workers.
func TestRecurringCredits(t *testing.T) {
	t.Run("OR-J22-S05/recurring-payment-grants-independent-service-credit", recurringCredits)
	t.Run("OR-J22-S310/a-credit-plan-renewal-is-charged-never-paid-from-other-credit", recurringCreditRenewalNeverDrawsOtherCredit)
}

func recurringCredits(t *testing.T) {
	a, provider := newPaymentWorld(t)
	armDestructive(t, a, true)
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
		Key: "monthly-credit", DisplayName: "Monthly service credits", Ownership: catalog.OwnershipUnique,
		CreditGrant: &catalog.CreditGrantSpec{Currency: "USD", Amount: ptr(money("25 USD")), ExpiresAfterDays: ptr(90)},
	})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
		ProductID: product.ID, Key: "monthly", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: money("20 USD"), BillingIntervalHours: ptr(720)},
	})
	require.NoError(t, err)
	token := provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
	input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(money("20 USD")), Reusable: ptr(true), Payment: &billing.PaymentParams{Token: token}}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "monthly-credit-purchase"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoice(t, a, raw)
	require.Equal(t, billing.InvoicePaid, invoice.Status)
	require.NotNil(t, invoice.Lines[0].SubscriptionID)
	customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
	balance(t, a.alpha, customer, amount("25 USD"), 0, amount("25 USD"))
	grantsPage, err := invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), a.alpha, "ListCreditGrants", billing.CreditGrantListParams{CustomerID: customer})
	require.NoError(t, err)
	require.Len(t, grantsPage.Items, 1)
	first := grantsPage.Items[0]
	require.Equal(t, billing.CreditFundingRecurring, first.FundingSource)
	require.Equal(t, money("25 USD"), first.Amount)
	require.Equal(t, money("20 USD"), first.PaidAmount)
	require.Equal(t, catalog.Currency("USD"), *first.PaidCurrency)
	sameInstant(t, first.EffectiveAt.AddDate(0, 0, 90), *first.ExpiresAt)
	require.Len(t, provider.effects(t), 1)
	require.EqualValues(t, 2000, provider.effects(t)[0].Amount, "Stripe charged $20, not the $25 service credit")

	sub, err := a.alpha.Subscriptions().Get(t.Context(), *invoice.Lines[0].SubscriptionID)
	require.NoError(t, err)
	// Existing accepted benefits survive a catalog edit before renewal.
	_, err = invoke[*billing.Product](t.Context(), a.alpha, "UpdateProduct", product.ID, billing.UpdateProductParams{
		CreditGrant: catalog.Value(catalog.CreditGrantSpec{Currency: "USD", Amount: ptr(money("99 USD")), ExpiresAfterDays: ptr(10)}),
	})
	require.NoError(t, err)
	due := *sub.CurrentPeriodEndsAt
	_, err = invoke[*billing.Product](t.Context(), a.alpha, "UpdateProduct", product.ID, billing.UpdateProductParams{CreditGrant: catalog.Null[catalog.CreditGrantSpec]()})
	require.Error(t, err, "an accepted credit subscription must not become an access product")
	_, err = invoke[*billing.Price](t.Context(), a.alpha, "UpdatePrice", price.ID, billing.UpdatePriceParams{Archived: catalog.Value(true)})
	require.NoError(t, err)
	_, err = invoke[*billing.Product](t.Context(), a.alpha, "UpdateProduct", product.ID, billing.UpdateProductParams{CreditGrant: catalog.Null[catalog.CreditGrantSpec]()})
	require.Error(t, err, "archiving the sale price cannot erase existing subscribers' credit promise")
	_, err = invoke[*billing.SubscriptionChangePreview](t.Context(), a.alpha, "PreviewSubscriptionChange", sub.ID, billing.ChangeSubscriptionParams{Quantity: ptr(2)})
	require.Error(t, err, "credit-plan changes are refused before charging")
	require.Len(t, provider.effects(t), 1)
	require.Equal(t, 30*24*time.Hour, due.Sub(*sub.CurrentPeriodStartsAt))
	provider.core.SetDecline("4242", "insufficient_funds")
	a.clock.advanceTo(due)
	fleet := startFleet(t, a.world)
	runRegistered(t, fleet, "openrails.billing_pass", 2)
	declined := subscriptionState(t, a, sub.ID, "past_due")
	require.NotNil(t, declined.Dunning)
	require.NotNil(t, declined.Dunning.NextRetryAt)
	balance(t, a.alpha, customer, amount("25 USD"), 0, amount("25 USD"))
	require.Len(t, provider.effects(t), 1, "a failed renewal grants no credit and collects no money")
	provider.core.SetDecline("4242", "")
	a.clock.advanceTo(*declined.Dunning.NextRetryAt)
	runRegistered(t, fleet, "openrails.billing_pass", 2)
	eventually(t, func() bool {
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		return err == nil && current.CurrentPeriodStartsAt != nil && current.CurrentPeriodStartsAt.Equal(due)
	}, 20*time.Second, 20*time.Millisecond)
	balance(t, a.alpha, customer, amount("50 USD"), 0, amount("50 USD"))
	runRegistered(t, fleet, "openrails.billing_pass", 2)
	balance(t, a.alpha, customer, amount("50 USD"), 0, amount("50 USD"))
	grantsPage, err = invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), a.alpha, "ListCreditGrants", billing.CreditGrantListParams{CustomerID: customer})
	require.NoError(t, err)
	require.Len(t, grantsPage.Items, 2, "each paid cycle funds exactly one wallet grant")
	for _, grant := range grantsPage.Items {
		require.Equal(t, billing.CreditFundingRecurring, grant.FundingSource)
		require.Equal(t, money("25 USD"), grant.Amount)
		require.Equal(t, money("20 USD"), grant.PaidAmount)
		sameInstant(t, grant.EffectiveAt.AddDate(0, 0, 90), *grant.ExpiresAt)
	}
	require.Len(t, provider.effects(t), 2)
	for _, effect := range provider.effects(t) {
		require.Equal(t, "charge", effect.Kind)
		require.EqualValues(t, 2000, effect.Amount)
	}

	// A full cash refund returns $20 and withdraws only the renewal cycle's own $25 grant.
	payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: customer})
	require.NoError(t, err)
	require.Len(t, payments.Items, 2)
	var renewalPayment billing.PaymentID
	for _, payment := range payments.Items {
		if payment.ID != *invoice.Payment.PaymentID {
			renewalPayment = payment.ID
		}
	}
	refund, err := a.alpha.Payments().Refund(t.Context(), renewalPayment, billing.RefundPaymentParams{Full: true, Reason: "Refund renewal"}, openrails.WithIdempotencyKey("credit-renewal-refund"))
	require.NoError(t, err)
	require.Equal(t, catalog.Decimal("-20"), refund.Amount)
	balance(t, a.alpha, customer, amount("25 USD"), 0, amount("25 USD"))
	replay, err := a.alpha.Payments().Refund(t.Context(), renewalPayment, billing.RefundPaymentParams{Full: true, Reason: "Refund renewal"}, openrails.WithIdempotencyKey("credit-renewal-refund"))
	require.NoError(t, err)
	require.Equal(t, refund.ID, replay.ID)
	balance(t, a.alpha, customer, amount("25 USD"), 0, amount("25 USD"))
	grantsAfterRefund, err := invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), a.alpha, "ListCreditGrants", billing.CreditGrantListParams{CustomerID: customer})
	require.NoError(t, err)
	require.Len(t, grantsAfterRefund.Items, 2)
	for _, grant := range grantsAfterRefund.Items {
		if grant.ID == first.ID {
			require.Equal(t, billing.CreditGrantActive, grant.Status)
			require.Equal(t, money("25 USD"), grant.RemainingAmount, "initial cycle's lot is untouched by renewal refund")
		} else {
			require.Equal(t, billing.CreditGrantRefunded, grant.Status)
			require.Equal(t, catalog.Decimal("0"), grant.RemainingAmount)
			require.Equal(t, money("25 USD"), grant.RefundedAmount)
		}
	}

	status, raw = a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/cancel", a.aliceToken, map[string]any{})
	require.Equal(t, http.StatusOK, status, string(raw))
	balance(t, a.alpha, customer, amount("25 USD"), 0, amount("25 USD"))
	// Advance past two 30-day billing periods while the initial 90-day grant is
	// still unexpired: single-wallet read and staff customer reads all count it.
	a.clock.advanceTo(first.EffectiveAt.AddDate(0, 0, 65))
	balance(t, a.alpha, customer, amount("25 USD"), 0, amount("25 USD"))
	gotCustomer, err := a.alpha.Customers().Get(t.Context(), customer)
	require.NoError(t, err)
	var foundWallet *billing.CreditBalance
	for i := range gotCustomer.CreditBalances {
		if gotCustomer.CreditBalances[i].Currency == "USD" {
			foundWallet = &gotCustomer.CreditBalances[i]
		}
	}
	require.NotNil(t, foundWallet)
	require.Equal(t, money("25 USD"), foundWallet.Balance, "staff customer read counts unexpired grant two periods old")
	require.Equal(t, money("25 USD"), foundWallet.AvailableAmount)
	listedCustomers, err := invoke[*billing.ListPage[billing.Customer]](t.Context(), a.alpha, "ListCustomers", billing.CustomerListParams{PageRequest: billing.PageRequest{Limit: 10}})
	require.NoError(t, err)
	var listedWallet *billing.CreditBalance
	for _, c := range listedCustomers.Items {
		if c.ID == customer {
			for i := range c.CreditBalances {
				if c.CreditBalances[i].Currency == "USD" {
					listedWallet = &c.CreditBalances[i]
				}
			}
		}
	}
	require.NotNil(t, listedWallet)
	require.Equal(t, money("25 USD"), listedWallet.Balance, "staff customer list counts unexpired grant two periods old")
	require.Equal(t, money("25 USD"), listedWallet.AvailableAmount)
	a.clock.advanceTo(*first.ExpiresAt)
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	balance(t, a.alpha, customer, 0, 0, 0)
	runRegistered(t, fleet, "openrails.billing_pass", 2)
	require.Len(t, provider.effects(t), 3, "cancellation stops future payments without taking away paid credits")
	booksAudited(t, a.world)
}

// Renewing a recurring credit plan charges the card and funds the cycle's new
// recurring credit lot instead of drawing from other credit the customer holds.
func recurringCreditRenewalNeverDrawsOtherCredit(t *testing.T) {
	a, provider := newPaymentWorld(t)
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
		Key: "monthly-credit-s310", DisplayName: "Monthly service credits S310", Ownership: catalog.OwnershipUnique,
		CreditGrant: &catalog.CreditGrantSpec{Currency: "USD", Amount: ptr(money("25 USD")), ExpiresAfterDays: ptr(90)},
	})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
		ProductID: product.ID, Key: "monthly-s310", Currency: "USD", Kind: "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: money("20 USD"), BillingIntervalHours: ptr(720)},
	})
	require.NoError(t, err)
	token := provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
	input := billing.CreateMyCheckoutSessionParams{
		Lines:         []billing.LineParams{{PriceID: price.ID}},
		ExpectedTotal: ptr(money("20 USD")),
		Reusable:      ptr(true),
		Payment:       &billing.PaymentParams{Token: token},
	}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "s310-credit-purchase"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoice(t, a, raw)
	require.Equal(t, billing.InvoicePaid, invoice.Status)
	require.NotNil(t, invoice.Lines[0].SubscriptionID)
	customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
	balance(t, a.alpha, customer, amount("25 USD"), 0, amount("25 USD"))
	grantsPage, err := invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), a.alpha, "ListCreditGrants", billing.CreditGrantListParams{CustomerID: customer, Currency: "USD"})
	require.NoError(t, err)
	require.Len(t, grantsPage.Items, 1)
	require.Equal(t, billing.CreditFundingRecurring, grantsPage.Items[0].FundingSource)

	staffCreated, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
		CustomerID: customer, Currency: "USD", Amount: money("50 USD"), Source: "critical", SourceID: "s310",
	}})
	require.NoError(t, err)
	require.Len(t, staffCreated, 1)
	staffGrant := staffCreated[0]

	sub, err := a.alpha.Subscriptions().Get(t.Context(), *invoice.Lines[0].SubscriptionID)
	require.NoError(t, err)
	require.NotNil(t, sub.CurrentPeriodEndsAt)
	due := *sub.CurrentPeriodEndsAt

	a.clock.advanceTo(due)
	fleet := startFleet(t, a.world)
	runRegistered(t, fleet, "openrails.billing_pass", 2)
	eventually(t, func() bool {
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		return err == nil && current.CurrentPeriodStartsAt != nil && current.CurrentPeriodStartsAt.Equal(due)
	}, 20*time.Second, 20*time.Millisecond)

	effects := provider.effects(t)
	require.Len(t, effects, 2)
	for _, effect := range effects {
		require.Equal(t, "charge", effect.Kind)
		require.EqualValues(t, 2000, effect.Amount)
	}

	grantsPage, err = invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), a.alpha, "ListCreditGrants", billing.CreditGrantListParams{CustomerID: customer, Currency: "USD"})
	require.NoError(t, err)
	var gotStaff *billing.CreditGrant
	var recurringLots []billing.CreditGrant
	for i := range grantsPage.Items {
		g := &grantsPage.Items[i]
		if g.ID == staffGrant.ID {
			gotStaff = g
		}
		if g.FundingSource == billing.CreditFundingRecurring {
			recurringLots = append(recurringLots, *g)
		}
	}
	require.NotNil(t, gotStaff)
	require.Equal(t, money("50 USD"), gotStaff.RemainingAmount)
	require.Len(t, recurringLots, 2)
	for _, lot := range recurringLots {
		require.Equal(t, money("25 USD"), lot.Amount)
		require.Equal(t, money("20 USD"), lot.PaidAmount)
	}
	balance(t, a.alpha, customer, amount("100 USD"), 0, amount("100 USD"))
	booksAudited(t, a.world)
}

// A renewal's lot reverses, recognises and lapses as a pack does, in a
// currency or a merchant's unit; a migration that would cut it takes the
// notice a price rise takes.
func TestRecurringCreditLots(t *testing.T) {
	t.Run("OR-J22-S309/recurring-lots-reverse-recognise-and-lapse-and-a-migration-cutting-them-gives-notice", func(t *testing.T) {
		t.Run("a-chargeback-withdraws-the-renewal-lot-and-a-won-dispute-reissues-none", recurringLotChargeback)
		t.Run("a-partial-refund-after-spending-withdraws-the-renewal-lot-pro-rata", recurringLotPartialRefund)
		t.Run("a-gold-lot-renews-releases-at-its-rate-and-lapses-to-breakage", recurringUnitLot)
		t.Run("a-migration-cutting-credit-waits-out-the-notice-and-a-cut-under-it-is-refused", recurringCreditMigrationNotice)
	})
}

// creditPlan is alice on $20 every 30 days, each paid cycle granting a lot
// of credit, bought with a kept card; the engine renews it.
type creditPlan struct {
	a        *authorityWorld
	p        *providerLedger
	customer billing.CustomerID
	product  *billing.Product
	price    *billing.Price
	sub      *billing.Subscription
	payments []billing.PaymentID
	fleet    *river.Client[pgx.Tx]
}

func newCreditPlan(t *testing.T, a *authorityWorld, p *providerLedger, credit catalog.CreditGrantSpec) *creditPlan {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
		Key: "monthly-credit", DisplayName: "Monthly credit", Ownership: catalog.OwnershipUnique, CreditGrant: &credit,
	})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "monthly", Currency: "USD", Kind: "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: money("20 USD"), BillingIntervalHours: ptr(720)}})
	require.NoError(t, err)
	input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(money("20 USD")), Reusable: ptr(true),
		Payment: &billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "credit-plan-purchase"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoice(t, a, raw)
	require.Equal(t, billing.InvoicePaid, invoice.Status)
	require.NotNil(t, invoice.Lines[0].SubscriptionID)
	require.NotNil(t, invoice.Payment.PaymentID)
	sub, err := a.alpha.Subscriptions().Get(t.Context(), *invoice.Lines[0].SubscriptionID)
	require.NoError(t, err)
	return &creditPlan{a: a, p: p, customer: billing.CustomerID(uuid.MustParse(a.alice.ID)), product: product, price: price, sub: sub,
		payments: []billing.PaymentID{*invoice.Payment.PaymentID}}
}

// renew runs the plan's next renewal onto price and answers its payment.
func (c *creditPlan) renew(t *testing.T, price billing.PriceID) billing.PaymentID {
	t.Helper()
	current, err := c.a.alpha.Subscriptions().Get(t.Context(), c.sub.ID)
	require.NoError(t, err)
	if c.fleet == nil {
		c.fleet = startFleet(t, c.a.world)
	}
	renewTo(t, c.a, c.fleet, *current.CurrentPeriodEndsAt, map[billing.SubscriptionID]billing.PriceID{c.sub.ID: price})
	payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), c.a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: c.customer})
	require.NoError(t, err)
	for _, payment := range payments.Items {
		if !slices.Contains(c.payments, payment.ID) {
			c.payments = append(c.payments, payment.ID)
			return payment.ID
		}
	}
	t.Fatal("the renewal made no payment")
	return billing.PaymentID{}
}

// lot is the wallet grant payment funded.
func (c *creditPlan) lot(t *testing.T, payment billing.PaymentID) billing.CreditGrant {
	t.Helper()
	grants, err := invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), c.a.alpha, "ListCreditGrants", billing.CreditGrantListParams{CustomerID: c.customer, SourceID: payment.String()})
	require.NoError(t, err)
	for _, grant := range grants.Items {
		if grant.SourceID != nil && *grant.SourceID == payment.String() {
			require.Equal(t, billing.CreditFundingRecurring, grant.FundingSource)
			return grant
		}
	}
	t.Fatalf("no lot for payment %s", payment)
	return billing.CreditGrant{}
}

// spend draws alice's grants in currency as every spend does: soonest expiry
// first.
func (c *creditPlan) spend(t *testing.T, currency string, amount int64, key string) {
	t.Helper()
	w := c.a.world
	require.NoError(t, booksTx(t, w, func(ctx context.Context, q *gen.Queries) error {
		_, err := ledger.NewBook(q, w.alpha.MerchantID().UUID(), w.clock.Now).Spend(ctx, c.customer.UUID(), currency, amount, c.customer.String(), "critical",
			ledger.Coord{Operation: ledger.OpCapture, Source: "critical", SourceID: key})
		return err
	}))
}

// A $20 chargeback of the renewal withdraws its own $25 lot, unspent, so no
// revenue: its deferral leaves with the cash. Winning the dispute brings the
// cash back and reissues no credit. The first cycle's lot is untouched.
func recurringLotChargeback(t *testing.T) {
	a, p := newPaymentWorld(t)
	c := newCreditPlan(t, a, p, catalog.CreditGrantSpec{Currency: "USD", Amount: ptr(money("25 USD")), ExpiresAfterDays: ptr(90)})
	renewal := c.renew(t, c.price.ID)
	first, lot := c.lot(t, c.payments[0]), c.lot(t, renewal)
	balance(t, a.alpha, c.customer, amount("50 USD"), 0, amount("50 USD"))
	require.EqualValues(t, amount("40 USD"), held(t, a.alpha, "deferred_revenue_credit", "USD", window(a.world)), "each cycle's $20 waits for its lot to be spent")

	m := &mixedSale{a: a, p: p}
	charge, intent := m.charge(t, renewal)
	dispute := stripemock.Object{"id": "dp_recurring_lot", "object": "dispute", "amount": 2000, "currency": "usd", "charge": charge, "payment_intent": intent, "status": "needs_response", "reason": "fraudulent", "created": a.clock.Now().Unix()}
	m.notice(t, "evt_recurring_lot_dispute", "charge.dispute.created", dispute)
	read, err := a.alpha.Payments().Get(t.Context(), renewal)
	require.NoError(t, err)
	require.Len(t, read.Refunds, 1, "the chargeback is recorded")
	require.Equal(t, billing.PaymentChargeback, read.Refunds[0].Kind)
	require.Equal(t, decUSD(-20_000_000), read.Refunds[0].Amount)
	require.Equal(t, []int64{-amount("25 USD")}, grantTransactions(t, a.world, lot.ID, "refund"), "the chargeback withdraws the renewal's own lot")
	require.Empty(t, grantTransactions(t, a.world, first.ID, "refund"), "the first cycle's lot is untouched")
	balance(t, a.alpha, c.customer, amount("25 USD"), 0, amount("25 USD"))
	require.Empty(t, revenueIn(t, a.alpha, window(a.world), "USD"), "an unspent lot earned nothing, so nothing is taken back")
	require.EqualValues(t, amount("20 USD"), held(t, a.alpha, "deferred_revenue_credit", "USD", window(a.world)), "the first cycle's $20 is still deferred")

	dispute["status"] = "won"
	m.notice(t, "evt_recurring_lot_dispute_won", "charge.dispute.closed", dispute)
	read, err = a.alpha.Payments().Get(t.Context(), renewal)
	require.NoError(t, err)
	require.Len(t, read.Refunds, 2, "the won dispute is recorded")
	require.Equal(t, []int64{-amount("25 USD")}, grantTransactions(t, a.world, lot.ID, "refund"), "the won dispute reissues no credit")
	balance(t, a.alpha, c.customer, amount("25 USD"), 0, amount("25 USD"))
	require.Empty(t, revenueIn(t, a.alpha, window(a.world), "USD"))
	require.EqualValues(t, amount("20 USD"), held(t, a.alpha, "deferred_revenue_credit", "USD", window(a.world)))
	booksAudited(t, a.world)
}

// Each $25 lot is worth $20: a credit releases $0.80. $30 spends the first
// lot, which lapses sooner, and 5 of the renewal's. A $10 refund of the
// renewal withdraws 12.5 of the renewal lot's 20 unspent and takes deferred
// money only.
func recurringLotPartialRefund(t *testing.T) {
	a, p := newPaymentWorld(t)
	armDestructive(t, a, true)
	c := newCreditPlan(t, a, p, catalog.CreditGrantSpec{Currency: "USD", Amount: ptr(money("25 USD")), ExpiresAfterDays: ptr(90)})
	renewal := c.renew(t, c.price.ID)
	first, lot := c.lot(t, c.payments[0]), c.lot(t, renewal)
	c.spend(t, "USD", amount("30 USD"), "thirty")
	balance(t, a.alpha, c.customer, amount("20 USD"), 0, amount("20 USD"))
	require.Equal(t, map[string]int64{"usage_revenue": amount("24 USD")}, revenueIn(t, a.alpha, window(a.world), "USD"), "the first lot's $20 and 5 credits of the renewal's")
	require.EqualValues(t, amount("16 USD"), held(t, a.alpha, "deferred_revenue_credit", "USD", window(a.world)))

	refund, err := a.alpha.Payments().Refund(t.Context(), renewal, billing.RefundPaymentParams{Amount: decUSD(10_000_000), Reason: "Half back"}, openrails.WithIdempotencyKey("renewal-half-back"))
	require.NoError(t, err)
	require.Equal(t, billing.PaymentSucceeded, refund.Status)
	require.Equal(t, decUSD(-10_000_000), refund.Amount)
	require.Equal(t, []int64{-amount("12.5 USD")}, grantTransactions(t, a.world, lot.ID, "refund"), "half its price withdraws half its credit, all unspent")
	require.Empty(t, grantTransactions(t, a.world, first.ID, "refund"), "another cycle's lot is not this refund's")
	balance(t, a.alpha, c.customer, amount("7.5 USD"), 0, amount("7.5 USD"))
	require.Equal(t, map[string]int64{"usage_revenue": amount("24 USD")}, revenueIn(t, a.alpha, window(a.world), "USD"), "the refund took deferred money only")
	require.EqualValues(t, amount("6 USD"), held(t, a.alpha, "deferred_revenue_credit", "USD", window(a.world)), "7.5 credits left are worth $6")
	booksAudited(t, a.world)
}

// 100 GOLD (whole coins) each $20 cycle: a coin is worth $0.20. 150 spend
// the first lot and half the renewal's; canceled, the renewal's 50 left lapse
// as breakage and no third cycle is charged.
func recurringUnitLot(t *testing.T) {
	s, p := unitPaymentWorld(t)
	a := s.a
	c := newCreditPlan(t, a, p, catalog.CreditGrantSpec{Currency: "GOLD", Amount: ptr(decIn(100, "GOLD")), ExpiresAfterDays: ptr(45)})
	balanceIn(t, a.alpha, c.customer, "GOLD", 100, 0, 100)
	renewal := c.renew(t, c.price.ID)
	lot := c.lot(t, renewal)
	require.Equal(t, decIn(100, "GOLD"), lot.Amount)
	require.Equal(t, money("20 USD"), lot.PaidAmount)
	sameInstant(t, lot.EffectiveAt.AddDate(0, 0, 45), *lot.ExpiresAt)
	balanceIn(t, a.alpha, c.customer, "GOLD", 200, 0, 200)
	require.EqualValues(t, amount("40 USD"), held(t, a.alpha, "deferred_revenue_credit", "USD", window(a.world)))

	c.spend(t, "GOLD", 150, "gold-150")
	balanceIn(t, a.alpha, c.customer, "GOLD", 50, 0, 50)
	require.Equal(t, map[string]int64{"usage_revenue": amount("30 USD")}, revenueIn(t, a.alpha, window(a.world), "USD"))
	require.EqualValues(t, amount("10 USD"), held(t, a.alpha, "deferred_revenue_credit", "USD", window(a.world)))

	status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+c.sub.ID.String()+"/cancel", a.aliceToken, map[string]any{})
	require.Equal(t, http.StatusOK, status, string(raw))
	a.clock.advanceTo(*lot.ExpiresAt)
	runRegistered(t, c.fleet, "openrails.billing_pass", 1)
	balanceIn(t, a.alpha, c.customer, "GOLD", 0, 0, 0)
	require.Equal(t, []int64{-50}, grantTransactions(t, a.world, lot.ID, "expire"))
	require.Equal(t, map[string]int64{"usage_revenue": amount("30 USD"), "breakage_revenue": amount("10 USD")}, revenueIn(t, a.alpha, window(a.world), "USD"))
	require.Zero(t, held(t, a.alpha, "deferred_revenue_credit", "USD", window(a.world)))
	require.Equal(t, []int64{2000, 2000}, effectAmounts(t, p), "canceled, it charges no third cycle")
	booksAudited(t, a.world)
}

// Alice accepted $25 of credit for 90 days. A migration to $18 needs no
// notice while the credit stays or grows; once the credit is cut it waits out
// the notice window, so her first renewal keeps her terms and the second
// moves. While it is live the credit may grow, never shrink.
func recurringCreditMigrationNotice(t *testing.T) {
	a, p := newPaymentWorld(t, func(w *world) {
		m := cfgMerchant(w.cfg, "alpha")
		m.RepriceNoticeWindowDays = ptr(30)
		setCfgMerchant(&w.cfg, "alpha", m)
	})
	c := newCreditPlan(t, a, p, catalog.CreditGrantSpec{Currency: "USD", Amount: ptr(money("25 USD")), ExpiresAfterDays: ptr(90)})
	lower, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: c.product.ID, Key: "monthly-lower", Currency: "USD", Kind: "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: money("18 USD"), BillingIntervalHours: ptr(720)}})
	require.NoError(t, err)
	credit := func(written string, days int) error {
		_, err := invoke[*billing.Product](t.Context(), a.alpha, "UpdateProduct", c.product.ID, billing.UpdateProductParams{
			CreditGrant: catalog.Value(catalog.CreditGrantSpec{Currency: "USD", Amount: ptr(money(written)), ExpiresAfterDays: ptr(days)}),
		})
		return err
	}
	params := billing.CreatePriceMigrationParams{FromPriceID: c.price.ID, ToPriceID: lower.ID}
	notice := func() bool {
		preview, err := a.alpha.Catalog().PreviewMigration(t.Context(), params)
		require.NoError(t, err)
		require.Equal(t, 1, preview.Scheduled)
		return preview.NoticeEndsAt != nil
	}
	require.False(t, notice(), "a lower price with the credit she accepted needs no notice")
	require.NoError(t, credit("30 USD", 120))
	require.False(t, notice(), "more credit needs none")
	for _, cut := range []struct {
		written string
		days    int
		what    string
	}{{"20 USD", 120, "a smaller amount"}, {"30 USD", 60, "a shorter expiry"}, {"10 USD", 30, "both"}} {
		require.NoError(t, credit(cut.written, cut.days))
		require.True(t, notice(), "%s than she accepted is a cut", cut.what)
	}

	// An hour in, the window ends an hour past the first renewal.
	a.clock.Advance(time.Hour)
	migration, err := a.alpha.Catalog().Migrate(t.Context(), params)
	require.NoError(t, err)
	require.Equal(t, 1, migration.Scheduled)
	first, second := *c.sub.CurrentPeriodEndsAt, c.sub.CurrentPeriodEndsAt.Add(720*time.Hour)
	require.NotNil(t, migration.NoticeEndsAt, "a lower price that cuts credit takes the notice a rise takes")
	require.True(t, migration.NoticeEndsAt.After(first) && migration.NoticeEndsAt.Before(second), "%s", migration.NoticeEndsAt)
	refusal := requireCode(t, credit("5 USD", 30), billing.CodeResourceConflict)
	require.Contains(t, refusal.Message, "price migration", "its notice was decided on the credit as it stood")
	require.NoError(t, credit("12 USD", 30), "more credit needs no new notice")

	kept := c.lot(t, c.renew(t, c.price.ID))
	require.Equal(t, money("25 USD"), kept.Amount, "inside the window the renewal keeps what she accepted")
	require.Equal(t, money("20 USD"), kept.PaidAmount)
	sameInstant(t, kept.EffectiveAt.AddDate(0, 0, 90), *kept.ExpiresAt)
	noticesTold(t, c.fleet)
	moved := c.lot(t, c.renew(t, lower.ID))
	require.Equal(t, money("12 USD"), moved.Amount, "the move takes the credit as it stands")
	require.Equal(t, money("18 USD"), moved.PaidAmount)
	sameInstant(t, moved.EffectiveAt.AddDate(0, 0, 30), *moved.ExpiresAt)
	require.Equal(t, []int64{2000, 2000, 1800}, effectAmounts(t, p))
	booksAudited(t, a.world)
}
