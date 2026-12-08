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

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/ledger"
)

// A customer's wallet is its grants and their append-only wallet
// transactions: one writer moves a grant's remaining amount and the
// customer's wallet with each transaction it inserts, under the customer's
// lock, and stamps the wallet's balance after it on the transaction.
func TestBalance(t *testing.T) {
	t.Run("OR-J22-S64/a-balance-is-its-grants-and-transactions", balanceIsGrantsAndTransactions)
	t.Run("OR-J22-S65/concurrent-spend-expiry-and-refund-on-one-customer-commit-in-order-and-other-customers-never-wait", concurrentBalanceMoves)
	t.Run("OR-J22-S66/a-units-scale-is-its-grants-and-survives-a-restart", unitScaleIsItsGrants)
}

// balanceAgrees checks a customer's wallet, grants and transactions in a
// currency against each other and the public reads (each transaction ending
// at the running balance, the last at the wallet's), and what it owes
// against its usage invoices, and returns the balance.
func balanceAgrees(t *testing.T, w *world, customer billing.CustomerID, currency string) int64 {
	t.Helper()
	mid := w.alpha.MerchantID().UUID()
	var amount, grants, logged, owed, due int64
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT b.balance,"+
		" (SELECT COALESCE(sum(l.remaining), 0) FROM "+booksTable(w, "credit_grants")+" l WHERE l.merchant_id = b.merchant_id AND l.customer_id = b.customer_id AND l.currency = b.currency)::bigint,"+
		" (SELECT COALESCE(sum(x.amount), 0) FROM "+booksTable(w, "credit_transactions")+" x WHERE x.merchant_id = b.merchant_id AND x.customer_id = b.customer_id AND x.currency = b.currency)::bigint,"+
		" COALESCE((SELECT r.amount_due FROM "+booksTable(w, "receivables")+" r WHERE r.merchant_id = b.merchant_id AND r.customer_id = b.customer_id AND r.currency = b.currency), 0)::bigint,"+
		" (SELECT COALESCE(sum(i.total - i.amount_paid), 0) FROM "+booksTable(w, "invoices")+" i WHERE i.merchant_id = b.merchant_id AND i.customer_id = b.customer_id"+
		"   AND i.currency = b.currency AND i.origin = 'usage' AND i.status IN ('draft', 'open', 'uncollectible'))::bigint"+
		" FROM "+booksTable(w, "credit_balances")+" b WHERE b.merchant_id = $1 AND b.customer_id = $2 AND b.currency = $3",
		mid, customer.UUID(), currency).Scan(&amount, &grants, &logged, &owed, &due))
	require.Equal(t, grants, amount, "the wallet is its grants' remaining amounts")
	require.Equal(t, logged, amount, "the wallet is its transactions")
	require.Equal(t, due, owed, "what is owed is what the usage invoices leave due")
	endingBalancesRun(t, w, customer, currency, amount)

	rows, err := w.pool.Query(t.Context(), "SELECT l.id, l.amount, l.remaining, l.emptied_at IS NOT NULL,"+
		" (SELECT COALESCE(sum(x.amount), 0) FROM "+booksTable(w, "credit_transactions")+" x WHERE x.merchant_id = l.merchant_id AND x.grant_id = l.id)::bigint"+
		" FROM "+booksTable(w, "credit_grants")+" l WHERE l.merchant_id = $1 AND l.customer_id = $2 AND l.currency = $3", mid, customer.UUID(), currency)
	require.NoError(t, err)
	type grant struct {
		ID                uuid.UUID
		Amount, Remaining int64
		Emptied           bool
		Logged            int64
	}
	all, err := pgx.CollectRows(rows, pgx.RowToStructByPos[grant])
	require.NoError(t, err)
	scale := decScale(t, w.alpha, currency)
	for _, l := range all {
		require.Equal(t, l.Logged, l.Remaining, "a grant's remaining amount is its transactions")
		require.Equal(t, l.Remaining == 0, l.Emptied, "a grant is emptied exactly when nothing is left")
		read, err := invoke[*billing.CreditGrant](t.Context(), w.alpha, "GetCreditGrant", billing.CreditGrantID(l.ID))
		require.NoError(t, err)
		require.Equal(t, l.Remaining, parseDec(t, read.RemainingAmount, scale))
		require.Equal(t, parseDec(t, read.Amount, scale), parseDec(t, read.SpentAmount, scale)+parseDec(t, read.ExpiredAmount, scale)+parseDec(t, read.RefundedAmount, scale)+parseDec(t, read.RemainingAmount, scale))
	}

	funds, err := invoke[*billing.CreditBalance](t.Context(), w.alpha, "GetCreditBalance", customer, billing.GetCreditBalanceParams{Currency: catalog.Currency(currency)})
	require.NoError(t, err)
	require.Equal(t, amount, parseDec(t, funds.Balance, scale))
	require.Equal(t, owed, owedOf(funds))
	page, err := invoke[*billing.ListPage[billing.CreditTransaction]](t.Context(), w.alpha, "ListCreditTransactions", customer, billing.CreditTransactionListParams{Currency: catalog.Currency(currency), PageRequest: billing.PageRequest{Limit: 100}})
	require.NoError(t, err)
	var listed int64
	for _, tx := range page.Items {
		listed += parseDec(t, tx.Amount, scale)
	}
	require.Equal(t, amount, listed, "the listed movements sum to the balance")
	if len(page.Items) > 0 {
		require.Equal(t, amount, parseDec(t, page.Items[0].EndingBalance, scale), "the newest movement ends at the balance")
	}
	return amount
}

