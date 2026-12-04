//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	moneybalance "github.com/open-rails/openrails/internal/modules/money/balance"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/stripemock"
)

// Credit balances' edges: restores, recoveries, refunds in pieces, and
// merchant units.
func TestCreditBooksEdges(t *testing.T) {
	t.Run("OR-J40-S14/an-archive-with-a-partly-spent-pack-and-a-gift-restores-their-grants-and-revenue", restoresCreditBooks)
	t.Run("OR-J40-S15/a-credit-reversal-leaves-repaid-usage-owed-closed", wonDisputeAfterOwedRepaidAgain)
	t.Run("OR-J40-S16/partial-recoveries-return-the-original-cash-without-new-units", partialRecoveriesEndExact)
	t.Run("OR-J40-S18/refunds-in-pieces-strand-nothing-and-a-merchant-unit-grant-refunds-in-its-paid-currency", piecedAndUnitRefunds)
	t.Run("OR-J22-S59/packs-sell-read-and-move-by-archive", packsMoveByArchive)
	t.Run("OR-J40-S42/a-refund-of-spent-credit-records-zero-and-a-retry-keeps-later-purchases", func(t *testing.T) {
		s := newCreditShop(t)
		a, w := s.a, s.a.world
		price := s.pack(t, "pack-55", 55_000_000, 50_000_000, 365)
		payment, grant := s.buy(t, price, 50_000_000, "pack-55")
		s.spend(t, 55_000_000, "all-of-it")
		refund, err := a.alphaRemote.Payments().Refund(t.Context(), "spent-pack", payment, billing.RefundPaymentParams{Amount: 25_000_000, Reason: "Refund pack"})
		require.NoError(t, err)
		require.Equal(t, billing.PaymentSucceeded, refund.Status)
		require.EqualValues(t, 0, creditAdjustmentUnits(t, w, refund.ID.UUID()))
		require.Empty(t, grantTransactions(t, w, grant, "refund"), "nothing was left to withdraw")
		require.Zero(t, grantMatchesTransactions(t, w, grant).RefundedAmount)
		balance(t, a.alpha, s.customer, 0, 0, 0)

		_, later := s.buy(t, price, 50_000_000, "later-pack")
		applyGrantReversal(t, w, payment.UUID(), refund.ID.UUID())
		require.EqualValues(t, 0, creditAdjustmentUnits(t, w, refund.ID.UUID()))
		require.Empty(t, grantTransactions(t, w, later, "refund"), "a retry withdraws nothing from a later purchase")
		require.EqualValues(t, 55_000_000, grantMatchesTransactions(t, w, later).RemainingAmount)
		balance(t, a.alpha, s.customer, 55_000_000, 0, 55_000_000)
		require.Equal(t, map[string]int64{"usage_revenue": 50_000_000, "refunds": -25_000_000}, revenueIn(t, a.alpha, window(w), "USD"),
			"the spent pack's refund is contra; the later pack is untouched")
		require.EqualValues(t, 50_000_000, held(t, a.alpha, "deferred_revenue_credit", "USD", window(w)))
		require.EqualValues(t, 100_000_000, creditsSoldIn(t, a.alpha, window(w), "USD"))
		booksAudited(t, w)
	})
}

// chargeback opens a Stripe dispute of amount cents on payment and returns
// its reversal.
func (s *creditShop) chargeback(t *testing.T, payment billing.PaymentID, id string, cents int) (stripemock.Object, uuid.UUID) {
	t.Helper()
	m := &mixedSale{a: s.a, p: s.p}
	charge, intent := m.charge(t, payment)
	dispute := stripemock.Object{"id": id, "object": "dispute", "amount": cents, "currency": "usd", "charge": charge, "payment_intent": intent, "status": "needs_response", "reason": "fraudulent"}
	m.notice(t, "evt_"+id, "charge.dispute.created", dispute)
	read, err := s.a.alpha.Payments().Get(t.Context(), payment)
	require.NoError(t, err)
	for _, r := range read.Refunds {
		if r.Kind == billing.PaymentChargeback {
			return dispute, r.ID.UUID()
		}
	}
	t.Fatalf("no chargeback of %s", payment)
	return nil, uuid.Nil
}

