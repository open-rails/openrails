//go:build integration

package critical_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/stripemock"
)

// A wallet grant's money, read from its units' movements: a paid grant is worth
// its price at its rate, recognised as its units are spent or lapse; a gift
// is worth nothing. Amounts are micros of USD.
func TestCreditBooks(t *testing.T) {
	t.Run("OR-J40-S10/a-pack-releases-its-price-at-its-rate-and-the-last-credit-the-remainder", packReleasesAtItsRate)
	t.Run("OR-J40-S11/credit-expiry-releases-the-unspent-value-to-breakage", creditBreakage)
	t.Run("OR-J40-S12/what-a-wallet-cannot-pay-is-its-overdraft-never-owed-and-the-next-credit-settles-it", giftSettlesOverdraft)
	t.Run("OR-J40-S13/refunds-of-unspent-and-spent-credit-and-a-won-dispute", creditRefundsAndWonDispute)
	t.Run("OR-J40-S89/a-refund-of-a-partly-spent-pack-withdraws-only-its-own-rest-and-leaves-other-packs-and-gifts", refundWithdrawsOwnGrant)
}

// creditShop sells packs of CREDITS for USD by card.
type creditShop struct {
	a        *authorityWorld
	p        *providerLedger
	customer billing.CustomerID
	fleet    *river.Client[pgx.Tx]
}

func newCreditShop(t *testing.T, configure ...func(*world)) *creditShop {
	t.Helper()
	a, p := newPaymentWorld(t, configure...)
	armDestructive(t, a, true)
	meterForCapture(t, a.world)
	return &creditShop{a: a, p: p, customer: billing.CustomerID(uuid.MustParse(a.alice.ID))}
}

// newPostingShop is a credit shop whose usage is billed as it settles.
func newPostingShop(t *testing.T) *creditShop {
	t.Helper()
	return newCreditShop(t)
}

// pack is a product granting credits for a price.
func (s *creditShop) pack(t *testing.T, key string, credits, price int64, days int) billing.PriceID {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), s.a.alpha, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: key, Ownership: catalog.OwnershipConsumable,
		CreditGrant: &catalog.CreditGrantSpec{Currency: walletUnit, Amount: ptr(decCredits(credits)), ExpiresAfterDays: ptr(days)}})
	require.NoError(t, err)
	created, err := invoke[*billing.Price](t.Context(), s.a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: key, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(price)}})
	require.NoError(t, err)
	return created.ID
}

// buy pays for one pack by card and returns its payment and its grant.
func (s *creditShop) buy(t *testing.T, price billing.PriceID, total int64, key string) (billing.PaymentID, billing.CreditGrantID) {
	t.Helper()
	input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price}}, ExpectedTotal: ptr(decUSD(total)), Reusable: ptr(true),
		Payment: &billing.PaymentParams{Token: s.p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
	status, raw := s.a.request(t, http.MethodPost, "/v1/me/checkout-sessions", s.a.aliceToken, input, map[string]string{"Idempotency-Key": key})
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoice(t, s.a, raw)
	require.Equal(t, billing.InvoicePaid, invoice.Status)
	require.NotNil(t, invoice.Payment.PaymentID)
	return *invoice.Payment.PaymentID, paymentGrant(t, s.a.alpha, s.customer, *invoice.Payment.PaymentID)
}

// paymentGrant is the grant a payment bought, in whatever currency or unit
// its grant counts.
func paymentGrant(t *testing.T, client *openrails.Client, customer billing.CustomerID, payment billing.PaymentID) billing.CreditGrantID {
	t.Helper()
	grants, err := invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), client, "ListCreditGrants", billing.CreditGrantListParams{CustomerID: customer, SourceID: payment.String()})
	require.NoError(t, err)
	for _, grant := range grants.Items {
		if grant.SourceID != nil && *grant.SourceID == payment.String() {
			return grant.ID
		}
	}
	t.Fatalf("no grant for payment %s", payment)
	return billing.CreditGrantID{}
}

// spend draws the customer's grants as every spend does (ledger.Book.Spend),
// by priority, then soonest expiry, at its own key.
func (s *creditShop) spend(t *testing.T, amount int64, key string) {
	t.Helper()
	w := s.a.world
	require.NoError(t, booksTx(t, w, func(ctx context.Context, q *gen.Queries) error {
		_, err := ledger.NewBook(q, w.alpha.MerchantID().UUID(), w.clock.Now).Spend(ctx, s.customer.UUID(), walletUnit, amount, s.customer.String(), "critical",
			ledger.Coord{Operation: ledger.OpCapture, Source: "critical", SourceID: key})
		return err
	}))
}

