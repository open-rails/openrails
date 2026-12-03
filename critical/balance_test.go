//go:build integration

package critical_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	moneybalance "github.com/open-rails/openrails/internal/modules/money/balance"
)

// A customer's balance is its credit lots and their append-only balance
// transactions: one writer moves a lot's units_remaining and the customer's
// balances row with each transaction it inserts, under the customer's lock.
func TestBalance(t *testing.T) {
	t.Run("OR-J22-S64/a-balance-is-its-lots-and-transactions", balanceIsLotsAndTransactions)
	t.Run("OR-J22-S65/concurrent-spend-expiry-and-refund-on-one-customer-commit-in-order-and-other-customers-never-wait", concurrentBalanceMoves)
	t.Run("OR-J22-S66/a-units-scale-is-its-lots-and-survives-a-restart", unitScaleIsItsLots)
}

// balanceAgrees checks a customer's balances row, lots and transactions in a
// currency against each other and the public reads, and returns the balance.
func balanceAgrees(t *testing.T, w *world, customer billing.CustomerID, currency string) int64 {
	t.Helper()
	mid := w.alpha.MerchantID().UUID()
	var amount, owed, lots, logged int64
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT b.balance, b.owed,"+
		" (SELECT COALESCE(sum(l.units_remaining), 0) FROM "+booksTable(w, "credit_lots")+" l WHERE l.merchant_id = b.merchant_id AND l.customer_id = b.customer_id AND l.unit = b.currency)::bigint,"+
		" (SELECT COALESCE(sum(x.amount), 0) FROM "+booksTable(w, "balance_transactions")+" x WHERE x.merchant_id = b.merchant_id AND x.customer_id = b.customer_id AND x.currency = b.currency)::bigint"+
		" FROM "+booksTable(w, "money_accounts")+" b WHERE b.merchant_id = $1 AND b.customer_id = $2 AND b.currency = $3",
		mid, customer.UUID(), currency).Scan(&amount, &owed, &lots, &logged))
	require.Equal(t, lots, amount, "the balance is its lots' remaining units")
	require.Equal(t, logged, amount, "the balance is its transactions")

	rows, err := w.pool.Query(t.Context(), "SELECT l.id, l.units, l.units_remaining, l.emptied_at IS NOT NULL,"+
		" (SELECT COALESCE(sum(x.amount), 0) FROM "+booksTable(w, "balance_transactions")+" x WHERE x.merchant_id = l.merchant_id AND x.lot_id = l.id)::bigint"+
		" FROM "+booksTable(w, "credit_lots")+" l WHERE l.merchant_id = $1 AND l.customer_id = $2 AND l.unit = $3", mid, customer.UUID(), currency)
	require.NoError(t, err)
	type lot struct {
		ID               uuid.UUID
		Units, Remaining int64
		Emptied          bool
		Logged           int64
	}
	all, err := pgx.CollectRows(rows, pgx.RowToStructByPos[lot])
	require.NoError(t, err)
	for _, l := range all {
		require.Equal(t, l.Logged, l.Remaining, "a lot's remaining units are its transactions")
		require.Equal(t, l.Remaining == 0, l.Emptied, "a lot is emptied exactly when nothing is left")
		read, err := invoke[*billing.CreditGrant](t.Context(), w.alpha, "GetCreditGrant", billing.CreditGrantID(l.ID))
		require.NoError(t, err)
		require.Equal(t, l.Remaining, read.RemainingAmount)
		require.Equal(t, read.Amount, read.SpentAmount+read.ExpiredAmount+read.RefundedAmount+read.RemainingAmount)
	}

	funds, err := invoke[*billing.Balance](t.Context(), w.alpha, "GetBalance", customer, billing.GetBalanceParams{Currency: catalog.Currency(currency)})
	require.NoError(t, err)
	require.Equal(t, amount, funds.BalanceAmount)
	require.Equal(t, max(owed, 0), funds.OwedAmount)
	page, err := invoke[*billing.ListPage[billing.BalanceTransaction]](t.Context(), w.alpha, "ListBalanceTransactions", customer, billing.BalanceTransactionListParams{Currency: catalog.Currency(currency), PageRequest: billing.PageRequest{Limit: 100}})
	require.NoError(t, err)
	var listed int64
	for _, tx := range page.Items {
		if !isOwedType(tx.Type) {
			listed += tx.Amount
		}
	}
	require.Equal(t, amount, listed, "the listed movements sum to the balance")
	return amount
}

func isOwedType(t billing.BalanceTransactionType) bool {
	switch t {
	case billing.BalanceTransactionOwedAccrual, billing.BalanceTransactionOwedPayment, billing.BalanceTransactionOwedWriteoff, billing.BalanceTransactionOwedReopened:
		return true
	}
	return false
}