// recover records a won dispute's partial recovery of a chargeback, as the
// Stripe webhook records a whole one. It is stored at its chargeback's
// instant with an id sorting before the chargeback's, as an imported one's may.
func (s *creditShop) recover(t *testing.T, payment billing.PaymentID, chargeback uuid.UUID, amount int64, key string) {
	t.Helper()
	w := s.a.world
	database, err := producerDB(w.pool, w.schema)
	require.NoError(t, err)
	ctx := merchant.WithID(t.Context(), w.alpha.MerchantID())
	service := payments.NewPaymentService(database, w.clock)
	original, err := service.GetByID(ctx, payment.UUID())
	require.NoError(t, err)
	reversal, err := service.GetByID(ctx, chargeback)
	require.NoError(t, err)
	id := uuid.New()
	id[0], id[1] = 0, 0
	require.Less(t, id.String(), chargeback.String())
	kind := payments.ReversalDisputeReversal
	require.NoError(t, service.Create(ctx, &models.Payment{
		ID: id, CustomerID: original.CustomerID, InvoiceID: original.InvoiceID, RefundedPaymentID: &original.ID, Channel: original.Channel, Rail: original.Rail,
		PspID: original.PspID, TransactionID: key, Metadata: map[string]any{"reverses_payment_id": chargeback.String()}, Amount: amount,
		Currency: original.Currency, ReversalKind: &kind, Status: payments.PaymentStatusSucceededValue,
		OccurredAt: reversal.OccurredAt, CreatedAt: reversal.CreatedAt,
	}))
}

// owes gives the customer usage owed beyond its balance.
func (s *creditShop) owes(t *testing.T, amount int64, request string) {
	t.Helper()
	_, err := s.a.alpha.Customers().Update(t.Context(), s.customer, billing.UpdateCustomerParams{CreditLimits: []billing.CreditLimit{{Currency: "USD", Amount: 100_000_000}}})
	require.NoError(t, err)
	s.usage(t, amount, request)
}

// grantUnits is what a grant holds.
func grantUnits(t *testing.T, w *world, grant uuid.UUID) int64 {
	t.Helper()
	var units int64
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT remaining FROM "+booksTable(w, "wallet_grants")+" WHERE merchant_id=$1 AND id=$2",
		w.alpha.MerchantID().UUID(), grant).Scan(&units))
	return units
}

// A restore brings a partly spent pack and a gift as they stood: each grant's
// remaining units, the balance, and the revenue read from them.
func restoresCreditBooks(t *testing.T) {
	s := newCreditShop(t)
	a, w := s.a, s.a.world
	_, pack := s.buy(t, s.pack(t, "pack-55", 55_000_000, 50_000_000, 365), 50_000_000, "pack-55")
	s.spend(t, 11_000_000, "before-the-archive")
	gift, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{{CustomerID: s.customer, Currency: "USD", Amount: 2_000_000, Source: "critical", SourceID: "archived-gift"}})
	require.NoError(t, err)
	balance(t, a.alpha, s.customer, 46_000_000, 0, 46_000_000)
	booksAudited(t, w)

	archive := archiveBytes(t, a.alpha)
	target, client := archiveTarget(t, w)
	_, err = importArchive(t.Context(), client, bytes.NewReader(archive))
	require.NoError(t, err, "the restore's commit accepts both grants")
	balance(t, client, s.customer, 46_000_000, 0, 46_000_000)
	for _, grant := range []billing.WalletGrantID{pack, gift[0].ID} {
		var restored int64
		require.NoError(t, target.pool.QueryRow(t.Context(), "SELECT remaining FROM "+booksTable(target, "wallet_grants")+" WHERE merchant_id=$1 AND id=$2",
			w.alpha.MerchantID().UUID(), grant.UUID()).Scan(&restored))
		require.Equal(t, grantUnits(t, w, grant.UUID()), restored, "grant %s keeps its units", grant)
	}
	require.Contains(t, hostCLI(t, target, "balance-audit", "--merchant", "id:"+w.alpha.MerchantID().String()), "Balance integrity OK")
	destinationRead(t, target, client)
	for _, c := range []*openrails.Client{a.alpha, client} {
		require.Equal(t, map[string]int64{"usage_revenue": 10_000_000}, revenueIn(t, c, window(w), "USD"), "the restore reads the same revenue")
		require.EqualValues(t, 40_000_000, held(t, c, "deferred_revenue_credit", "USD", window(w)), "44 credits at $50/55; the gift has no money")
		require.EqualValues(t, 46_000_000, held(t, c, "customer_units", "USD", window(w)))
	}
}

