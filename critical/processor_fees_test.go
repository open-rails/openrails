//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/stripemock"
)

// TestProcessorFees is processor_fees: Stripe's fees, read from the balance
// transactions of the charges, refunds and disputes recorded, each once.
func TestProcessorFees(t *testing.T) {
	t.Run("OR-J40-S66/a-payout-notice-needs-no-read-and-keeps-the-payment-fee", func(t *testing.T) {
		m := newDisputedMembership(t)
		w, mid := m.a.world, m.a.alpha.MerchantID().UUID()
		m.notice(t, "evt_payout_ignored", "payout.paid", stripemock.Object{"id": "po_ignored", "object": "payout", "status": "paid"})
		require.False(t, runPass(t, quietFleet(t, w)))
		require.Zero(t, m.p.core.Reads("/v1/payouts/po_ignored"))
		require.Equal(t, []int64{590_000}, feeRows(t, w, mid, "processing"))
		require.EqualValues(t, -590_000, feesIn(t, m.a.alpha, window(w), "USD"), "the charge's fee, as cash reads it")
		var removed bool
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT to_regclass($1) IS NULL AND to_regclass($2) IS NULL",
			booksTable(w, "bank_accounts"), booksTable(w, "stripe_payout_reads")).Scan(&removed))
		require.True(t, removed, "a fresh schema has no payout queue or bank accounts")
	})

	t.Run("OR-J40-S40/a-stripe-charge-fee-and-a-dispute-fee-post-once-exactly", func(t *testing.T) {
		m := newDisputedMembership(t)
		w, mid := m.a.world, m.a.alpha.MerchantID().UUID()
		fleet := quietFleet(t, w)

		// The $10.00 charge queued its fee read; the billing pass records
		// Stripe's 2.9% + 30¢, 59¢: 590000 micros.
		require.False(t, runPass(t, fleet))
		require.EqualValues(t, 590_000, feeSum(t, w, mid, "processing", "USD"))
		require.Equal(t, []int64{590_000}, feeRows(t, w, mid, "processing"))
		require.Zero(t, queuedFeeReads(t, w, mid))
		require.EqualValues(t, -590_000, feesIn(t, m.a.alpha, window(w), "USD"))

		// Its balance transaction read again records nothing new.
		_, err := w.pool.Exec(t.Context(), "INSERT INTO "+booksTable(w, "stripe_fee_reads")+" (merchant_id, psp_id, ref, kind, due_at)"+
			" SELECT merchant_id, psp_id, transaction_id, 'payment', now() FROM "+booksTable(w, "payments")+" WHERE merchant_id=$1 AND id=$2", mid, m.payment.UUID())
		require.NoError(t, err)
		require.False(t, runPass(t, fleet))
		require.Equal(t, []int64{590_000}, feeRows(t, w, mid, "processing"))

		// A dispute withdraws the charge and Stripe's $15.00 dispute fee: the
		// fee is recorded once, though the dispute is read again as it changes.
		m.notice(t, "evt_fee_dispute", "charge.dispute.created", m.p.core.ChargeDispute("dp_fees", m.charge, "needs_response", "fraudulent"))
		require.False(t, runPass(t, fleet))
		require.EqualValues(t, 15_000_000, feeSum(t, w, mid, "dispute", "USD"))
		m.notice(t, "evt_fee_dispute_review", "charge.dispute.updated", m.p.core.ChargeDispute("dp_fees", m.charge, "under_review", "fraudulent"))
		require.False(t, runPass(t, fleet))
		require.Equal(t, 2, m.p.core.Reads("/v1/disputes/dp_fees"), "a dispute whose status changes is read again")
		require.Equal(t, []int64{15_000_000}, feeRows(t, w, mid, "dispute"))
		require.EqualValues(t, -15_590_000, feesIn(t, m.a.alpha, window(w), "USD"), "the charge's fee and the dispute's, once each")

		// A notice that changes nothing keeps a failing read's count; the
		// dispute won reads it afresh, and Stripe's returned fee is recorded
		// back, negative.
		m.p.core.Intercept(func(r *http.Request) bool {
			return r.Method == http.MethodGet && r.URL.Path == "/v1/disputes/dp_fees"
		}, unavailable)
		m.notice(t, "evt_fee_dispute_same", "charge.dispute.updated", m.p.core.ChargeDispute("dp_fees", m.charge, "under_review", "fraudulent"))
		require.False(t, runPass(t, fleet))
		attempts, _ := feeRead(t, w, mid, "dispute")
		require.Equal(t, 1, attempts)
		m.notice(t, "evt_fee_dispute_same_again", "charge.dispute.updated", m.p.core.ChargeDispute("dp_fees", m.charge, "under_review", "fraudulent"))
		attempts, _ = feeRead(t, w, mid, "dispute")
		require.Equal(t, 1, attempts, "a notice that changes no status resets no failures")
		m.p.core.ClearIntercepts()
		m.notice(t, "evt_fee_dispute_won", "charge.dispute.closed", m.p.core.ChargeDispute("dp_fees", m.charge, "won", "fraudulent"))
		attempts, _ = feeRead(t, w, mid, "dispute")
		require.Zero(t, attempts)
		require.False(t, runPass(t, fleet))
		require.ElementsMatch(t, []int64{15_000_000, -15_000_000}, feeRows(t, w, mid, "dispute"))
		require.Zero(t, feeSum(t, w, mid, "dispute", "USD"))
		require.Zero(t, queuedFeeReads(t, w, mid))
		require.EqualValues(t, -590_000, feesIn(t, m.a.alpha, window(w), "USD"), "the dispute's fee returned")

		// A charge in euros settles in the account's pounds: its fee is in
		// pounds, on the settled amount (20.00 EUR at 0.8 is 16.00 GBP; 2.9%
		// + 30p is 76p), and none is in euros. A read Stripe fails
		// waits, and the pass and the charge stand.
		m.p.core.SetSettlement("gbp", 0.8)
		price := mrrPlan(t, m.a.alpha, "fees-eur", billing.CreatePriceParams{Currency: "EUR", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 20_000_000, BillingIntervalMonths: ptr(1)}})
		buyMRRPlan(t, m.a, m.p, price, 20_000_000, "fees-eur")
		m.p.core.Intercept(func(r *http.Request) bool {
			return r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "balance_transaction")
		}, unavailable)
		require.False(t, runPass(t, fleet), "a fee read that fails never fails the pass")
		require.EqualValues(t, 590_000, feeSum(t, w, mid, "processing", "USD"))
		attempts, parked := feeRead(t, w, mid, "payment")
		require.Equal(t, 1, attempts)
		require.False(t, parked)

		// The eighth failure raises fees.unread and the read waits for
		// it: no pass reads it again until the finding is fixed.
		_, err = w.pool.Exec(t.Context(), "UPDATE "+booksTable(w, "stripe_fee_reads")+" SET attempts=7, due_at=now() WHERE merchant_id=$1", mid)
		require.NoError(t, err)
		require.False(t, runPass(t, fleet))
		attempts, parked = feeRead(t, w, mid, "payment")
		require.Equal(t, 8, attempts)
		require.True(t, parked)
		findings, err := m.a.alphaRemote.ListFindings(t.Context(), billing.FindingListParams{Type: "fees.unread"})
		require.NoError(t, err)
		require.Len(t, findings.Items, 1)
		require.Equal(t, billing.FindingStatus("requires_review"), findings.Items[0].Status)
		m.p.core.ClearIntercepts()
		require.False(t, runPass(t, fleet))
		attempts, parked = feeRead(t, w, mid, "payment")
		require.Equal(t, 8, attempts, "a read waiting for its finding is not read")
		require.True(t, parked)
		require.EqualValues(t, 590_000, feeSum(t, w, mid, "processing", "USD"))
		_, err = m.a.alphaRemote.ResolveFinding(t.Context(), findings.Items[0].ID, billing.ResolveFindingParams{Outcome: billing.FindingApprove, Notes: "credentials fixed"})
		require.NoError(t, err)
		attempts, parked = feeRead(t, w, mid, "payment")
		require.Zero(t, attempts)
		require.False(t, parked)
		require.False(t, runPass(t, fleet))
		require.EqualValues(t, 760_000, feeSum(t, w, mid, "processing", "GBP"))
		require.EqualValues(t, 590_000, feeSum(t, w, mid, "processing", "USD"))
		require.Zero(t, feeSum(t, w, mid, "processing", "EUR"))
		require.Len(t, feeRows(t, w, mid, "processing"), 2)
		require.Zero(t, queuedFeeReads(t, w, mid))

		// A refund Stripe returns part of its fee on records the fee back.
		var eur string
		for _, effect := range m.p.effects(t) {
			if strings.EqualFold(effect.Currency, "eur") {
				eur = effect.ID
			}
		}
		require.NotEmpty(t, eur)
		refund, err := m.p.core.RefundReturningFee(eur, 500, 15)
		require.NoError(t, err)
		m.notice(t, "evt_fee_refund", "refund.created", refund)
		require.False(t, runPass(t, fleet))
		require.EqualValues(t, 610_000, feeSum(t, w, mid, "processing", "GBP"))
		require.Len(t, feeRows(t, w, mid, "processing"), 3)
		require.Zero(t, queuedFeeReads(t, w, mid))
		require.EqualValues(t, -610_000, feesIn(t, m.a.alpha, window(w), "GBP"), "the euro charge's fee in pounds, less what the refund returned")
		require.EqualValues(t, -590_000, feesIn(t, m.a.alpha, window(w), "USD"))
		require.Zero(t, feesIn(t, m.a.alpha, window(w), "EUR"))
	})
	t.Run("OR-J40-S41/a-prevention-refund-reads-through-its-dispute", func(t *testing.T) {
		m := newDisputedMembership(t)
		w, mid := m.a.world, m.a.alpha.MerchantID().UUID()
		fleet := quietFleet(t, w)
		require.False(t, runPass(t, fleet))
		m.p.core.ChargeDispute("dp_rdr_fees", m.charge, "lost", "subscription_canceled")

		// The customer held, the RDR resolution's refund books only after
		// the billing pass has read its dispute.
		hold, err := w.pool.Begin(t.Context())
		require.NoError(t, err)
		defer hold.Rollback(context.Background()) //nolint:errcheck
		_, err = hold.Exec(t.Context(), "SELECT 1 FROM "+booksTable(w, "customers")+" WHERE merchant_id=$1 AND id=$2 FOR NO KEY UPDATE", mid, m.sub.CustomerID.UUID())
		require.NoError(t, err)
		body := stripeNotice(t, "evt_rdr_fees", "charge.dispute.created", m.dispute("dp_rdr_fees", "lost", "resolution", "subscription_canceled"))
		delivered := deliverAsync(m.a, body)
		require.Eventually(t, func() bool {
			var n int
			require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+booksTable(w, "disputes")+" WHERE merchant_id=$1 AND provider_ref='dp_rdr_fees'", mid).Scan(&n))
			return n == 1
		}, 20*time.Second, 50*time.Millisecond)
		require.False(t, runPass(t, fleet))
		require.Equal(t, []int64{15_000_000}, feeRows(t, w, mid, "dispute"))
		require.Zero(t, queuedFeeReads(t, w, mid))
		require.NoError(t, hold.Commit(t.Context()))
		require.NoError(t, <-delivered)
		reversals := m.reversals(t)
		require.Len(t, reversals, 1)
		require.Equal(t, "dp_rdr_fees", reversals[0].TransactionID)
		require.Zero(t, queuedFeeReads(t, w, mid), "a prevention refund reads through its dispute, never as a refund")

		// The case changes later: its next read records the returned fee.
		m.p.core.ChargeDispute("dp_rdr_fees", m.charge, "won", "subscription_canceled")
		m.notice(t, "evt_rdr_fees_won", "charge.dispute.updated", m.dispute("dp_rdr_fees", "won", "resolution", "subscription_canceled"))
		require.False(t, runPass(t, fleet))
		require.ElementsMatch(t, []int64{15_000_000, -15_000_000}, feeRows(t, w, mid, "dispute"))
		require.Zero(t, m.p.core.Reads("/v1/refunds/dp_rdr_fees"))
		require.Zero(t, queuedFeeReads(t, w, mid))
		require.EqualValues(t, -590_000, feesIn(t, m.a.alpha, window(w), "USD"), "the charge's fee; the dispute's came back")
	})
}