// A pack bought by card and a gift, spent across both, the pack lapsed, and
// a later pack partly refunded: after each move the balances row, the lots
// and the transactions agree, and none of them can be rewritten.
func balanceIsLotsAndTransactions(t *testing.T) {
	s := newCreditShop(t, func(w *world) { w.clock.Advance(-50 * time.Hour) })
	a, w := s.a, s.a.world
	_, first := s.buy(t, s.pack(t, "s64-pack", 11_000_000, 10_000_000, 1), 10_000_000, "s64-pack")
	_, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: s.customer, Currency: "USD", Amount: 5_000_000, Source: "critical", SourceID: "s64-gift"}})
	require.NoError(t, err)
	require.EqualValues(t, 16_000_000, balanceAgrees(t, w, s.customer, "USD"))

	s.spend(t, 12_000_000, "s64-spend")
	require.EqualValues(t, 4_000_000, balanceAgrees(t, w, s.customer, "USD"), "the pack expiring first went first, then the gift")
	read, err := invoke[*billing.CreditGrant](t.Context(), a.alpha, "GetCreditGrant", first)
	require.NoError(t, err)
	require.Equal(t, billing.CreditGrantSpent, read.State)

	a.clock.Advance(49 * time.Hour)
	expireLapsed(t, s)
	require.EqualValues(t, 4_000_000, balanceAgrees(t, w, s.customer, "USD"), "the spent pack had nothing left to lapse")

	payment, second := s.buy(t, s.pack(t, "s64-second", 10_000_000, 10_000_000, 30), 10_000_000, "s64-second")
	_, err = a.alpha.Payments().Refund(t.Context(), "s64-refund", payment, billing.RefundPaymentParams{Amount: 4_000_000, Reason: "Partial refund"})
	require.NoError(t, err)
	require.EqualValues(t, 10_000_000, balanceAgrees(t, w, s.customer, "USD"), "the refund withdrew what its cash bought")
	read, err = invoke[*billing.CreditGrant](t.Context(), a.alpha, "GetCreditGrant", second)
	require.NoError(t, err)
	require.EqualValues(t, 4_000_000, read.RefundedAmount)

	// The facts never change: a transaction is never rewritten, a lot's
	// remaining units only fall, and a balance is never below zero.
	mid := w.alpha.MerchantID().UUID()
	for _, statement := range []string{
		"UPDATE " + booksTable(w, "balance_transactions") + " SET amount = amount + 1 WHERE merchant_id = $1",
		"DELETE FROM " + booksTable(w, "balance_transactions") + " WHERE merchant_id = $1",
		"UPDATE " + booksTable(w, "credit_lots") + " SET units_remaining = units_remaining + 1 WHERE merchant_id = $1 AND units_remaining < units",
		"UPDATE " + booksTable(w, "credit_lots") + " SET units = units + 1 WHERE merchant_id = $1",
		"UPDATE " + booksTable(w, "money_accounts") + " SET balance = -1 WHERE merchant_id = $1",
		"INSERT INTO " + booksTable(w, "balance_transactions") + " (merchant_id, customer_id, currency, type, lot_id, amount, owed, operation, source, source_id, occurred_at)" +
			" SELECT merchant_id, customer_id, unit, 'deposit', id, units, 0, 'deposit', 'grant', id::text || '/again', now() FROM " + booksTable(w, "credit_lots") + " WHERE merchant_id = $1",
	} {
		_, err := w.pool.Exec(t.Context(), statement, mid)
		require.Error(t, err, statement)
	}
	require.EqualValues(t, 10_000_000, balanceAgrees(t, w, s.customer, "USD"))
}

