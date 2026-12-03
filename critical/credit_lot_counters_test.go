//go:build integration

package critical_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	moneybalance "github.com/open-rails/openrails/internal/modules/money/balance"
	"github.com/open-rails/openrails/internal/reconcile/converge"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/stretchr/testify/require"
)

// A credit lot's remaining units are its balance transactions: its deposit
// and what spends, expiries and withdrawals took. Its view reads them.
func TestCreditLotCounters(t *testing.T) {
	t.Run("OR-J22-S10/lot-view-equals-its-transactions", lotViewEqualsTransactions)
	t.Run("OR-J22-S11/refunded-credit-pack-raises-no-refunded-grant-finding", refundedPackRaisesNoGrantFinding)
	t.Run("OR-J22-S13/lapsed-lots-expire-only-what-they-hold", lapsedLotsExpireWhatTheyHold)
	t.Run("OR-J22-S63/expired-credit-follows-its-original-payment-through-dispute-recovery", expiredLotReversalView)
	t.Run("OR-J26-S62/fractional-cent-invoice-paid-by-card-books-its-change-as-a-bought-lot", usageInvoiceChangeIsBought)
}

// lotMatchesTransactions reads a lot and checks its remaining units against
// the transactions naming it, and its view against them.
func lotMatchesTransactions(t *testing.T, w *world, id billing.CreditGrantID) billing.CreditGrant {
	t.Helper()
	lot, err := invoke[*billing.CreditGrant](t.Context(), w.alpha, "GetCreditGrant", id)
	require.NoError(t, err)
	var units, remaining, logged int64
	var emptied bool
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT g.units, g.units_remaining, g.emptied_at IS NOT NULL, COALESCE(sum(x.amount), 0)::bigint"+
		" FROM "+pgx.Identifier{w.schema, "credit_lots"}.Sanitize()+" g LEFT JOIN "+pgx.Identifier{w.schema, "balance_transactions"}.Sanitize()+
		" x ON x.merchant_id = g.merchant_id AND x.lot_id = g.id WHERE g.merchant_id = $1 AND g.id = $2"+
		" GROUP BY g.units, g.units_remaining, g.emptied_at", w.alpha.MerchantID().UUID(), id.UUID()).
		Scan(&units, &remaining, &emptied, &logged))
	require.Equal(t, logged, remaining, "units_remaining is the lot's transactions")
	require.Equal(t, remaining == 0, emptied, "a lot is emptied exactly when nothing is left")
	require.Equal(t, units, lot.Amount)
	require.Equal(t, remaining, lot.RemainingAmount)
	require.Equal(t, lot.Amount, lot.SpentAmount+lot.ExpiredAmount+lot.RefundedAmount+lot.RemainingAmount,
		"what left the lot and what is left make up what it delivered")
	return *lot
}

