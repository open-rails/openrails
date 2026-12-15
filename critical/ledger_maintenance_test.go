//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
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
	t.Run("OR-J31-S24/a-restore-whose-grant-or-balance-disagrees-with-its-transactions-is-refused-at-commit", func(t *testing.T) {
		for _, mode := range []string{"valid", "unfinished", "balance", "grant", "changed-after-finish"} {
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
				// Deliberately malformed imported state: a balance or a grant no
				// transaction accounts for. The database refuses it at COMMIT.
				corrupt := func(what string) {
					var customer uuid.UUID
					require.NoError(t, tx.QueryRow(t.Context(), "INSERT INTO "+pgx.Identifier{w.schema, "customers"}.Sanitize()+" (merchant_id) VALUES ($1) RETURNING id", merchant).Scan(&customer))
					if what == "grant" {
						_, err := tx.Exec(t.Context(), "INSERT INTO "+pgx.Identifier{w.schema, "credit_grants"}.Sanitize()+
							" (merchant_id,customer_id,currency,unit_scale,amount,remaining,priority,funding_source,paid_amount,source,invoker,effective_at) VALUES ($1,$2,$3,2,5,5,1,'grant',0,'critical','critical',now())", merchant, customer, walletUnit)
						require.NoError(t, err)
						return
					}
					_, err := tx.Exec(t.Context(), "INSERT INTO "+pgx.Identifier{w.schema, "credit_balances"}.Sanitize()+
						" (merchant_id,customer_id,currency,balance,opened_at) VALUES ($1,$2,$3,1,now())", merchant, customer, walletUnit)
					require.NoError(t, err)
				}
				if mode == "balance" || mode == "grant" {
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
					_, err := importArchive(t.Context(), client, bytes.NewReader(archiveBytes(t, source.alpha)))
					require.NoError(t, err)
				}
			})
		}
	})

	t.Run("OR-J22-S311/balance-audit-stdout-is-one-json-document", func(t *testing.T) {
		w := newWorld(t, calendarMonths)
		customer := billing.CustomerID(uuid.New())
		_, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
			CustomerID: customer, Currency: "USD", Amount: decUSD(10_000_000), Source: "critical", SourceID: "audit-output",
		}})
		require.NoError(t, err)
		selector := "id:" + w.alpha.MerchantID().String()
		healthy, err := hostCLICommand(t, w, nil, "balance-audit", "--merchant", selector, "--format", "json").Output()
		require.NoError(t, err)
		var result struct {
			Unhealthy int `json:"unhealthy"`
		}
		require.NoError(t, json.Unmarshal(healthy, &result), string(healthy))
		require.Zero(t, result.Unhealthy)
		require.Contains(t, hostCLI(t, w, "balance-audit", "--merchant", selector), "Balance integrity OK")

		_, err = w.pool.Exec(t.Context(), "UPDATE "+booksTable(w, "credit_balances")+" SET balance=balance+1 WHERE merchant_id=$1 AND customer_id=$2 AND currency='USD'",
			w.alpha.MerchantID().UUID(), customer.UUID())
		require.NoError(t, err)
		drifted, err := hostCLICommand(t, w, nil, "balance-audit", "--merchant", selector, "--format", "json").Output()
		require.Error(t, err)
		require.NoError(t, json.Unmarshal(drifted, &result), string(drifted))
		require.Equal(t, 1, result.Unhealthy)
	})

	t.Run("OR-J22-S302/concurrent-credit-replay-and-manual-balance-diagnostic", func(t *testing.T) {
		w := newWorld(t, calendarMonths)
		customer := billing.CustomerID(uuid.New())
		input := []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(1000), Source: "critical", SourceID: "concurrent-ledger"}}
		var results [2][]billing.CreditGrant
		var errs [2]error
		var group sync.WaitGroup
		start := make(chan struct{})
		for i := range results {
			group.Go(func() {
				<-start
				results[i], errs[i] = w.alpha.Customers().Credit(t.Context(), input)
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
		walletBalance(t, w.alpha, customer, 1000, 0, 1000)
		ledger, err := invoke[*billing.ListPage[billing.CreditTransaction]](t.Context(), w.alpha, "ListCreditTransactions", customer, billing.CreditTransactionListParams{Currency: walletUnit})
		require.NoError(t, err)
		require.Len(t, ledger.Items, 1)
		meterForCapture(t, w)
		stream := newStream()
		deplete := []billing.UsageEvent{billing.UsageEvent{CustomerID: customer, Invoker: customer.String(), Currency: walletUnit,
			EventType: "compute", Properties: billing.UsageProperties{"units": 1}, Amount: ptr(decCredits(1000)), Source: "critical", ID: "deplete"}}
		settleUsage(t, w.alpha, stream, deplete...)
		walletBalance(t, w.alpha, customer, 0, 1000, 1000)
		resendUsage(t, w.alpha, stream, deplete...)
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{SessionID: stream, Views: []billing.ViewParams{walletView(customer)}})
		require.Equal(t, catalog.Decimal("0"), lineOf(t, viewOf(t, out, customer), catalog.BalanceAllowance).Remaining, "pending usage is off the balance as if posted")
		walletBalance(t, w.alpha, customer, 0, 1000, 1000)
		fleet := quietFleet(t, w)
		nextMonth(w)
		postDays(t, fleet)
		walletBalance(t, w.alpha, customer, 0, 0, 0)
		ledger, err = invoke[*billing.ListPage[billing.CreditTransaction]](t.Context(), w.alpha, "ListCreditTransactions", customer, billing.CreditTransactionListParams{Currency: walletUnit})
		require.NoError(t, err)
		require.Len(t, ledger.Items, 2, "the resend leaves no extra transaction")
		booksAudited(t, w)

		// Privileged corruption is fixture injection, not a supported money API.
		// The operator diagnostic must still detect it without a periodic worker.
		_, err = w.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{w.schema, "credit_balances"}.Sanitize()+" SET balance=balance+1 WHERE merchant_id=$1 AND customer_id=$2 AND currency=$3",
			w.alpha.MerchantID().UUID(), customer.UUID(), walletUnit)
		require.NoError(t, err)
		output, err := hostCLIResult(t, w, "balance-audit", "--merchant", "id:"+w.alpha.MerchantID().String())
		require.Error(t, err)
		require.Contains(t, output, "FAIL(1)")
		require.Contains(t, output, "customer "+customer.UUID().String()+" "+walletUnit+": wallet 1, transactions 0, ending balance 0")
	})
}