// usage settles usage on the customer's credit line and bills it at once,
// as an agreement's end does: what the balance cannot pay is owed on its
// usage invoice.
func (s *creditShop) usage(t *testing.T, amount int64, request string) {
	t.Helper()
	w := s.a.world
	// The host's stream id is minted on the world's clock, which may run past
	// the replay horizon ahead of the wall.
	spendOn(t, s.a.alpha, streamMintedAt(w.clock.Now()), s.customer, request, amount)
	invoice, err := internalengine.Graph(w.engine).Runtime.LedgerService.BillUsageNow(merchant.WithID(t.Context(), w.alpha.MerchantID()), s.customer.UUID(), walletUnit, w.clock.Now())
	require.NoError(t, err)
	require.NotNil(t, invoice)
	require.Equal(t, amount, invoice.Total)
}

// owe settles amount of dollar usage, with no dollar credit, and bills it at
// once: all of it owed on its usage invoice. It prices its meter first.
func (s *creditShop) owe(t *testing.T, amount int64, request string) {
	t.Helper()
	w := s.a.world
	priceMeter(t, s.a.alpha, "usd-compute", "usd-compute", "units", "USD", catalog.RatePrice{Model: catalog.ModelDynamic})
	settleUsage(t, s.a.alpha, streamMintedAt(w.clock.Now()), billing.UsageEvent{CustomerID: s.customer, Invoker: s.customer.String(),
		Currency: "USD", EventType: "usd-compute", Properties: billing.UsageProperties{"units": 1}, Amount: ptr(decUSD(amount)), Source: "critical", ID: request})
	invoice, err := internalengine.Graph(w.engine).Runtime.LedgerService.BillUsageNow(merchant.WithID(t.Context(), w.alpha.MerchantID()), s.customer.UUID(), "USD", w.clock.Now())
	require.NoError(t, err)
	require.NotNil(t, invoice)
	require.Equal(t, amount, invoice.Total)
}

// grantTransactions is the amounts of a grant's wallet transactions of one type,
// in the order they were made.
func grantTransactions(t *testing.T, w *world, grant billing.CreditGrantID, typ string) []int64 {
	t.Helper()
	rows, err := w.pool.Query(t.Context(), "SELECT amount FROM "+booksTable(w, "credit_transactions")+" WHERE merchant_id=$1 AND grant_id=$2 AND type=$3 ORDER BY created_at, id",
		w.alpha.MerchantID().UUID(), grant.UUID(), typ)
	require.NoError(t, err)
	out, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	require.NoError(t, err)
	return out
}

// booksAudited is balance-audit's verdict on alpha: every grant's remaining
// units and every balance are what their transactions say.
func booksAudited(t *testing.T, w *world) {
	t.Helper()
	require.Contains(t, hostCLI(t, w, "balance-audit", "--merchant", "id:"+w.alpha.MerchantID().String()), "Balance integrity OK")
}