// unavailable answers an intercepted Stripe request 503.
func unavailable(r *http.Request, _ func() *http.Response) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody, Header: http.Header{}, Request: r}, nil
}

// deliverAsync posts a signed Stripe notice from another goroutine and
// reports how it was answered.
func deliverAsync(a *authorityWorld, body []byte) <-chan error {
	done := make(chan error, 1)
	go func() {
		r, err := http.NewRequestWithContext(context.Background(), http.MethodPost, a.server.URL+"/v1/webhooks/stripe/acct_e2e", bytes.NewReader(body))
		if err != nil {
			done <- err
			return
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Stripe-Signature", stripeSignature(body, "whsec_critical_fixture"))
		response, err := a.server.Client().Do(r)
		if err != nil {
			done <- err
			return
		}
		defer response.Body.Close()
		raw, _ := io.ReadAll(response.Body)
		if response.StatusCode != http.StatusOK {
			done <- fmt.Errorf("notice answered %d: %s", response.StatusCode, raw)
			return
		}
		done <- nil
	}()
	return done
}

// feeRows is the merchant's processor fees of a kind (processing or
// dispute), negative where given back, in the order they occurred.
func feeRows(t *testing.T, w *world, merchant uuid.UUID, kind string) []int64 {
	t.Helper()
	rows, err := w.pool.Query(t.Context(), "SELECT amount FROM "+booksTable(w, "processor_fees")+" WHERE merchant_id=$1 AND kind=$2 ORDER BY occurred_at, balance_transaction",
		merchant, kind)
	require.NoError(t, err)
	out, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	require.NoError(t, err)
	return out
}

// feeSum is the merchant's processor fees of a kind in a currency, net of
// what was given back.
func feeSum(t *testing.T, w *world, merchant uuid.UUID, kind, currency string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT COALESCE(sum(amount), 0)::bigint FROM "+booksTable(w, "processor_fees")+" WHERE merchant_id=$1 AND kind=$2 AND currency=$3",
		merchant, kind, currency).Scan(&n))
	return n
}

// queuedFeeReads counts the merchant's fee reads still queued.
func queuedFeeReads(t *testing.T, w *world, merchant uuid.UUID) int {
	t.Helper()
	var n int
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema, "stripe_fee_reads"}.Sanitize()+" WHERE merchant_id=$1", merchant).Scan(&n))
	return n
}

// feeRead is the merchant's one queued fee read of a kind: its failures, and
// whether it waits for its finding.
func feeRead(t *testing.T, w *world, merchant uuid.UUID, kind string) (int, bool) {
	t.Helper()
	var attempts int
	var parked bool
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT attempts, due_at = 'infinity' FROM "+booksTable(w, "stripe_fee_reads")+" WHERE merchant_id=$1 AND kind=$2", merchant, kind).Scan(&attempts, &parked))
	return attempts, parked
}
