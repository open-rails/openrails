//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/stretchr/testify/require"
)

func TestLedgerMaintenance(t *testing.T) {
	t.Run("OR-J31-S02/a-restore-whose-lot-or-balance-disagrees-with-its-transactions-is-refused-at-commit", func(t *testing.T) {
		for _, mode := range []string{"valid", "unfinished", "balance", "lot", "changed-after-finish"} {
			t.Run(mode, func(t *testing.T) {
				source := newWorld(t)
				w, client := archiveTarget(t, source)
				merchant := client.MerchantID().UUID()
				tx, err := w.pool.Begin(t.Context())
				require.NoError(t, err)
				defer tx.Rollback(context.Background())
				_, err = tx.Exec(t.Context(), "SELECT set_config('openrails.merchant_id', $1, true)", merchant.String())
				require.NoError(t, err)
				// A restore's receipt, as merchantarchive writes it.
				var receipt uuid.UUID
				require.NoError(t, tx.QueryRow(t.Context(), "INSERT INTO "+pgx.Identifier{w.schema, "maintenance_runs"}.Sanitize()+
					" (merchant_id,kind,actor) VALUES ($1,'billing_restore','merchantarchive') RETURNING id", merchant).Scan(&receipt))
				// Deliberately malformed imported state: a balance or a lot no
				// transaction accounts for. The database refuses it at COMMIT.
				corrupt := func(what string) {
					var customer uuid.UUID
					require.NoError(t, tx.QueryRow(t.Context(), "INSERT INTO "+pgx.Identifier{w.schema, "customers"}.Sanitize()+" (merchant_id) VALUES ($1) RETURNING id", merchant).Scan(&customer))
					if what == "lot" {
						_, err := tx.Exec(t.Context(), "INSERT INTO "+pgx.Identifier{w.schema, "credit_lots"}.Sanitize()+
							" (merchant_id,customer_id,unit,unit_scale,units,units_remaining,funding_source,source,invoker,starts_at) VALUES ($1,$2,'USD',6,5,5,'grant','critical','critical',now())", merchant, customer)
						require.NoError(t, err)
						return
					}
					_, err := tx.Exec(t.Context(), "INSERT INTO "+pgx.Identifier{w.schema, "balances"}.Sanitize()+
						" (merchant_id,customer_id,currency,amount,owed) VALUES ($1,$2,'USD',1,0)", merchant, customer)
					require.NoError(t, err)
				}
				if mode == "balance" || mode == "lot" {
					corrupt(mode)
				}
				if mode != "unfinished" {
					_, err = tx.Exec(t.Context(), "UPDATE "+pgx.Identifier{w.schema, "maintenance_runs"}.Sanitize()+
						" SET status='completed',finished_at=now(),summary=jsonb_build_object('digest',$2::text,'rows',0) WHERE merchant_id=$1 AND id=$3",
						merchant, strings.Repeat("a", 64), receipt)
					require.NoError(t, err, "receipt finalization leaves the balance check to COMMIT")
				}
				if mode == "changed-after-finish" {
					corrupt("balance")
				}
				err = tx.Commit(t.Context())
				switch mode {
				case "valid":
					require.NoError(t, err)
				case "unfinished":
					require.ErrorContains(t, err, "unfinished billing restore")
				default:
					require.ErrorContains(t, err, "billing restore balance integrity mismatch")
				}
				if mode != "valid" {
					// The refused transaction leaves an empty, usable destination.
					_, err := client.ImportBillingArchive(t.Context(), bytes.NewReader(archiveBytes(t, source.alpha)))
					require.NoError(t, err)
				}
			})
		}
	})

	t.Run("OR-J22-S04/concurrent-credit-replay-and-manual-ledger-diagnostic", func(t *testing.T) {
		w := newWorld(t)
		customer := billing.CustomerID(uuid.New())
		input := []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: "USD", Amount: 1000, Source: "critical", SourceID: "concurrent-ledger"}}
		var results [2][]billing.CreditGrant
		var errs [2]error
		var group sync.WaitGroup
		start := make(chan struct{})
		for i := range results {
			group.Go(func() {
				<-start
				results[i], errs[i] = w.alpha.CreateCreditGrants(t.Context(), input)
			})
		}
		close(start)
		group.Wait()
		for i := range results {
			require.NoError(t, errs[i])
			require.Len(t, results[i], 1)
		}
		require.Equal(t, results[0][0].ID, results[1][0].ID)
		require.NotEqual(t, results[0][0].Replayed, results[1][0].Replayed)
		balance(t, w.alpha, customer, 1000, 0, 1000)
		ledger, err := w.alpha.ListBalanceTransactions(t.Context(), customer, billing.BalanceTransactionListParams{Currency: "USD"})
		require.NoError(t, err)
		require.Len(t, ledger.Items, 1)
		meterForCapture(t, w)
		lease := newLease()
		deplete := numbered(1, billing.LeaseUsage{CustomerID: customer, Invoker: customer.String(), InvokerType: billing.InvokerTypeCustomer, Currency: "USD",
			EventType: "compute", Dimensions: map[string]int64{"units": 1}, Amount: ptr(int64(1000)), Source: "critical", SourceID: "deplete"})
		settleUsage(t, w.alpha, lease, deplete...)
		balance(t, w.alpha, customer, 0, 1000, 1000)
		replay := settleUsage(t, w.alpha, lease, deplete...)
		require.EqualValues(t, 1, replay.Usage.ThroughN, "a resend answers its receipt")
		out := syncLease(t, w.alpha, billing.SyncLeasesParams{LeaseID: lease, Views: []billing.ViewParams{computeView(customer)}})
		require.Zero(t, lineOf(t, viewOf(t, out, customer), catalog.BalanceLimit).Remaining, "pending usage is off the balance as if posted")
		balance(t, w.alpha, customer, 0, 1000, 1000)
		fleet := startFleet(t, w)
		nextMonth(w)
		postDays(t, fleet)
		balance(t, w.alpha, customer, 0, 0, 0)
		ledger, err = w.alpha.ListBalanceTransactions(t.Context(), customer, billing.BalanceTransactionListParams{Currency: "USD"})
		require.NoError(t, err)
		require.Len(t, ledger.Items, 2, "the resend leaves no extra transfer")
		require.Contains(t, hostCLI(t, w, "ledger-audit", "--merchant", "id:"+w.alpha.MerchantID().String()), "Ledger integrity OK")

		// Privileged corruption is fixture injection, not a supported money API.
		// The operator diagnostic must still detect it without a periodic worker.
		tx, err := w.pool.Begin(t.Context())
		require.NoError(t, err)
		defer tx.Rollback(context.Background())
		table := pgx.Identifier{w.schema, "ledger_accounts"}.Sanitize()
		_, err = tx.Exec(t.Context(), "ALTER TABLE "+table+" DISABLE TRIGGER guard_ledger_account_facts")
		require.NoError(t, err)
		_, err = tx.Exec(t.Context(), "UPDATE "+table+" SET credits_posted=credits_posted+1 WHERE merchant_id=$1 AND customer_id=$2 AND account_type='customer_units'", w.alpha.MerchantID().UUID(), customer.UUID())
		require.NoError(t, err)
		_, err = tx.Exec(t.Context(), "ALTER TABLE "+table+" ENABLE TRIGGER guard_ledger_account_facts")
		require.NoError(t, err)
		require.NoError(t, tx.Commit(t.Context()))
		output, err := hostCLIResult(t, w, "ledger-audit", "--merchant", "id:"+w.alpha.MerchantID().String())
		require.Error(t, err)
		require.Contains(t, output, "FAIL(1)")
		require.Contains(t, output, "conservation:")
		require.Contains(t, output, "counter drift:")
	})
}