// $50 buys 55 credits: each credit is worth $50/55. What they release is
// cumulative at that rate, so 11 credits release exactly $10 and the last
// credit what rounding left.
func packReleasesAtItsRate(t *testing.T) {
	s := newCreditShop(t)
	w := s.a.world
	_, grant := s.buy(t, s.pack(t, "pack-55", 55_000_000, amount("50 USD"), 365), 50_000_000, "pack-55")
	walletBalance(t, s.a.alpha, s.customer, 55_000_000, 0, 55_000_000)
	read, err := invoke[*billing.CreditGrant](t.Context(), s.a.alpha, "GetCreditGrant", grant)
	require.NoError(t, err)
	require.Equal(t, decUSD(50_000_000), read.PaidAmount)
	require.Equal(t, []int64{55_000_000}, grantTransactions(t, w, grant, "deposit"))
	require.EqualValues(t, 50_000_000, held(t, s.a.alpha, "deferred_revenue_credit", "USD", window(w)), "its price is deferred whole")
	require.EqualValues(t, 50_000_000, creditsSoldIn(t, s.a.alpha, window(w), "USD"))

	// One credit, then ten: 909,090 then 9,090,910, exactly $10 in all.
	s.spend(t, 1_000_000, "one")
	require.Equal(t, map[string]int64{"usage_revenue": 909_090}, revenueIn(t, s.a.alpha, window(w), "USD"))
	s.spend(t, 10_000_000, "ten")
	require.Equal(t, map[string]int64{"usage_revenue": 10_000_000}, revenueIn(t, s.a.alpha, window(w), "USD"), "11 credits release exactly $10")
	require.EqualValues(t, 40_000_000, held(t, s.a.alpha, "deferred_revenue_credit", "USD", window(w)), "44 credits at $50/55")

	// 43 more, then the last: it releases what rounding left, one micro
	// more than the first.
	s.spend(t, 43_000_000, "forty-three")
	require.Equal(t, map[string]int64{"usage_revenue": 49_090_909}, revenueIn(t, s.a.alpha, window(w), "USD"))
	s.spend(t, 1_000_000, "last")
	walletBalance(t, s.a.alpha, s.customer, 0, 0, 0)
	require.Equal(t, map[string]int64{"usage_revenue": 50_000_000}, revenueIn(t, s.a.alpha, window(w), "USD"), "the whole price, the last credit carrying the remainder")
	require.Zero(t, held(t, s.a.alpha, "deferred_revenue_credit", "USD", window(w)))
	require.EqualValues(t, 50_000_000, creditsSoldIn(t, s.a.alpha, window(w), "USD"))
	require.Equal(t, map[billing.CreditTransactionType]int64{billing.CreditTransactionDeposit: 55_000_000, billing.CreditTransactionSpend: -55_000_000},
		balanceMoves(t, s.a.alpha, s.customer, walletUnit))
	booksAudited(t, w)
}

// A lapsed pack's unreleased money is breakage.
func creditBreakage(t *testing.T) {
	s := newCreditShop(t)
	a, w := s.a, s.a.world
	_, short := s.buy(t, s.pack(t, "pack-11", 11_000_000, amount("10 USD"), 1), 10_000_000, "pack-11")
	s.spend(t, 1_000_000, "before-the-lapse")
	require.Equal(t, map[string]int64{"usage_revenue": 909_090}, revenueIn(t, a.alpha, window(w), "USD"))
	gift, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: s.customer, Currency: walletUnit, Amount: decCredits(5_000_000),
		Source: "critical", SourceID: "lapsing-gift", ExpiresAt: ptr(a.clock.Now().Add(time.Hour))}})
	require.NoError(t, err)

	// Both lapse and are expired, as the credit-expiry pass and admission do. The
	// pack's 10 credits left are worth $9.090910; the gift is worth nothing.
	a.clock.Advance(49 * time.Hour)
	require.NoError(t, booksTx(t, w, func(ctx context.Context, q *gen.Queries) error {
		expired, err := ledger.NewBook(q, w.alpha.MerchantID().UUID(), w.clock.Now).ExpireLapsed(ctx, s.customer.UUID(), walletUnit)
		require.EqualValues(t, 15_000_000, expired)
		return err
	}))
	require.Equal(t, []int64{-10_000_000}, grantTransactions(t, w, short, "expire"))
	require.Equal(t, []int64{-5_000_000}, grantTransactions(t, w, gift[0].ID, "expire"))
	require.Equal(t, map[string]int64{"usage_revenue": 909_090, "breakage_revenue": 9_090_910}, revenueIn(t, a.alpha, window(w), "USD"),
		"one credit spent at the rate, the ten lapsed are breakage; the gift breaks nothing")
	require.Zero(t, held(t, a.alpha, "deferred_revenue_credit", "USD", window(w)))
	require.Equal(t, map[billing.CreditTransactionType]int64{billing.CreditTransactionDeposit: 16_000_000, billing.CreditTransactionSpend: -1_000_000,
		billing.CreditTransactionExpire: -15_000_000}, balanceMoves(t, a.alpha, s.customer, walletUnit))
	booksAudited(t, w)
}