func lotViewEqualsTransactions(t *testing.T) {
	m := newMixedSale(t)
	a := m.a
	w := a.world
	payment := m.buy(t, "lot-counters")
	purchased, err := invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), a.alpha, "ListCreditGrants", billing.CreditGrantListParams{CustomerID: m.customer, Currency: "USD"})
	require.NoError(t, err)
	require.Len(t, purchased.Items, 1)
	pack := purchased.Items[0]
	require.Equal(t, billing.CreditFundingPurchase, pack.FundingSource)
	require.NotNil(t, pack.PaidAmount)
	require.EqualValues(t, 10_000_000, *pack.PaidAmount, "the pack's line paid $10")
	require.Equal(t, catalog.Currency("USD"), *pack.PaidCurrency)
	require.Equal(t, payment.String(), *pack.SourceID, "a bought lot names its payment")

	expiring, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: m.customer, Currency: "USD", Amount: 3_000_000,
		Source: "critical", SourceID: "expiring", ExpiresAt: ptr(a.clock.Now().Add(2 * time.Minute))}})
	require.NoError(t, err)
	otherGrant, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: m.customer, Currency: "USD", Amount: 4_000_000,
		Source: "critical", SourceID: "otherGrant", FundingSource: billing.CreditGrantFundingPromotion}})
	require.NoError(t, err)
	require.Equal(t, billing.CreditFundingPromotion, otherGrant[0].FundingSource)
	require.Nil(t, otherGrant[0].PaidAmount, "a gift records no payment")
	balance(t, a.alpha, m.customer, 32_000_000, 0, 32_000_000)
	for _, id := range []billing.CreditGrantID{pack.ID, expiring[0].ID, otherGrant[0].ID} {
		lot := lotMatchesTransactions(t, w, id)
		require.Equal(t, billing.CreditGrantActive, lot.State)
		require.Equal(t, lot.Amount, lot.RemainingAmount)
	}

	// Spend: the soonest-expiring lot pays.
	compute, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "compute", DisplayName: "Compute"})
	require.NoError(t, err)
	_, err = setMeterAndPrice(t.Context(), a.alpha, "compute", billing.SetMeterParams{
		EventType: "compute", ValueProperty: "units", Aggregation: catalog.AggregationSum,
	}, billing.CreatePriceParams{Kind: catalog.PriceMetered, ProductID: compute.ID, Metered: &catalog.MeteredPrice{MeteredTerms: catalog.MeteredTerms{Pricing: catalog.RatePrice{Model: catalog.ModelDynamic}}}, Currency: "USD"},
	)
	require.NoError(t, err)
	spend(t, a.alpha, m.customer, "spend", 2_000_000)
	// A deposit posts nothing: the usage stays pending.
	a.clock.Advance(time.Second)
	topUp, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: m.customer, Currency: "USD", Amount: 1_000_000, Source: "critical", SourceID: "top-up"}})
	require.NoError(t, err)
	balance(t, a.alpha, m.customer, 31_000_000, 2_000_000, 33_000_000)
	lot := lotMatchesTransactions(t, w, expiring[0].ID)
	require.Zero(t, lot.SpentAmount)
	require.EqualValues(t, 3_000_000, lot.RemainingAmount)

	// Expiry: the usage before the lapse posts first and draws the lot; what
	// is left of it leaves it. The clock stays within the five minutes
	// payments may be dated ahead of the database's, for the chargeback below.
	a.clock.Advance(3 * time.Minute)
	require.False(t, runPass(t, quietFleet(t, w)), "the pass's look at the lapsed lot expires it")
	lot = lotMatchesTransactions(t, w, expiring[0].ID)
	require.EqualValues(t, 2_000_000, lot.SpentAmount)
	require.EqualValues(t, 1_000_000, lot.ExpiredAmount)
	require.Zero(t, lot.RemainingAmount)
	require.Equal(t, billing.CreditGrantExpired, lot.State)
	balance(t, a.alpha, m.customer, 30_000_000, 0, 30_000_000)

	// Refund: a chargeback of the invoice withdraws the pack, which reads
	// refunded while the unrelated gift stays spendable.
	charge, intent := m.charge(t, payment)
	dispute := stripemock.Object{"id": "dp_lot_counters", "object": "dispute", "amount": 10_000, "currency": "usd", "charge": charge, "payment_intent": intent, "status": "needs_response", "reason": "fraudulent"}
	m.notice(t, "evt_lot_counters_dispute", "charge.dispute.created", dispute)
	lot = lotMatchesTransactions(t, w, pack.ID)
	require.EqualValues(t, 25_000_000, lot.RefundedAmount)
	require.Zero(t, lot.SpentAmount)
	require.Equal(t, billing.CreditGrantRefunded, lot.State)
	require.EqualValues(t, 4_000_000, lotMatchesTransactions(t, w, otherGrant[0].ID).RemainingAmount)
	balance(t, a.alpha, m.customer, 5_000_000, 0, 5_000_000)

	// Recovery leaves the adjusted lot and the other available credit as they stood.
	dispute["status"] = "won"
	m.notice(t, "evt_lot_counters_dispute_won", "charge.dispute.closed", dispute)
	lot = lotMatchesTransactions(t, w, pack.ID)
	require.EqualValues(t, 25_000_000, lot.RefundedAmount)
	require.Zero(t, lot.RemainingAmount)
	require.Equal(t, billing.CreditGrantRefunded, lot.State)
	require.EqualValues(t, 4_000_000, lotMatchesTransactions(t, w, otherGrant[0].ID).RemainingAmount)
	balance(t, a.alpha, m.customer, 5_000_000, 0, 5_000_000)

	for _, id := range []billing.CreditGrantID{pack.ID, expiring[0].ID, otherGrant[0].ID, topUp[0].ID} {
		lotMatchesTransactions(t, w, id)
	}
	booksAudited(t, w)

	// The audit names a lot whose remaining units fell past its
	// transactions (its guard lets them fall).
	_, err = w.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{w.schema, "credit_lots"}.Sanitize()+" SET units_remaining = units_remaining - 1 WHERE merchant_id = $1 AND id = $2",
		a.alpha.MerchantID().UUID(), otherGrant[0].ID.UUID())
	require.NoError(t, err)
	output, err := hostCLIResult(t, w, "balance-audit", "--merchant", "id:"+a.alpha.MerchantID().String())
	require.Error(t, err)
	require.Contains(t, output, "lot "+otherGrant[0].ID.UUID().String())
}