// endingBalancesRun checks that each of the customer's wallet transactions in
// currency, in the order they were stored, ends at the running sum of the
// amounts up to it, and the last at balance.
func endingBalancesRun(t *testing.T, w *world, customer billing.CustomerID, currency string, balance int64) {
	t.Helper()
	rows, err := w.pool.Query(t.Context(), "SELECT amount, ending_balance FROM "+booksTable(w, "credit_transactions")+
		" WHERE merchant_id = $1 AND customer_id = $2 AND currency = $3 ORDER BY created_at, id", w.alpha.MerchantID().UUID(), customer.UUID(), currency)
	require.NoError(t, err)
	type step struct{ Amount, Ending int64 }
	steps, err := pgx.CollectRows(rows, pgx.RowToStructByPos[step])
	require.NoError(t, err)
	var running int64
	for i, s := range steps {
		running += s.Amount
		require.Equal(t, running, s.Ending, "transaction %d ends at the running balance", i)
	}
	require.Equal(t, balance, running, "the last transaction ends at the wallet's balance")
}

// A pack bought by card and a gift, spent across both, the pack lapsed, and
// a later pack partly refunded: after each move the balances row, the grants
// and the transactions agree, and none of them can be rewritten.
func balanceIsGrantsAndTransactions(t *testing.T) {
	s := newCreditShop(t)
	a, w := s.a, s.a.world
	_, first := s.buy(t, s.pack(t, "s64-pack", 11_000_000, 10_000_000, 1), 10_000_000, "s64-pack")
	gifts, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: s.customer, Currency: walletUnit, Amount: decCredits(5_000_000), Source: "critical", SourceID: "s64-gift"}})
	require.NoError(t, err)
	require.Len(t, gifts, 1)
	require.EqualValues(t, 16_000_000, balanceAgrees(t, w, s.customer, walletUnit))

	s.spend(t, 12_000_000, "s64-spend")
	require.EqualValues(t, 4_000_000, balanceAgrees(t, w, s.customer, walletUnit), "the free gift went first, then the paid pack")
	read, err := invoke[*billing.CreditGrant](t.Context(), a.alpha, "GetCreditGrant", gifts[0].ID)
	require.NoError(t, err)
	require.Equal(t, billing.CreditGrantSpent, read.Status)
	read, err = invoke[*billing.CreditGrant](t.Context(), a.alpha, "GetCreditGrant", first)
	require.NoError(t, err)
	require.Equal(t, billing.CreditGrantActive, read.Status)
	require.Equal(t, decCredits(4_000_000), read.RemainingAmount)

	a.clock.Advance(49 * time.Hour)
	expireLapsed(t, s)
	require.EqualValues(t, 0, balanceAgrees(t, w, s.customer, walletUnit), "the pack lapsed what it still held")
	read, err = invoke[*billing.CreditGrant](t.Context(), a.alpha, "GetCreditGrant", first)
	require.NoError(t, err)
	require.Equal(t, billing.CreditGrantExpired, read.Status)
	require.Equal(t, decCredits(4_000_000), read.ExpiredAmount)

	payment, second := s.buy(t, s.pack(t, "s64-second", 10_000_000, 10_000_000, 30), 10_000_000, "s64-second")
	_, err = a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Amount: decUSD(4_000_000), Reason: "Partial refund"}, openrails.WithIdempotencyKey("s64-refund"))
	require.NoError(t, err)
	require.EqualValues(t, 6_000_000, balanceAgrees(t, w, s.customer, walletUnit), "the refund withdrew what its cash bought")
	read, err = invoke[*billing.CreditGrant](t.Context(), a.alpha, "GetCreditGrant", second)
	require.NoError(t, err)
	require.Equal(t, decCredits(4_000_000), read.RefundedAmount)

	// The facts never change: a transaction is never rewritten, a grant's
	// remaining amount only falls, a wallet is never below zero, a
	// transaction never ends below zero, and nothing is owed below zero.
	mid := w.alpha.MerchantID().UUID()
	for _, statement := range []string{
		"UPDATE " + booksTable(w, "credit_transactions") + " SET amount = amount + 1 WHERE merchant_id = $1",
		"DELETE FROM " + booksTable(w, "credit_transactions") + " WHERE merchant_id = $1",
		"UPDATE " + booksTable(w, "credit_grants") + " SET remaining = remaining + 1 WHERE merchant_id = $1 AND remaining < amount",
		"UPDATE " + booksTable(w, "credit_grants") + " SET amount = amount + 1 WHERE merchant_id = $1",
		"UPDATE " + booksTable(w, "credit_balances") + " SET balance = -1 WHERE merchant_id = $1",
		"INSERT INTO " + booksTable(w, "credit_transactions") + " (merchant_id, customer_id, currency, type, grant_id, amount, ending_balance, operation, source, source_id, occurred_at)" +
			" SELECT merchant_id, customer_id, currency, 'deposit', id, amount, amount, 'deposit', 'grant', id::text || '/again', now() FROM " + booksTable(w, "credit_grants") + " WHERE merchant_id = $1",
		"INSERT INTO " + booksTable(w, "credit_transactions") + " (merchant_id, customer_id, currency, type, grant_id, amount, ending_balance, operation, source, source_id, occurred_at)" +
			" SELECT merchant_id, customer_id, currency, 'spend', id, -1, -1, 'spend', 'critical', id::text || '/below', now() FROM " + booksTable(w, "credit_grants") + " WHERE merchant_id = $1",
		"INSERT INTO " + booksTable(w, "receivables") + " (merchant_id, customer_id, currency, amount_due) SELECT merchant_id, customer_id, 'USD', -1 FROM " +
			booksTable(w, "credit_grants") + " WHERE merchant_id = $1",
	} {
		_, err := w.pool.Exec(t.Context(), statement, mid)
		require.Error(t, err, statement)
	}
	require.EqualValues(t, 6_000_000, balanceAgrees(t, w, s.customer, walletUnit))
}