// An empty wallet's 3 CREDITS of usage are billed in full and are its
// overdraft, never owed: a unit is never debt. A gift after settles the
// overdraft first, and is no revenue.
func giftSettlesOverdraft(t *testing.T) {
	s := newPostingShop(t)
	a, w := s.a, s.a.world
	spendOn(t, a.alpha, streamMintedAt(w.clock.Now()), s.customer, "beyond-the-wallet", 3_000_000)
	invoice, err := internalengine.Graph(w.engine).Runtime.LedgerService.BillUsageNow(merchant.WithID(t.Context(), w.alpha.MerchantID()), s.customer.UUID(), walletUnit, w.clock.Now())
	require.NoError(t, err)
	require.NotNil(t, invoice)
	require.EqualValues(t, 3_000_000, invoice.Total, "billed in full")
	require.NotNil(t, invoice.AmountPaid)
	require.Equal(t, invoice.Total, *invoice.AmountPaid, "nothing owed")
	walletBalance(t, a.alpha, s.customer, -3_000_000, 0, 0)
	gift, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: s.customer, Currency: walletUnit, Amount: decCredits(5_000_000), Source: "critical", SourceID: "goodwill"}})
	require.NoError(t, err)
	require.Equal(t, []int64{-3_000_000}, grantTransactions(t, w, gift[0].ID, "spend"), "the gift settles the overdraft")
	walletBalance(t, a.alpha, s.customer, 2_000_000, 0, 2_000_000)
	require.Zero(t, netRevenueIn(t, a.alpha, window(w), "USD"), "a gift's credit is no revenue")
	booksAudited(t, w)
}

// A $25 refund of a $50 pack withdraws its unspent half, whose money its cash
// returns; once the rest is spent, a $25 chargeback takes consumed credit,
// contra-revenue; winning the dispute reverses it.
func creditRefundsAndWonDispute(t *testing.T) {
	s := newCreditShop(t)
	a, w := s.a, s.a.world
	payment, grant := s.buy(t, s.pack(t, "pack-55", 55_000_000, amount("50 USD"), 365), 50_000_000, "pack-55")
	s.spend(t, 11_000_000, "before-the-refund")

	refund, err := a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Amount: decUSD(25_000_000), Reason: "Half back"}, openrails.WithIdempotencyKey("half-back"))
	require.NoError(t, err)
	require.Equal(t, billing.PaymentSucceeded, refund.Status)
	walletBalance(t, a.alpha, s.customer, 16_500_000, 0, 16_500_000)
	require.Equal(t, []int64{-27_500_000}, grantTransactions(t, w, grant, "refund"), "27.5 unspent credits were worth $25")
	require.Equal(t, map[string]int64{"usage_revenue": 10_000_000}, revenueIn(t, a.alpha, window(w), "USD"), "the refund took deferred money only")
	require.EqualValues(t, 15_000_000, held(t, a.alpha, "deferred_revenue_credit", "USD", window(w)), "16.5 credits left are worth $15")

	// The rest is spent: 16.5 credits release the $15 left.
	s.spend(t, 16_500_000, "the-rest")
	require.Equal(t, map[string]int64{"usage_revenue": 25_000_000}, revenueIn(t, a.alpha, window(w), "USD"))

	// A $25 chargeback finds only consumed credit.
	charge, intent := (&mixedSale{a: a, p: s.p}).charge(t, payment)
	dispute := stripemock.Object{"id": "dp_credit_books", "object": "dispute", "amount": 2500, "currency": "usd", "charge": charge, "payment_intent": intent, "status": "needs_response", "reason": "fraudulent", "created": a.clock.Now().Unix()}
	m := &mixedSale{a: a, p: s.p}
	m.notice(t, "evt_credit_books_dispute", "charge.dispute.created", dispute)
	require.Equal(t, []int64{-27_500_000}, grantTransactions(t, w, grant, "refund"), "nothing was left to withdraw")
	require.Equal(t, map[string]int64{"usage_revenue": 25_000_000, "chargebacks": -25_000_000}, revenueIn(t, a.alpha, window(w), "USD"))

	// Winning the dispute restores the contra-revenue. The withdrawal stays.
	dispute["status"] = "won"
	m.notice(t, "evt_credit_books_dispute_won", "charge.dispute.closed", dispute)
	walletBalance(t, a.alpha, s.customer, 0, 0, 0)
	require.Equal(t, map[string]int64{"usage_revenue": 25_000_000}, revenueIn(t, a.alpha, window(w), "USD"))
	require.Zero(t, held(t, a.alpha, "deferred_revenue_credit", "USD", window(w)))
	require.Equal(t, map[billing.CreditTransactionType]int64{billing.CreditTransactionDeposit: 55_000_000, billing.CreditTransactionSpend: -27_500_000,
		billing.CreditTransactionRefund: -27_500_000}, balanceMoves(t, a.alpha, s.customer, walletUnit))
	booksAudited(t, w)
}