// A refunded pack's lot is withdrawn, not a live grant whose payment was
// refunded: convergence raises no refunded-source finding for it.
func refundedPackRaisesNoGrantFinding(t *testing.T) {
	m := newMixedSale(t)
	a := m.a
	input := billing.CreateMyCheckoutSessionParams{Lines: m.lines[:1], ExpectedTotal: ptr(int64(10_000_000)), Reusable: ptr(true),
		Payment: &billing.PaymentParams{Token: m.p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "pack-only"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoice(t, a, raw)
	require.Equal(t, billing.InvoicePaid, invoice.Status)
	balance(t, a.alpha, m.customer, 25_000_000, 0, 25_000_000)
	refund, err := a.alpha.Payments().Refund(t.Context(), "pack-return", *invoice.Payment.PaymentID, billing.RefundPaymentParams{Full: true, Reason: "Return the pack"})
	require.NoError(t, err)
	require.Equal(t, billing.PaymentSucceeded, refund.Status)
	balance(t, a.alpha, m.customer, 0, 0, 0)
	lots, err := invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), a.alpha, "ListCreditGrants", billing.CreditGrantListParams{CustomerID: m.customer, Currency: "USD"})
	require.NoError(t, err)
	require.Len(t, lots.Items, 1)
	require.Equal(t, billing.CreditGrantRefunded, lotMatchesTransactions(t, a.world, lots.Items[0].ID).State)

	database, err := producerDB(a.pool, a.schema)
	require.NoError(t, err)
	ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
	customer := m.customer.UUID()
	_, err = converge.NewConvergeEngine(database, a.clock).Converge(ctx, converge.Scope{Merchant: a.alpha.MerchantID(), Customer: &customer})
	require.NoError(t, err)
	findings, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), a.alpha, "ListFindings", billing.FindingListParams{Type: "derive.grant.excess"})
	require.NoError(t, err)
	require.Empty(t, findings.Items, "a refunded pack is no live grant of a refunded payment")
}

// Two lots lapse before their expiry runs. Usage settled at the first lapse
// is drawn from the lots live just before it: all of the first, then the
// second. The second then expires only what is left of it; read stale, it
// would expire more than it holds.
func lapsedLotsExpireWhatTheyHold(t *testing.T) {
	w := newWorld(t)
	meterForCapture(t, w)
	customer := billing.CustomerID(uuid.New())
	grant := func(id string, amount int64, expires *time.Time) billing.CreditGrantID {
		lots, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: "USD", Amount: amount, Source: "critical", SourceID: id, ExpiresAt: expires}})
		require.NoError(t, err)
		return lots[0].ID
	}
	first := grant("first", 1000, ptr(w.clock.Now().Add(time.Hour)))
	second := grant("second", 1000, ptr(w.clock.Now().Add(2*time.Hour)))
	lasting := grant("lasting", 5000, nil)
	spend(t, w.alpha, customer, "used", 1500)
	balance(t, w.alpha, customer, 5500, 1500, 7000)

	// Both lapse with the usage unposted; the pass's look expires them.
	w.clock.Advance(3 * time.Hour)
	require.False(t, runPass(t, quietFleet(t, w)))

	early := lotMatchesTransactions(t, w, first)
	require.EqualValues(t, 1000, early.SpentAmount, "the usage drew the first lot, live just before its lapse")
	require.Zero(t, early.ExpiredAmount, "nothing was left of it to expire")
	late := lotMatchesTransactions(t, w, second)
	require.EqualValues(t, 500, late.SpentAmount, "then the second")
	require.EqualValues(t, 500, late.ExpiredAmount, "which expires only what is left of it")
	rest := lotMatchesTransactions(t, w, lasting)
	require.Zero(t, rest.SpentAmount)
	require.EqualValues(t, 5000, rest.RemainingAmount)
	balance(t, w.alpha, customer, 5000, 0, 5000)
	booksAudited(t, w)
}