// Reversing a paid pack never reopens usage its buyer already repaid.
func wonDisputeAfterOwedRepaidAgain(t *testing.T) {
	s := newPostingShop(t)
	a, w := s.a, s.a.world
	s.owes(t, 11_000_000, "owed-before-the-pack")
	payment, grant := s.buy(t, s.pack(t, "pack-55", 55_000_000, 50_000_000, 365), 50_000_000, "pack-55")
	require.Equal(t, []int64{-11_000_000}, grantTransactions(t, w, grant, "spend"), "the pack paid what was due: a spend naming the usage invoice")

	dispute, reversal := s.chargeback(t, payment, "dp_owed_again", 5_000)
	require.EqualValues(t, 44_000_000, creditAdjustmentUnits(t, w, reversal))
	require.Zero(t, held(t, a.alpha, "usage_receivable", "USD", window(w)), "the repaid usage is not owed again")
	balance(t, a.alpha, s.customer, 0, 0, 0)
	require.EqualValues(t, -10_000_000, revenueIn(t, a.alpha, window(w), "USD")["chargebacks"], "the consumed credit's money is contra")

	dispute["status"] = "won"
	(&mixedSale{a: a, p: s.p}).notice(t, "evt_dp_owed_again_won", "charge.dispute.closed", dispute)
	require.Equal(t, []int64{-44_000_000}, grantTransactions(t, w, grant, "refund"), "the won dispute issues no units")
	balance(t, a.alpha, s.customer, 0, 0, 0)
	require.EqualValues(t, 10_000_000, netRevenueIn(t, a.alpha, window(w), "USD"), "$11 accrued, repaid by 11 credits worth $10")
	require.Zero(t, held(t, a.alpha, "usage_receivable", "USD", window(w)))
	require.Zero(t, held(t, a.alpha, "deferred_revenue_credit", "USD", window(w)))
	booksAudited(t, w)
}

// Each partial recovery records its cash. The wallet grant and the
// customer's balance still reflect the original adjustment.
func partialRecoveriesEndExact(t *testing.T) {
	for _, withOwed := range []bool{false, true} {
		name := "after-usage"
		if withOwed {
			name = "after-repaying-owed"
		}
		t.Run(name, func(t *testing.T) {
			s := newCreditShop(t)
			if withOwed {
				s = newPostingShop(t)
				s.owes(t, 11_000_000, "owed-before-the-pack")
			}
			w := s.a.world
			payment, grant := s.buy(t, s.pack(t, "pack-55", 55_000_000, 50_000_000, 365), 50_000_000, "pack-55")
			if !withOwed {
				s.spend(t, 11_000_000, "before-the-chargeback")
			}
			_, chargeback := s.chargeback(t, payment, "dp_halves", 5_000)
			require.EqualValues(t, 44_000_000, creditAdjustmentUnits(t, w, chargeback))
			require.EqualValues(t, -10_000_000, revenueIn(t, s.a.alpha, window(w), "USD")["chargebacks"], "the 11 consumed credits' money is contra, the 44 withdrawn left deferral")

			s.recover(t, payment, chargeback, 25_000_000, "dispute_won:first-half")
			require.Zero(t, grantUnits(t, w, grant.UUID()))
			require.EqualValues(t, -5_000_000, revenueIn(t, s.a.alpha, window(w), "USD")["chargebacks"], "half the contra comes back")
			s.recover(t, payment, chargeback, 25_000_000, "dispute_won:second-half")
			require.Zero(t, grantUnits(t, w, grant.UUID()), "a recovery issues no units")
			require.EqualValues(t, 10_000_000, netRevenueIn(t, s.a.alpha, window(w), "USD"), "11 credits' worth earned, the chargeback's contra given back")
			require.Zero(t, revenueIn(t, s.a.alpha, window(w), "USD")["chargebacks"])
			require.Zero(t, held(t, s.a.alpha, "deferred_revenue_credit", "USD", window(w)))
			require.Zero(t, held(t, s.a.alpha, "usage_receivable", "USD", window(w)))
			booksAudited(t, w)
		})
	}
}