// Two spends, an expiry and a refund race on one customer while another
// customer spends: the one customer's moves commit one at a time in lock
// order and never overdraw; the other's never waits for them.
func concurrentBalanceMoves(t *testing.T) {
	s := newCreditShop(t, func(w *world) { w.clock.Advance(-50 * time.Hour) })
	a, w := s.a, s.a.world
	mid := w.alpha.MerchantID().UUID()
	payment, _ := s.buy(t, s.pack(t, "s65-pack", 10_000_000, 10_000_000, 30), 10_000_000, "s65-pack")
	_, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: s.customer, Currency: "USD", Amount: 2_000_000, Source: "critical", SourceID: "s65-gift",
		ExpiresAt: ptr(a.clock.Now().Add(time.Hour))}})
	require.NoError(t, err)
	other := billing.CustomerID(uuid.New())
	_, err = a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: other, Currency: "USD", Amount: 1_000_000, Source: "critical", SourceID: "s65-other"}})
	require.NoError(t, err)
	a.clock.Advance(2 * time.Hour)

	spendTx := func(customer billing.CustomerID, amount int64, key string) error {
		return booksTx(t, w, func(ctx context.Context, q *gen.Queries) error {
			lots := moneybalance.New(q, mid, w.clock.Now)
			if err := lots.LockCustomer(ctx, customer.UUID()); err != nil {
				return err
			}
			_, err := lots.Spend(ctx, customer.UUID(), "USD", amount, customer.String(), "critical", moneybalance.Coord{Operation: moneybalance.OpCapture, Source: "critical", SourceID: key})
			return err
		})
	}

	// Hold the customer's lock while the moves queue behind it.
	hold, err := w.pool.Begin(t.Context())
	require.NoError(t, err)
	defer hold.Rollback(context.Background())
	_, err = hold.Exec(t.Context(), "SELECT 1 FROM "+booksTable(w, "customers")+" WHERE merchant_id = $1 AND id = $2 FOR UPDATE", mid, s.customer.UUID())
	require.NoError(t, err)

	var group sync.WaitGroup
	errs := make([]error, 4)
	for i, move := range []func() error{
		func() error { return spendTx(s.customer, 7_000_000, "s65-first") },
		func() error { return spendTx(s.customer, 7_000_000, "s65-second") },
		func() error {
			return booksTx(t, w, func(ctx context.Context, q *gen.Queries) error {
				_, err := moneybalance.New(q, mid, w.clock.Now).ExpireLapsed(ctx, s.customer.UUID(), "USD")
				return err
			})
		},
		func() error {
			_, err := a.alpha.Payments().Refund(context.Background(), "s65-refund", payment, billing.RefundPaymentParams{Amount: 5_000_000, Reason: "Partial refund"})
			return err
		},
	} {
		group.Add(1)
		go func() { defer group.Done(); errs[i] = move() }()
	}
	// Another customer's spend commits while the first customer is held.
	done := make(chan error, 1)
	go func() { done <- spendTx(other, 500_000, "s65-other-spend") }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("another customer's spend waited on the held customer")
	}
	var moved int64
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+booksTable(w, "balance_transactions")+
		" WHERE merchant_id = $1 AND customer_id = $2 AND type IN ('spend', 'expire', 'refund')", mid, s.customer.UUID()).Scan(&moved))
	require.Zero(t, moved, "nothing moves the held customer's balance")
	require.NoError(t, hold.Rollback(t.Context()))
	group.Wait()

	var insufficient int
	for _, err := range errs {
		if errors.Is(err, moneybalance.ErrInsufficientCredits) {
			insufficient++
			continue
		}
		require.NoError(t, err)
	}
	left := balanceAgrees(t, w, s.customer, "USD")
	require.GreaterOrEqual(t, left, int64(0))
	// 10.00 bought, the 2.00 gift lapsed, 5.00 refunded: one 7.00 spend fits
	// at most, and whichever came first decided which.
	require.LessOrEqual(t, insufficient, 2)
	balanceAgrees(t, w, other, "USD")

	// The transactions are in commit order: a running sum never goes below
	// zero.
	rows, err := w.pool.Query(t.Context(), "SELECT amount FROM "+booksTable(w, "balance_transactions")+
		" WHERE merchant_id = $1 AND customer_id = $2 AND currency = 'USD' ORDER BY created_at, id", mid, s.customer.UUID())
	require.NoError(t, err)
	amounts, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	require.NoError(t, err)
	var running int64
	for _, v := range amounts {
		running += v
		require.GreaterOrEqual(t, running, int64(0), "%v", amounts)
	}
	require.Equal(t, left, running)
}

// A unit's scale is written on each lot of it: a restart on a file that
// rescales a unit with lots keeps the lots' scale, while a unit only prices
// name, with no lot yet, takes the file's.
func unitScaleIsItsLots(t *testing.T) {
	a := unitWorld(t)
	alice := billing.CustomerID(uuid.MustParse(a.alice.ID))
	_, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: alice, Currency: "GOLD", Amount: 400, Source: "critical", SourceID: "s66-gold"}})
	require.NoError(t, err)
	var scale int
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT DISTINCT unit_scale FROM "+booksTable(a.world, "credit_lots")+" WHERE merchant_id = $1 AND unit = 'GOLD'",
		a.alpha.MerchantID().UUID()).Scan(&scale))
	require.Equal(t, goldUnit.Scale, scale, "the lot records the scale its units were written at")
	potion, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "s66-potion", DisplayName: "Potion", Ownership: "consumable"})
	require.NoError(t, err)
	_, err = invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: potion.ID, Key: "s66-credits", Currency: "CREDITS", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 50}})
	require.NoError(t, err)

	alpha := cfgMerchant(a.cfg, "alpha")
	alpha.Currencies = []billing.MerchantCurrency{{Code: "GOLD", Name: goldUnit.Name, Symbol: goldUnit.Symbol, Scale: 2}, {Code: "CREDITS", Name: "Credits", Scale: 3}}
	setCfgMerchant(&a.cfg, "alpha", alpha)
	a.restart(t)
	served := customerUnits(t, a, a.aliceToken)
	require.Contains(t, served, billing.MerchantCurrency{Code: "GOLD", Name: goldUnit.Name, Symbol: goldUnit.Symbol, Scale: goldUnit.Scale}, "GOLD's lots keep it whole")
	require.Contains(t, served, billing.MerchantCurrency{Code: "CREDITS", Name: "Credits", Symbol: "CREDITS", Scale: 3}, "a unit no lot holds takes its new scale")
	gold, err := invoke[*billing.Balance](t.Context(), a.alpha, "GetBalance", alice, billing.GetBalanceParams{Currency: "GOLD"})
	require.NoError(t, err)
	require.EqualValues(t, 400, gold.BalanceAmount)
}
