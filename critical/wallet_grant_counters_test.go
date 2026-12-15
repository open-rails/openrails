//go:build integration

package critical_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/reconcile/converge"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/stretchr/testify/require"
)

// A wallet grant's remaining units are its wallet transactions: its deposit
// and what spends, expiries and withdrawals took. Its view reads them.
func TestWalletGrantCounters(t *testing.T) {
	t.Run("OR-J22-S10/grant-view-equals-its-transactions", grantViewEqualsTransactions)
	t.Run("OR-J22-S11/refunded-credit-pack-raises-no-refunded-grant-incident", refundedPackRaisesNoGrantIncident)
	t.Run("OR-J22-S13/lapsed-grants-expire-only-what-they-hold", lapsedGrantsExpireWhatTheyHold)
	t.Run("OR-J22-S63/expired-credit-follows-its-original-payment-through-dispute-recovery", expiredGrantReversalView)
	t.Run("OR-J26-S62/fractional-cent-invoice-paid-by-card-leaves-its-rounding-with-the-charge-and-grants-nothing", usageInvoiceRoundingStays)
}

// grantMatchesTransactions reads a grant and checks its remaining units against
// the transactions naming it, and its view against them.
func grantMatchesTransactions(t *testing.T, w *world, id billing.CreditGrantID) billing.CreditGrant {
	t.Helper()
	grant, err := invoke[*billing.CreditGrant](t.Context(), w.alpha, "GetCreditGrant", id)
	require.NoError(t, err)
	var units, remaining, logged int64
	var emptied bool
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT g.amount, g.remaining, g.emptied_at IS NOT NULL, COALESCE(sum(x.amount), 0)::bigint"+
		" FROM "+pgx.Identifier{w.schema, "credit_grants"}.Sanitize()+" g LEFT JOIN "+pgx.Identifier{w.schema, "credit_transactions"}.Sanitize()+
		" x ON x.merchant_id = g.merchant_id AND x.grant_id = g.id WHERE g.merchant_id = $1 AND g.id = $2"+
		" GROUP BY g.amount, g.remaining, g.emptied_at", w.alpha.MerchantID().UUID(), id.UUID()).
		Scan(&units, &remaining, &emptied, &logged))
	require.Equal(t, logged, remaining, "remaining is the grant's transactions")
	require.Equal(t, remaining == 0, emptied, "a grant is emptied exactly when nothing is left")
	scale := decScale(t, w.alpha, string(grant.Currency))
	require.Equal(t, units, parseDec(t, grant.Amount, scale))
	require.Equal(t, remaining, parseDec(t, grant.RemainingAmount, scale))
	require.Equal(t, parseDec(t, grant.Amount, scale),
		parseDec(t, grant.SpentAmount, scale)+parseDec(t, grant.ExpiredAmount, scale)+parseDec(t, grant.RefundedAmount, scale)+parseDec(t, grant.RemainingAmount, scale),
		"what left the grant and what is left make up what it delivered")
	return *grant
}