func piecedAndUnitRefunds(t *testing.T) {
	// $1 for 3 micro-credits, refunded 40, 30 and 30 cents: credits leave
	// whole while cash leaves in pieces, and the deferred money still ends
	// at zero, its excess over a piece's cash back against refunds.
	t.Run("pieces", func(t *testing.T) {
		s := newCreditShop(t)
		w := s.a.world
		payment, grant := s.buy(t, s.pack(t, "tiny", 3, 1_000_000, 365), 1_000_000, "tiny")
		for i, cents := range []int64{400_000, 300_000, 300_000} {
			refund, err := s.a.alpha.Payments().Refund(t.Context(), "piece-"+string(rune('a'+i)), payment, billing.RefundPaymentParams{Amount: cents, Reason: "Piece"})
			require.NoError(t, err)
			require.Equal(t, billing.PaymentSucceeded, refund.Status)
		}
		require.Equal(t, []int64{-1, -1, -1}, grantTransactions(t, w, grant, "refund"), "a credit a piece")
		balance(t, s.a.alpha, s.customer, 0, 0, 0)
		require.Empty(t, revenueIn(t, s.a.alpha, window(w), "USD"), "an unspent pack refunded in pieces earns nothing")
		require.Zero(t, held(t, s.a.alpha, "deferred_revenue_credit", "USD", window(w)))
		booksAudited(t, w)
	})
	// A grant of a merchant's own unit, 400 GOLD bought for $20 as a pack sells
	// it: the pack's line is a credit line, so its payment's cash is the grant's
	// alone. It reverses its units in GOLD and its money in USD.
	t.Run("merchant-unit", func(t *testing.T) {
		s := newCreditShop(t, func(w *world) {
			alpha := cfgMerchant(w.cfg, "alpha")
			alpha.Currencies = append(alpha.Currencies, goldUnit)
			setCfgMerchant(&w.cfg, "alpha", alpha)
		})
		w := s.a.world
		payment := s.cardPayment(t, 20_000_000, "gold-pack")
		grant := s.issue(t, "GOLD", 400, 20_000_000, payment)
		require.NoError(t, booksTx(t, w, func(ctx context.Context, q *gen.Queries) error {
			_, err := moneybalance.New(q, w.alpha.MerchantID().UUID(), w.clock.Now).Spend(ctx, s.customer.UUID(), "GOLD", 100, s.customer.String(), "critical",
				moneybalance.Coord{Operation: moneybalance.OpCapture, Source: "critical", SourceID: "gold-spend"})
			return err
		}))
		require.Equal(t, map[string]int64{"usage_revenue": 5_000_000}, revenueIn(t, s.a.alpha, window(w), "USD"), "100 GOLD at $0.05")

		s.reverse(t, payment, -10_000_000, payments.ReversalChargeback, "gold-chargeback")
		require.EqualValues(t, 100, grantUnits(t, w, grant), "200 GOLD withdrawn")
		require.Equal(t, []int64{-200}, grantTransactions(t, w, billing.WalletGrantID(grant), "refund"))
		require.Equal(t, map[string]int64{"usage_revenue": 5_000_000}, revenueIn(t, s.a.alpha, window(w), "USD"))
		require.EqualValues(t, 5_000_000, held(t, s.a.alpha, "deferred_revenue_credit", "USD", window(w)), "100 GOLD left at $0.05")
		require.EqualValues(t, 100, held(t, s.a.alpha, "customer_units", "GOLD", window(w)))
		booksAudited(t, w)
	})
}

// cardPayment stores a succeeded card payment for an invoice of one credit
// line, as a checkout's credit line leaves its cash: for the grant it bought
// alone. Every payment has its invoice.
func (s *creditShop) cardPayment(t *testing.T, amount int64, key string) uuid.UUID {
	t.Helper()
	w := s.a.world
	mid := w.alpha.MerchantID().UUID()
	_, err := s.a.alpha.Customers().Update(t.Context(), s.customer, billing.UpdateCustomerParams{})
	require.NoError(t, err)
	var psp uuid.UUID
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT id FROM "+booksTable(w, "psps")+" WHERE merchant_id=$1 AND rail='stripe' ORDER BY created_at LIMIT 1", mid).Scan(&psp))
	invoice := uuid.New()
	_, err = w.pool.Exec(t.Context(), "INSERT INTO "+booksTable(w, "invoices")+" (merchant_id, id, customer_id, origin, status, currency, total, number, payment_status, collection_owner, collection_method, completed_at, created_at, updated_at)"+
		" VALUES ($1, $2, $3, 'checkout', 'paid', 'USD', $4, (SELECT COALESCE(max(number), 0) + 1000 FROM "+booksTable(w, "invoices")+" WHERE merchant_id = $1), 'succeeded', 'provider', 'charge_automatically', $5, $5, $5)",
		mid, invoice, s.customer.UUID(), amount, w.clock.Now())
	require.NoError(t, err)
	_, err = w.pool.Exec(t.Context(), "INSERT INTO "+booksTable(w, "invoice_lines")+" (merchant_id, id, invoice_id, customer_id, position, description, quantity, unit_amount, amount, wallet_grant, source)"+
		" VALUES ($1, $2, $3, $4, 0, 'Credit pack', 1, $5, $5, '{\"from_payment\": true}', 'provider_line')", mid, uuid.New(), invoice, s.customer.UUID(), amount)
	require.NoError(t, err)
	database, err := producerDB(w.pool, w.schema)
	require.NoError(t, err)
	ctx := merchant.WithID(t.Context(), w.alpha.MerchantID())
	id := uuid.New()
	require.NoError(t, payments.NewPaymentService(database, w.clock).Create(ctx, &models.Payment{
		ID: id, CustomerID: s.customer.UUID(), InvoiceID: &invoice, Channel: models.ChannelRail, Rail: models.RailStripe, PspID: &psp, TransactionID: key,
		Amount: amount, Currency: "USD", OccurredAt: w.clock.Now(), CreatedAt: w.clock.Now(),
	}))
	return id
}