// Two spends, an expiry and a refund race on one customer while another
// customer spends: the one customer's moves commit one at a time in lock
// order and never overdraw; the other's never waits for them.
func concurrentBalanceMoves(t *testing.T) {
	s := newCreditShop(t)
	a, w := s.a, s.a.world
	mid := w.alpha.MerchantID().UUID()
	payment, _ := s.buy(t, s.pack(t, "s65-pack", 10_000_000, 10_000_000, 30), 10_000_000, "s65-pack")
	_, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: s.customer, Currency: walletUnit, Amount: decCredits(2_000_000), Source: "critical", SourceID: "s65-gift",
		ExpiresAt: ptr(a.clock.Now().Add(time.Hour))}})
	require.NoError(t, err)
	other := billing.CustomerID(uuid.New())
	_, err = a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: other, Currency: walletUnit, Amount: decCredits(1_000_000), Source: "critical", SourceID: "s65-other"}})
	require.NoError(t, err)
	a.clock.Advance(2 * time.Hour)

	spendTx := func(customer billing.CustomerID, amount int64, key string) error {
		return booksTx(t, w, func(ctx context.Context, q *gen.Queries) error {
			grants := ledger.NewBook(q, mid, w.clock.Now)
			if err := grants.LockCustomer(ctx, customer.UUID()); err != nil {
				return err
			}
			_, err := grants.Spend(ctx, customer.UUID(), walletUnit, amount, customer.String(), "critical", ledger.Coord{Operation: ledger.OpCapture, Source: "critical", SourceID: key})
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
				_, err := ledger.NewBook(q, mid, w.clock.Now).ExpireLapsed(ctx, s.customer.UUID(), walletUnit)
				return err
			})
		},
		func() error {
			_, err := a.alpha.Payments().Refund(context.Background(), payment, billing.RefundPaymentParams{Amount: decUSD(5_000_000), Reason: "Partial refund"}, openrails.WithIdempotencyKey("s65-refund"))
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
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+booksTable(w, "credit_transactions")+
		" WHERE merchant_id = $1 AND customer_id = $2 AND type IN ('spend', 'expire', 'refund')", mid, s.customer.UUID()).Scan(&moved))
	require.Zero(t, moved, "nothing moves the held customer's balance")
	require.NoError(t, hold.Rollback(t.Context()))
	group.Wait()

	var insufficient int
	for _, err := range errs {
		if errors.Is(err, ledger.ErrInsufficientCredits) {
			insufficient++
			continue
		}
		require.NoError(t, err)
	}
	left := balanceAgrees(t, w, s.customer, walletUnit)
	require.GreaterOrEqual(t, left, int64(0))
	// 10.00 bought, the 2.00 gift lapsed, 5.00 refunded: one 7.00 spend fits
	// at most, and whichever came first decided which.
	require.GreaterOrEqual(t, insufficient, 1, "at most one of the two 7.00 spends fits")
	balanceAgrees(t, w, other, walletUnit)

	// The transactions are in commit order: a running sum never goes below
	// zero.
	rows, err := w.pool.Query(t.Context(), "SELECT amount FROM "+booksTable(w, "credit_transactions")+
		" WHERE merchant_id = $1 AND customer_id = $2 AND currency = $3 ORDER BY created_at, id", mid, s.customer.UUID(), walletUnit)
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