func grantViewEqualsTransactions(t *testing.T) {
	m := newMixedSale(t)
	a := m.a
	w := a.world
	payment := m.buy(t, "grant-counters")
	purchased, err := invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), a.alpha, "ListCreditGrants", billing.CreditGrantListParams{CustomerID: m.customer, Currency: walletUnit})
	require.NoError(t, err)
	require.Len(t, purchased.Items, 1)
	pack := purchased.Items[0]
	require.Equal(t, billing.CreditFundingPurchase, pack.FundingSource)
	require.Equal(t, decUSD(10_000_000), pack.PaidAmount, "the pack's line paid $10")
	require.Equal(t, catalog.Currency("USD"), *pack.PaidCurrency)
	require.Equal(t, payment.String(), *pack.SourceID, "a bought grant names its payment")

	expiring, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: m.customer, Currency: walletUnit, Amount: decCredits(3_000_000),
		Source: "critical", SourceID: "expiring", ExpiresAt: ptr(a.clock.Now().Add(2 * time.Minute))}})
	require.NoError(t, err)
	otherGrant, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: m.customer, Currency: walletUnit, Amount: decCredits(4_000_000),
		Source: "critical", SourceID: "otherGrant", FundingSource: billing.CreditGrantFundingPromotion}})
	require.NoError(t, err)
	require.Equal(t, billing.CreditFundingPromotion, otherGrant[0].FundingSource)
	require.Equal(t, catalog.Decimal("0"), otherGrant[0].PaidAmount, "a gift records no payment")
	walletBalance(t, a.alpha, m.customer, 32_000_000, 0, 32_000_000)
	for _, id := range []billing.CreditGrantID{pack.ID, expiring[0].ID, otherGrant[0].ID} {
		grant := grantMatchesTransactions(t, w, id)
		require.Equal(t, billing.CreditGrantActive, grant.Status)
		require.Equal(t, grant.Amount, grant.RemainingAmount)
	}

	// Spend: the soonest-expiring grant pays.
	compute, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "compute", DisplayName: "Compute"})
	require.NoError(t, err)
	_, err = setMeterAndPrice(t.Context(), a.alpha, "compute", billing.SetMeterParams{
		EventType: "compute", ValueProperty: "units", Aggregation: catalog.AggregationSum,
	}, billing.CreatePriceParams{Kind: catalog.PriceMetered, ProductID: compute.ID, Metered: &catalog.MeteredPrice{MeteredTerms: catalog.MeteredTerms{Pricing: catalog.RatePrice{Model: catalog.ModelDynamic}}}, Currency: walletUnit},
	)
	require.NoError(t, err)
	spend(t, a.alpha, m.customer, "spend", 2_000_000)
	// A deposit posts nothing: the usage stays pending.
	a.clock.Advance(time.Second)
	topUp, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: m.customer, Currency: walletUnit, Amount: decCredits(1_000_000), Source: "critical", SourceID: "top-up"}})
	require.NoError(t, err)
	walletBalance(t, a.alpha, m.customer, 31_000_000, 2_000_000, 33_000_000)
	grant := grantMatchesTransactions(t, w, expiring[0].ID)
	require.Equal(t, decCredits(0), grant.SpentAmount)
	require.Equal(t, decCredits(3_000_000), grant.RemainingAmount)

	// Expiry: the usage before the lapse posts first and draws the grant; what
	// is left of it leaves it.
	a.clock.Advance(3 * time.Minute)
	require.False(t, runPass(t, quietFleet(t, w)), "the pass's look at the lapsed grant expires it")
	grant = grantMatchesTransactions(t, w, expiring[0].ID)
	require.Equal(t, decCredits(2_000_000), grant.SpentAmount)
	require.Equal(t, decCredits(1_000_000), grant.ExpiredAmount)
	require.Equal(t, decCredits(0), grant.RemainingAmount)
	require.Equal(t, billing.CreditGrantExpired, grant.Status)
	walletBalance(t, a.alpha, m.customer, 30_000_000, 0, 30_000_000)

	// Refund: a chargeback of the invoice withdraws the pack, which reads
	// refunded while the unrelated gift stays spendable.
	charge, intent := m.charge(t, payment)
	dispute := stripemock.Object{"id": "dp_grant_counters", "object": "dispute", "amount": 10_000, "currency": "usd", "charge": charge, "payment_intent": intent, "status": "needs_response", "reason": "fraudulent", "created": a.clock.Now().Unix()}
	m.notice(t, "evt_grant_counters_dispute", "charge.dispute.created", dispute)
	grant = grantMatchesTransactions(t, w, pack.ID)
	require.Equal(t, decCredits(25_000_000), grant.RefundedAmount)
	require.Equal(t, decCredits(0), grant.SpentAmount)
	require.Equal(t, billing.CreditGrantRefunded, grant.Status)
	require.Equal(t, decCredits(4_000_000), grantMatchesTransactions(t, w, otherGrant[0].ID).RemainingAmount)
	walletBalance(t, a.alpha, m.customer, 5_000_000, 0, 5_000_000)

	// Recovery leaves the adjusted grant and the other available credit as they stood.
	dispute["status"] = "won"
	m.notice(t, "evt_grant_counters_dispute_won", "charge.dispute.closed", dispute)
	grant = grantMatchesTransactions(t, w, pack.ID)
	require.Equal(t, decCredits(25_000_000), grant.RefundedAmount)
	require.Equal(t, decCredits(0), grant.RemainingAmount)
	require.Equal(t, billing.CreditGrantRefunded, grant.Status)
	require.Equal(t, decCredits(4_000_000), grantMatchesTransactions(t, w, otherGrant[0].ID).RemainingAmount)
	walletBalance(t, a.alpha, m.customer, 5_000_000, 0, 5_000_000)

	for _, id := range []billing.CreditGrantID{pack.ID, expiring[0].ID, otherGrant[0].ID, topUp[0].ID} {
		grantMatchesTransactions(t, w, id)
	}
	booksAudited(t, w)

	// The audit names a grant whose remaining amount fell past its
	// transactions (its guard lets it fall).
	_, err = w.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{w.schema, "credit_grants"}.Sanitize()+" SET remaining = remaining - 1 WHERE merchant_id = $1 AND id = $2",
		a.alpha.MerchantID().UUID(), otherGrant[0].ID.UUID())
	require.NoError(t, err)
	output, err := hostCLIResult(t, w, "balance-audit", "--merchant", "id:"+a.alpha.MerchantID().String())
	require.Error(t, err)
	require.Contains(t, output, "grant "+otherGrant[0].ID.UUID().String())
}