// issue records the grant a payment bought, as fundPurchasedCredit does, in
// a transaction bound to the world's declared configuration: a unit's first
// grant reads its scale there.
func (s *creditShop) issue(t *testing.T, unit string, units, paid int64, payment uuid.UUID) uuid.UUID {
	t.Helper()
	w := s.a.world
	database := configuredDB(t, w)
	var grant uuid.UUID
	require.NoError(t, database.MerchantTx(merchant.WithID(t.Context(), w.alpha.MerchantID()), func(ctx context.Context, tx pgx.Tx) error {
		q := database.NewWithPgxTx(tx).Gen(ctx)
		issued, err := moneybalance.New(q, w.alpha.MerchantID().UUID(), w.clock.Now).Issue(ctx, moneybalance.Issue{
			Customer: s.customer.UUID(), Currency: unit, Amount: units, Funding: moneybalance.Purchase, PaidAmount: paid, PaidCurrency: ptr("USD"),
			Source: "payment", SourceID: payment.String(), Invoker: s.customer.String(), Payment: &payment,
		})
		grant = issued.ID
		return err
	}))
	return grant
}

// reverse records a succeeded reversal of payment and applies it to the grant
// the payment bought, as every reversal path does.
func (s *creditShop) reverse(t *testing.T, payment uuid.UUID, amount int64, kind, key string) {
	t.Helper()
	w := s.a.world
	database, err := producerDB(w.pool, w.schema)
	require.NoError(t, err)
	ctx := merchant.WithID(t.Context(), w.alpha.MerchantID())
	service := payments.NewPaymentService(database, w.clock)
	original, err := service.GetByID(ctx, payment)
	require.NoError(t, err)
	if original.PspID != nil {
		ctx = db.WithPSPID(ctx, *original.PspID)
	}
	reversal, err := service.Refund(ctx, payment, key, -amount, kind)
	require.NoError(t, err)
	require.Positive(t, creditAdjustmentUnits(t, w, reversal.ID))
}

// A pack sells, its payment reads, and the merchant's archive exports and
// restores it.
func packsMoveByArchive(t *testing.T) {
	s := newCreditShop(t)
	a, w := s.a, s.a.world
	price := s.pack(t, "pack-55", 55_000_000, 50_000_000, 365)
	var bought []billing.PaymentID
	for _, key := range []string{"first-pack", "second-pack"} {
		payment, _ := s.buy(t, price, 50_000_000, key)
		read, err := a.alpha.Payments().Get(t.Context(), payment)
		require.NoError(t, err)
		require.EqualValues(t, 50_000_000, read.Amount)
		bought = append(bought, payment)
	}
	balance(t, a.alpha, s.customer, 110_000_000, 0, 110_000_000)

	target, client := archiveTarget(t, w)
	_, err := importArchive(t.Context(), client, bytes.NewReader(archiveBytes(t, a.alpha)))
	require.NoError(t, err)
	destinationRead(t, target, client)
	for _, payment := range bought {
		_, err := client.Payments().Get(t.Context(), payment)
		require.NoError(t, err)
	}
	balance(t, client, s.customer, 110_000_000, 0, 110_000_000)
	for _, c := range []*openrails.Client{a.alpha, client} {
		require.EqualValues(t, 100_000_000, creditsSoldIn(t, c, window(w), "USD"))
		require.EqualValues(t, 100_000_000, held(t, c, "deferred_revenue_credit", "USD", window(w)))
		require.EqualValues(t, 110_000_000, held(t, c, "customer_units", "USD", window(w)))
		require.Equal(t, map[billing.WalletTransactionType]int64{billing.WalletTransactionDeposit: 110_000_000}, balanceMoves(t, c, s.customer, "USD"))
	}
}
