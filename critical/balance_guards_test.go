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
	moneybalance "github.com/open-rails/openrails/internal/modules/money/balance"
)

// A balance's lots and rows are written by Go, one customer at a time; the
// schema keeps only their guards.
func TestBalanceGuards(t *testing.T) {
	t.Run("OR-J40-S06/concurrent-top-ups-of-customers-with-and-without-pending-usage-all-commit", func(t *testing.T) {
		w := newWorld(t)
		meterForCapture(t, w)
		// A top-up posts nothing of the customer's pending usage, and two
		// customers' top-ups share no row: neither waits on the other.
		for round := range 16 {
			used, plain := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
			_, err := w.alpha.CreateCreditGrants(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: used, Currency: "USD", Amount: 1000, Source: "critical", SourceID: fmt.Sprintf("fund-%d", round)}})
			require.NoError(t, err)
			spend(t, w.alpha, used, fmt.Sprintf("use-%d", round), 400)
			w.clock.Advance(time.Second)
			var errs [2]error
			var group sync.WaitGroup
			start := make(chan struct{})
			for i, customer := range []billing.CustomerID{used, plain} {
				group.Go(func() {
					<-start
					_, errs[i] = w.alpha.CreateCreditGrants(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: "USD", Amount: 500, Source: "critical", SourceID: fmt.Sprintf("top-up-%d-%d", round, i)}})
				})
			}
			close(start)
			group.Wait()
			require.NoError(t, errs[0], "round %d", round)
			require.NoError(t, errs[1], "round %d", round)
			balance(t, w.alpha, used, 1100, 400, 1500)
			balance(t, w.alpha, plain, 500, 0, 500)
		}
		require.Contains(t, hostCLI(t, w, "balance-audit", "--merchant", "id:"+w.alpha.MerchantID().String()), "Balance integrity OK")
	})

	t.Run("OR-J40-S64/a-balances-derived-state-is-written-by-go-the-schema-keeps-only-guards", func(t *testing.T) {
		w := newWorld(t)
		mid := w.alpha.MerchantID().UUID()
		// No SQL function keeps a balance, a lot, a paid total or a rollup:
		// none of the old writers exists, and none writes the balance tables.
		rows, err := w.pool.Query(t.Context(), "SELECT p.proname FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE n.nspname = $1"+
			" AND (p.proname = ANY($2) OR p.prosrc ~* '(update|insert into)\\s+billing\\.(money_accounts|balance_transactions|credit_lots|processor_fees)\\M') ORDER BY 1",
			w.schema, []string{"ledger_transfers_apply_counters", "ledger_transfers_apply_lot_counters", "ledger_transfers_apply_lot_deferred",
				"ledger_transfers_queue_rollups", "settle_ledger_rollups", "record_sign_breach", "guard_ledger_rollups", "guard_ledger_account_facts",
				"credit_lots_require_books", "payment_paid_totals", "running_charge_total", "end_revenue_schedules", "add_network_activity",
				"card_network", "payment_network_activity", "dispute_network_activity", "fraud_report_network_activity",
				"enqueue_payment_settlement_event", "void_ended_renewal_invoices"})
		require.NoError(t, err)
		functions, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		require.Empty(t, functions)
		// What the database keeps of a balance is guards: append-only facts,
		// lots whose remaining units only fall.
		rows, err = w.pool.Query(t.Context(), "SELECT c.relname || '.' || t.tgname FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid JOIN pg_namespace n ON n.oid = c.relnamespace"+
			" WHERE n.nspname = $1 AND NOT t.tgisinternal AND c.relname = ANY($2)", w.schema,
			[]string{"credit_lots", "balance_transactions", "money_accounts", "processor_fees"})
		require.NoError(t, err)
		triggers, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		require.ElementsMatch(t, []string{
			"credit_lots.guard_credit_lot_facts", "credit_lots.immutable_credit_lots_truncate",
			"balance_transactions.immutable_balance_transactions", "balance_transactions.immutable_balance_transactions_truncate",
			"money_accounts.guard_money_account", "money_accounts.immutable_money_accounts_truncate",
			"processor_fees.immutable_processor_fees", "processor_fees.immutable_processor_fees_truncate",
		}, triggers)

		// A guard holds whoever writes: the schema's owner here.
		customer := billing.CustomerID(uuid.New())
		_, err = w.alpha.CreateCreditGrants(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: "USD", Amount: 1000, Source: "critical", SourceID: "s64-lot"}})
		require.NoError(t, err)
		exec := func(statement string) error {
			_, err := w.pool.Exec(t.Context(), statement, mid, customer.UUID())
			return err
		}
		lots, transactions, balances := booksTable(w, "credit_lots"), booksTable(w, "balance_transactions"), booksTable(w, "money_accounts")
		where := " WHERE merchant_id = $1 AND customer_id = $2"
		require.ErrorContains(t, exec("UPDATE "+lots+" SET units_remaining = units_remaining + 1"+where), "remaining units only fall")
		require.ErrorContains(t, exec("UPDATE "+lots+" SET units = units + 1"+where), "remaining units only fall")
		require.ErrorContains(t, exec("DELETE FROM "+lots+where), "remaining units only fall")
		require.ErrorContains(t, exec("UPDATE "+lots+" SET emptied_at = now()"+where), "credit_lots_emptied_check")
		require.ErrorContains(t, exec("UPDATE "+transactions+" SET amount = amount + 1"+where), "immutable billing facts")
		require.ErrorContains(t, exec("DELETE FROM "+transactions+where), "immutable billing facts")
		require.ErrorContains(t, exec("UPDATE "+balances+" SET balance = -1"+where), "money_accounts_balance_check")
		require.ErrorContains(t, exec("UPDATE "+balances+" SET balance_opened_at = balance_opened_at - interval '1 day'"+where), "cannot be rewritten")
		require.ErrorContains(t, exec("UPDATE "+balances+" SET currency = 'EUR'"+where), "cannot be rewritten")
		require.ErrorContains(t, exec("DELETE FROM "+balances+where), "cannot be rewritten")

		// A lot is emptied once: spent whole, its emptied instant never moves.
		require.NoError(t, booksTx(t, w, func(ctx context.Context, q *gen.Queries) error {
			_, err := moneybalance.New(q, mid, w.clock.Now).Spend(ctx, customer.UUID(), "USD", 1000, customer.String(), "critical",
				moneybalance.Coord{Operation: moneybalance.OpCapture, Source: "critical", SourceID: "s64-spend"})
			return err
		}))
		var remaining int64
		var emptied *time.Time
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT units_remaining, emptied_at FROM "+lots+where, mid, customer.UUID()).Scan(&remaining, &emptied))
		require.Zero(t, remaining)
		require.NotNil(t, emptied)
		require.ErrorContains(t, exec("UPDATE "+lots+" SET emptied_at = emptied_at - interval '1 day'"+where), "remaining units only fall")
		require.Contains(t, hostCLI(t, w, "balance-audit", "--merchant", "id:"+w.alpha.MerchantID().String()), "Balance integrity OK")
	})
}