// A refunded pack's grant is withdrawn, not a live grant whose payment was
// refunded: convergence raises no excess-grant incident for it.
func refundedPackRaisesNoGrantIncident(t *testing.T) {
	m := newMixedSale(t)
	a := m.a
	input := billing.CreateMyCheckoutSessionParams{Lines: m.lines[:1], ExpectedTotal: ptr(decUSD(10_000_000)), Reusable: ptr(true),
		Payment: &billing.PaymentParams{Token: m.p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "pack-only"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoice(t, a, raw)
	require.Equal(t, billing.InvoicePaid, invoice.Status)
	walletBalance(t, a.alpha, m.customer, 25_000_000, 0, 25_000_000)
	refund, err := a.alpha.Payments().Refund(t.Context(), *invoice.Payment.PaymentID, billing.RefundPaymentParams{Full: true, Reason: "Return the pack"}, openrails.WithIdempotencyKey("pack-return"))
	require.NoError(t, err)
	require.Equal(t, billing.PaymentSucceeded, refund.Status)
	walletBalance(t, a.alpha, m.customer, 0, 0, 0)
	grants, err := invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), a.alpha, "ListCreditGrants", billing.CreditGrantListParams{CustomerID: m.customer, Currency: walletUnit})
	require.NoError(t, err)
	require.Len(t, grants.Items, 1)
	require.Equal(t, billing.CreditGrantRefunded, grantMatchesTransactions(t, a.world, grants.Items[0].ID).Status)

	database, err := producerDB(a.pool, a.schema)
	require.NoError(t, err)
	ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
	customer := m.customer.UUID()
	_, err = converge.NewConvergeEngine(database, a.clock).Converge(ctx, converge.Scope{Merchant: a.alpha.MerchantID(), Customer: &customer})
	require.NoError(t, err)
	require.Empty(t, incidentsOf(t, a.alpha, incidents.AccessUnjustified, converge.KindGrantExcess.Subject, ""), "a refunded pack is no live grant of a refunded payment")
}

// Two grants lapse before their expiry runs. Usage settled at the first lapse
// is drawn from the grants live just before it: all of the first, then the
// second. The second then expires only what is left of it; read stale, it
// would expire more than it holds.
func lapsedGrantsExpireWhatTheyHold(t *testing.T) {
	w := newWorld(t)
	meterForCapture(t, w)
	customer := billing.CustomerID(uuid.New())
	grant := func(id string, amount int64, expires *time.Time) billing.CreditGrantID {
		grants, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(amount), Source: "critical", SourceID: id, ExpiresAt: expires}})
		require.NoError(t, err)
		return grants[0].ID
	}
	first := grant("first", 1000, ptr(w.clock.Now().Add(time.Hour)))
	second := grant("second", 1000, ptr(w.clock.Now().Add(2*time.Hour)))
	lasting := grant("lasting", 5000, nil)
	spend(t, w.alpha, customer, "used", 1500)
	walletBalance(t, w.alpha, customer, 5500, 1500, 7000)

	// Both lapse with the usage unposted; the pass's look expires them.
	w.clock.Advance(3 * time.Hour)
	require.False(t, runPass(t, quietFleet(t, w)))

	early := grantMatchesTransactions(t, w, first)
	require.Equal(t, decCredits(1000), early.SpentAmount, "the usage drew the first grant, live just before its lapse")
	require.Equal(t, decCredits(0), early.ExpiredAmount, "nothing was left of it to expire")
	late := grantMatchesTransactions(t, w, second)
	require.Equal(t, decCredits(500), late.SpentAmount, "then the second")
	require.Equal(t, decCredits(500), late.ExpiredAmount, "which expires only what is left of it")
	rest := grantMatchesTransactions(t, w, lasting)
	require.Equal(t, decCredits(0), rest.SpentAmount)
	require.Equal(t, decCredits(5000), rest.RemainingAmount)
	walletBalance(t, w.alpha, customer, 5000, 0, 5000)
	booksAudited(t, w)
}