// A unit's scale is written on each grant of it: a restart on a file that
// rescales a unit with grants keeps the grants' scale, while a unit only prices
// name, with no grant yet, takes the file's.
func unitScaleIsItsGrants(t *testing.T) {
	a := unitWorld(t)
	alice := billing.CustomerID(uuid.MustParse(a.alice.ID))
	_, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: alice, Currency: "GOLD", Amount: decIn(400, "GOLD"), Source: "critical", SourceID: "s66-gold"}})
	require.NoError(t, err)
	var scale int
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT DISTINCT unit_scale FROM "+booksTable(a.world, "credit_grants")+" WHERE merchant_id = $1 AND currency = 'GOLD'",
		a.alpha.MerchantID().UUID()).Scan(&scale))
	require.Equal(t, goldUnit.Scale, scale, "the grant records the scale its units were written at")
	potion, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "s66-potion", DisplayName: "Potion", Ownership: "consumable"})
	require.NoError(t, err)
	_, err = invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: potion.ID, Key: "s66-credits", Currency: "CREDITS", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decCredits(50)}})
	require.NoError(t, err)

	alpha := cfgMerchant(a.cfg, "alpha")
	alpha.PricingUnits = []billing.PricingUnit{{Code: "GOLD", Name: goldUnit.Name, Symbol: goldUnit.Symbol, Scale: 2}, {Code: "CREDITS", Name: "Credits", Scale: 3}}
	setCfgMerchant(&a.cfg, "alpha", alpha)
	a.restart(t)
	served := customerUnits(t, a, a.aliceToken)
	require.Contains(t, served, billing.PricingUnit{Code: "GOLD", Name: goldUnit.Name, Symbol: goldUnit.Symbol, Scale: goldUnit.Scale}, "GOLD's grants keep it whole")
	require.Contains(t, served, billing.PricingUnit{Code: "CREDITS", Name: "Credits", Symbol: "CREDITS", Scale: 3}, "a unit no grant holds takes its new scale")
	gold, err := invoke[*billing.CreditBalance](t.Context(), a.alpha, "GetCreditBalance", alice, billing.GetCreditBalanceParams{Currency: "GOLD"})
	require.NoError(t, err)
	require.Equal(t, decIn(400, "GOLD"), gold.Balance)
}