// Pack A, 100 credits for $10, has 80 spent; pack B (50 for $5) and a gift
// (20) are held beside it. Refunding A withdraws the 20 A still holds and
// nothing else: the 80 spent stay spent, owed in no unit, and B and the gift
// keep their credit. The spent credits' $8 is the refund's contra; B's $5
// stays deferred. Returned by Stripe, the refund's repair item says it
// withdrew units of A's grant.
func refundWithdrawsOwnGrant(t *testing.T) {
	s := newCreditShop(t)
	a, w := s.a, s.a.world
	paymentA, packA := s.buy(t, s.pack(t, "pack-a", 100_000_000, amount("10 USD"), 365), 10_000_000, "pack-a")
	s.spend(t, 80_000_000, "eighty-of-a")
	require.EqualValues(t, 20_000_000, grantUnits(t, w, packA.UUID()))
	_, packB := s.buy(t, s.pack(t, "pack-b", 50_000_000, amount("5 USD"), 365), 5_000_000, "pack-b")
	gift, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: s.customer, Currency: walletUnit, Amount: decCredits(20_000_000), Source: "critical", SourceID: "gift"}})
	require.NoError(t, err)
	walletBalance(t, a.alpha, s.customer, 90_000_000, 0, 90_000_000)

	refund, err := a.alpha.Payments().Refund(t.Context(), paymentA, billing.RefundPaymentParams{Amount: decUSD(10_000_000), Reason: "Return pack A"}, openrails.WithIdempotencyKey("pack-a-back"))
	require.NoError(t, err)
	require.Equal(t, billing.PaymentSucceeded, refund.Status)
	require.EqualValues(t, 20_000_000, creditAdjustmentUnits(t, w, refund.ID.UUID()), "the 20 A held, of the 100 its cash bought")
	require.Equal(t, []int64{-20_000_000}, grantTransactions(t, w, packA, "refund"))
	require.Empty(t, grantTransactions(t, w, packB, "refund"), "another pack keeps its credit")
	require.Empty(t, grantTransactions(t, w, gift[0].ID, "refund"), "a gift keeps its credit")
	require.EqualValues(t, 50_000_000, grantUnits(t, w, packB.UUID()))
	require.EqualValues(t, 20_000_000, grantUnits(t, w, gift[0].ID.UUID()))
	walletBalance(t, a.alpha, s.customer, 70_000_000, 0, 70_000_000)
	after, err := invoke[*billing.CreditBalance](t.Context(), a.alpha, "GetCreditBalance", s.customer, billing.GetCreditBalanceParams{Currency: walletUnit})
	require.NoError(t, err)
	require.Zero(t, owedOf(after), "the 80 spent are owed by no one")
	require.Equal(t, map[string]int64{"usage_revenue": 8_000_000, "refunds": -8_000_000}, revenueIn(t, a.alpha, window(w), "USD"),
		"the 80 spent earned $8, which the refund takes back as contra; nothing is breakage")
	require.EqualValues(t, 5_000_000, held(t, a.alpha, "deferred_revenue_credit", "USD", window(w)), "B's price, unspent")
	require.Equal(t, map[billing.CreditTransactionType]int64{billing.CreditTransactionDeposit: 170_000_000, billing.CreditTransactionSpend: -80_000_000,
		billing.CreditTransactionRefund: -20_000_000}, balanceMoves(t, a.alpha, s.customer, walletUnit))

	// Stripe returns the refund after it settled: the repair item says it
	// withdrew units of A's grant, and nothing moves.
	s.p.core.SendWebhooksTo(a.server.URL+"/v1/webhooks/stripe/acct_e2e", "whsec_critical_fixture")
	returned, err := s.p.core.ReturnRefund(refund.TransactionID)
	require.NoError(t, err)
	_, err = s.p.core.SendEvent(t.Context(), "refund.failed", returned)
	require.NoError(t, err)
	items := incidentsOf(t, a.alpha, incidents.LedgerUnbooked, "", billing.IncidentOpen)
	require.Len(t, items, 1)
	meta, ok := items[0].Evidence["metadata"].(map[string]any)
	require.True(t, ok, "%v", items[0].Evidence)
	require.Equal(t, true, meta["units_withdrawn"])
	walletBalance(t, a.alpha, s.customer, 70_000_000, 0, 70_000_000)
	booksAudited(t, w)
}