// A usage invoice whose total is not a whole cent is charged the next cent up.
// The invoice is paid; the rounding, below anything a rail refunds, stays
// with the charge, and nothing is granted: cash is never credit.
func usageInvoiceRoundingStays(t *testing.T) {
	a, p, customer := usageBillingWorld(t, false)
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "fractional-compute", DisplayName: "Fractional compute"})
	require.NoError(t, err)
	_, err = setMeterAndPrice(t.Context(), a.alpha, "fraction", billing.SetMeterParams{EventType: "fraction", ValueProperty: "units", Aggregation: catalog.AggregationSum}, billing.CreatePriceParams{Kind: catalog.PriceMetered, ProductID: product.ID, Metered: &catalog.MeteredPrice{MeteredTerms: catalog.MeteredTerms{Pricing: catalog.RatePrice{Model: catalog.ModelPerUnit,
		PerUnit: &catalog.PerUnitPrice{UnitAmount: decUSD(1_234_567), DivideBy: 1}}}}, Currency: "USD"},
	)
	require.NoError(t, err)
	input := usageInput(customer, "fractional-work", 3)
	input.EventType = "fraction"
	oneUsage(t, a.alpha, input)
	fleet := startFleet(t, a.world)
	runUsageDue(t, fleet)
	a.clock.Advance(12 * time.Hour)
	runUsageDue(t, fleet)
	eventually(t, func() bool {
		rows, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
		return err == nil && len(rows.Items) == 1 && rows.Items[0].Status == billing.InvoicePaid
	}, 15*time.Second, 20*time.Millisecond)
	invoice := oneUsageInvoice(t, a, customer)
	require.Equal(t, decUSD(3_703_701), invoice.Total)
	require.Equal(t, decUSD(0), invoice.Usage.AmountDue)
	p.money(t, 1, 371)
	noGrants(t, a.alpha, customer)
	// The $3.71 settled the invoice's $3.703701; its $0.006299 rounding is
	// no refund either.
	var paid, settled int64
	var payment uuid.UUID
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT id, amount, -receivable_change FROM "+booksTable(a.world, "payments")+
		" WHERE merchant_id = $1 AND invoice_id = $2 AND reversal_kind IS NULL", a.alpha.MerchantID().UUID(), invoice.ID.UUID()).Scan(&payment, &paid, &settled))
	require.Equal(t, [2]int64{3_710_000, 3_703_701}, [2]int64{paid, settled})
	require.Empty(t, overpaymentRefunds(t, a.world, customer))
	require.Zero(t, held(t, a.alpha, "usage_receivable", "USD", window(a.world)))
	require.Equal(t, map[string]int64{"usage_revenue": 3_703_701}, revenueIn(t, a.alpha, window(a.world), "USD"))
	require.Zero(t, creditsSoldIn(t, a.alpha, window(a.world), "USD"), "no credit is sold")
	require.Zero(t, held(t, a.alpha, "deferred_revenue_credit", "USD", window(a.world)))
	booksAudited(t, a.world)
}

func expiredGrantReversalView(t *testing.T) {
	s := newCreditShop(t)
	w := s.a.world
	payment, grant := s.buy(t, s.pack(t, "expiring-pack", 55_000_000, amount("50 USD"), 1), 50_000_000, "expiring-pack")
	w.clock.Advance(26 * time.Hour)
	require.NoError(t, booksTx(t, w, func(ctx context.Context, q *gen.Queries) error {
		_, err := ledger.NewBook(q, w.alpha.MerchantID().UUID(), w.clock.Now).ExpireLapsed(ctx, s.customer.UUID(), walletUnit)
		return err
	}))
	read := grantMatchesTransactions(t, w, grant)
	require.Equal(t, decCredits(55_000_000), read.ExpiredAmount)
	_, reversal := s.chargeback(t, payment, "dp_expired_pack", 2500)
	read = grantMatchesTransactions(t, w, grant)
	require.Equal(t, decCredits(55_000_000), read.ExpiredAmount)
	require.Equal(t, decCredits(0), read.RefundedAmount)
	s.recover(t, payment, reversal, 25_000_000, "dp_expired_pack_recovered")
	read = grantMatchesTransactions(t, w, grant)
	require.Equal(t, decCredits(55_000_000), read.ExpiredAmount)
	require.Equal(t, decCredits(0), read.RefundedAmount)
	require.Equal(t, decCredits(0), read.RemainingAmount)
	booksAudited(t, w)
}