// A usage invoice whose total is not a whole cent is charged the next cent up.
// The invoice is paid, and the change is a lot bought at face.
func usageInvoiceChangeIsBought(t *testing.T) {
	a, p, customer := usageBillingWorld(t, false)
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "fractional-compute", DisplayName: "Fractional compute"})
	require.NoError(t, err)
	_, err = setMeterAndPrice(t.Context(), a.alpha, "fraction", billing.SetMeterParams{EventType: "fraction", ValueProperty: "units", Aggregation: catalog.AggregationSum}, billing.CreatePriceParams{Kind: catalog.PriceMetered, ProductID: product.ID, Metered: &catalog.MeteredPrice{MeteredTerms: catalog.MeteredTerms{Pricing: catalog.RatePrice{Model: catalog.ModelPerUnit,
		PerUnit: &catalog.PerUnitPrice{UnitAmount: 1_234_567, DivideBy: 1}}}}, Currency: "USD"},
	)
	require.NoError(t, err)
	input := usageInput(customer, "fractional-work", 3)
	input.EventType = "fraction"
	oneUsage(t, a.alpha, input)
	fleet := startFleet(t, a.world)
	runUsageDue(t, fleet)
	a.clock.Advance(12 * time.Hour)
	runUsageDue(t, fleet)
	require.Eventually(t, func() bool {
		rows, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
		return err == nil && len(rows.Items) == 1 && rows.Items[0].Status == billing.InvoicePaid
	}, 15*time.Second, 20*time.Millisecond)
	invoice := oneUsageInvoice(t, a, customer)
	require.EqualValues(t, 3_703_701, invoice.Total)
	require.Zero(t, invoice.Usage.AmountDue)
	p.money(t, 1, 371)
	lots, err := invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), a.alpha, "ListCreditGrants", billing.CreditGrantListParams{CustomerID: customer, Currency: "USD"})
	require.NoError(t, err)
	require.Len(t, lots.Items, 1)
	change := lots.Items[0]
	require.Equal(t, billing.CreditFundingPurchase, change.FundingSource)
	require.EqualValues(t, 6_299, change.Amount, "$3.71 less the invoice's $3.703701")
	require.NotNil(t, change.PaidAmount)
	require.EqualValues(t, 6_299, *change.PaidAmount, "bought at face")
	lotMatchesTransactions(t, a.world, change.ID)
	balance(t, a.alpha, customer, 6_299, 0, 6_299)
	// The invoice's share of the $3.71 pays its owed, naming the payment.
	var paid int64
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT x.owed FROM "+booksTable(a.world, "balance_transactions")+" x JOIN "+booksTable(a.world, "payments")+" p"+
		" ON p.merchant_id = x.merchant_id AND p.id = x.payment_id WHERE x.merchant_id = $1 AND p.invoice_id = $2 AND x.type = 'owed_payment'",
		a.alpha.MerchantID().UUID(), invoice.ID.UUID()).Scan(&paid))
	require.EqualValues(t, -3_703_701, paid)
	require.Zero(t, held(t, a.alpha, "usage_receivable", "USD", window(a.world)))
	require.Equal(t, map[string]int64{"usage_revenue": 3_703_701}, revenueIn(t, a.alpha, window(a.world), "USD"))
	// The change is credit bought at face: sold, and held whole.
	require.EqualValues(t, 6_299, creditsSoldIn(t, a.alpha, window(a.world), "USD"))
	require.EqualValues(t, 6_299, held(t, a.alpha, "deferred_revenue_credit", "USD", window(a.world)))
	booksAudited(t, a.world)
}

func expiredLotReversalView(t *testing.T) {
	s := newCreditShop(t, func(w *world) { w.clock.Advance(-48 * time.Hour) })
	w := s.a.world
	payment, lot := s.buy(t, s.pack(t, "expiring-pack", 55_000_000, 50_000_000, 1), 50_000_000, "expiring-pack")
	w.clock.Advance(26 * time.Hour)
	require.NoError(t, booksTx(t, w, func(ctx context.Context, q *gen.Queries) error {
		_, err := moneybalance.New(q, w.alpha.MerchantID().UUID(), w.clock.Now).ExpireLapsed(ctx, s.customer.UUID(), "USD")
		return err
	}))
	read := lotMatchesTransactions(t, w, lot)
	require.EqualValues(t, 55_000_000, read.ExpiredAmount)
	_, reversal := s.chargeback(t, payment, "dp_expired_pack", 2500)
	read = lotMatchesTransactions(t, w, lot)
	require.EqualValues(t, 55_000_000, read.ExpiredAmount)
	require.Zero(t, read.RefundedAmount)
	s.recover(t, payment, reversal, 25_000_000, "dp_expired_pack_recovered")
	read = lotMatchesTransactions(t, w, lot)
	require.EqualValues(t, 55_000_000, read.ExpiredAmount)
	require.Zero(t, read.RefundedAmount)
	require.Zero(t, read.RemainingAmount)
	booksAudited(t, w)
}
