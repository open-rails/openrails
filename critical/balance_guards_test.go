//go:build integration

package critical_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/ledger"
)

// A balance's grants and rows are written by Go, one customer at a time; the
// schema keeps only their guards.
func TestBalanceGuards(t *testing.T) {
	t.Run("OR-J40-S06/concurrent-top-ups-of-customers-with-and-without-pending-usage-all-commit", func(t *testing.T) {
		w := newWorld(t)
		meterForCapture(t, w)
		// A top-up posts nothing of the customer's pending usage, and two
		// customers' top-ups share no row: neither waits on the other.
		for round := range 16 {
			used, plain := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
			_, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: used, Currency: walletUnit, Amount: decCredits(1000), Source: "critical", SourceID: fmt.Sprintf("fund-%d", round)}})
			require.NoError(t, err)
			spend(t, w.alpha, used, fmt.Sprintf("use-%d", round), 400)
			w.clock.Advance(time.Second)
			var errs [2]error
			var group sync.WaitGroup
			start := make(chan struct{})
			for i, customer := range []billing.CustomerID{used, plain} {
				group.Go(func() {
					<-start
					_, errs[i] = w.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(500), Source: "critical", SourceID: fmt.Sprintf("top-up-%d-%d", round, i)}})
				})
			}
			close(start)
			group.Wait()
			require.NoError(t, errs[0], "round %d", round)
			require.NoError(t, errs[1], "round %d", round)
			walletBalance(t, w.alpha, used, 1100, 400, 1500)
			walletBalance(t, w.alpha, plain, 500, 0, 500)
		}
		require.Contains(t, hostCLI(t, w, "balance-audit", "--merchant", "id:"+w.alpha.MerchantID().String()), "Balance integrity OK")
	})

	t.Run("OR-J40-S64/a-balances-derived-state-is-written-by-go-the-schema-keeps-only-guards", func(t *testing.T) {
		w := newWorld(t)
		mid := w.alpha.MerchantID().UUID()
		// No SQL function keeps a balance, a grant, a paid total or a rollup:
		// none of the old writers exists, and none writes the balance tables.
		rows, err := w.pool.Query(t.Context(), "SELECT p.proname FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE n.nspname = $1"+
			" AND (p.proname = ANY($2) OR p.prosrc ~* '(update|insert into)\\s+billing\\.(credit_balances|receivables|credit_transactions|credit_grants)\\M') ORDER BY 1",
			w.schema, []string{"ledger_transfers_apply_counters", "ledger_transfers_apply_lot_counters", "ledger_transfers_apply_lot_deferred",
				"ledger_transfers_queue_rollups", "settle_ledger_rollups", "record_sign_breach", "guard_ledger_rollups", "guard_ledger_account_facts",
				"credit_lots_require_books", "payment_paid_totals", "running_charge_total", "end_revenue_schedules", "add_network_activity",
				"card_network", "payment_network_activity", "dispute_network_activity", "fraud_report_network_activity",
				"enqueue_payment_settlement_event", "void_ended_renewal_invoices"})
		require.NoError(t, err)
		functions, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		require.Empty(t, functions)
		// What the database keeps of a wallet and a receivable is guards:
		// append-only facts, grants whose remaining amounts only fall.
		rows, err = w.pool.Query(t.Context(), "SELECT c.relname || '.' || t.tgname FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid JOIN pg_namespace n ON n.oid = c.relnamespace"+
			" WHERE n.nspname = $1 AND NOT t.tgisinternal AND c.relname = ANY($2)", w.schema,
			[]string{"credit_grants", "credit_transactions", "credit_balances", "receivables", "usage_accounts"})
		require.NoError(t, err)
		triggers, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		require.ElementsMatch(t, []string{
			"credit_grants.guard_credit_grant_facts", "credit_grants.immutable_credit_grants_truncate",
			"credit_transactions.immutable_credit_transactions", "credit_transactions.immutable_credit_transactions_truncate",
			"credit_balances.guard_credit_balance", "credit_balances.immutable_credit_balances_truncate",
			"receivables.guard_receivable", "receivables.immutable_receivables_truncate",
			"usage_accounts.guard_usage_account", "usage_accounts.immutable_usage_accounts_truncate",
		}, triggers)

		// A guard holds whoever writes: the schema's owner here.
		customer := billing.CustomerID(uuid.New())
		_, err = w.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(1000), Source: "critical", SourceID: "s64-grant"}})
		require.NoError(t, err)
		exec := func(statement string) error {
			_, err := w.pool.Exec(t.Context(), statement, mid, customer.UUID())
			return err
		}
		grants, transactions, balances := booksTable(w, "credit_grants"), booksTable(w, "credit_transactions"), booksTable(w, "credit_balances")
		where := " WHERE merchant_id = $1 AND customer_id = $2"
		require.ErrorContains(t, exec("UPDATE "+grants+" SET remaining = remaining + 1"+where), "remaining amount only falls")
		require.ErrorContains(t, exec("UPDATE "+grants+" SET amount = amount + 1"+where), "remaining amount only falls")
		require.ErrorContains(t, exec("DELETE FROM "+grants+where), "remaining amount only falls")
		require.ErrorContains(t, exec("UPDATE "+grants+" SET emptied_at = now()"+where), "credit_grants_emptied_check")
		require.ErrorContains(t, exec("UPDATE "+transactions+" SET amount = amount + 1"+where), "immutable billing facts")
		require.ErrorContains(t, exec("DELETE FROM "+transactions+where), "immutable billing facts")
		require.ErrorContains(t, exec("UPDATE "+balances+" SET balance = -1"+where), "credit_balances_balance_check")
		require.ErrorContains(t, exec("UPDATE "+balances+" SET opened_at = opened_at - interval '1 day'"+where), "cannot be rewritten")
		require.ErrorContains(t, exec("UPDATE "+balances+" SET currency = 'EUR'"+where), "cannot be rewritten")
		require.ErrorContains(t, exec("DELETE FROM "+balances+where), "cannot be rewritten")
		// The usage account its grant's wallet opened anchors its periods.
		accounts := booksTable(w, "usage_accounts")
		_, err = w.pool.Exec(t.Context(), "INSERT INTO "+accounts+" AS u (merchant_id, customer_id, currency, opened_at) VALUES ($1, $2, 'CREDITS', now())"+
			" ON CONFLICT (merchant_id, customer_id, currency) DO UPDATE SET opened_at = COALESCE(u.opened_at, now())", mid, customer.UUID())
		require.NoError(t, err)
		require.ErrorContains(t, exec("UPDATE "+accounts+" SET opened_at = opened_at - interval '1 day'"+where), "cannot be rewritten")
		require.ErrorContains(t, exec("UPDATE "+accounts+" SET currency = 'EUR'"+where), "cannot be rewritten")
		require.ErrorContains(t, exec("DELETE FROM "+accounts+where), "cannot be rewritten")

		// A grant is emptied once: spent whole, its emptied instant never moves.
		require.NoError(t, booksTx(t, w, func(ctx context.Context, q *gen.Queries) error {
			_, err := ledger.NewBook(q, mid, w.clock.Now).Spend(ctx, customer.UUID(), walletUnit, 1000, customer.String(), "critical",
				ledger.Coord{Operation: ledger.OpCapture, Source: "critical", SourceID: "s64-spend"})
			return err
		}))
		var remaining int64
		var emptied *time.Time
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT remaining, emptied_at FROM "+grants+where, mid, customer.UUID()).Scan(&remaining, &emptied))
		require.Zero(t, remaining)
		require.NotNil(t, emptied)
		require.ErrorContains(t, exec("UPDATE "+grants+" SET emptied_at = emptied_at - interval '1 day'"+where), "remaining amount only falls")
		require.Contains(t, hostCLI(t, w, "balance-audit", "--merchant", "id:"+w.alpha.MerchantID().String()), "Balance integrity OK")
	})
}
