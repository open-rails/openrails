//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

// An invoice buys a $10 pack of 25 credits beside a $90 toolkit. A reversal of
// its $100 payment reverses the credit line first, up to the line's $10; only
// that part touches the credit lot.
func TestMixedInvoiceCreditRefunds(t *testing.T) {
	t.Run("OR-J22-S07/a-pending-credit-line-refund-takes-the-whole-lot-off-the-balance-at-once", mixedPendingRefund)
	t.Run("OR-J22-S51/a-refused-refund-gives-its-credit-back", mixedRefusedRefund)
	t.Run("OR-J22-S52/a-refund-refused-after-its-lot-lapsed-expires-what-it-gives-back", mixedRefundRefusedAcrossLapse)
	t.Run("OR-J22-S55/a-refused-whole-pack-refund-of-an-arrears-customer-still-expires-at-its-lapse", mixedArrearsRefusedRefund)
	t.Run("OR-J22-S56/a-refund-settling-for-less-than-it-withdrew-after-the-lapse-retires-the-difference", mixedRefundExcessAcrossLapse)
	t.Run("OR-J22-S57/units-a-settled-refund-gives-back-to-an-arrears-customers-lot-still-expire-at-its-lapse", mixedArrearsRefundExcess)
	t.Run("OR-J22-S08/refunds-and-chargebacks-reverse-the-credit-line-first", mixedReversals)
	t.Run("OR-J22-S09/won-dispute-credit-stays-when-a-refund-found-none", mixedDisputeAroundRefund)
}

type mixedSale struct {
	a        *authorityWorld
	p        *providerLedger
	customer billing.CustomerID
	lines    []billing.InvoiceLineParams
}

func newMixedSale(t *testing.T, configure ...func(*world)) *mixedSale {
	t.Helper()
	a, p := newPaymentWorld(t, configure...)
	pack, err := a.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: "credit-pack", DisplayName: "Credit pack", Ownership: catalog.OwnershipConsumable,
		CreditGrant: &catalog.CreditGrantSpec{Currency: "USD", Amount: ptr(int64(25_000_000)), ExpiresAfterDays: ptr(365)}})
	require.NoError(t, err)
	packPrice, err := a.alpha.CreatePrice(t.Context(), billing.CreatePriceParams{ProductID: pack.ID, Key: "pack", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 10_000_000}})
	require.NoError(t, err)
	toolkit, err := a.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: "toolkit", DisplayName: "Toolkit", Ownership: catalog.OwnershipConsumable, Entitlements: []string{"toolkit:owned"}})
	require.NoError(t, err)
	toolkitPrice, err := a.alpha.CreatePrice(t.Context(), billing.CreatePriceParams{ProductID: toolkit.ID, Key: "toolkit", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 90_000_000}})
	require.NoError(t, err)
	return &mixedSale{a: a, p: p, customer: billing.CustomerID(uuid.MustParse(a.alice.ID)), lines: []billing.InvoiceLineParams{{PriceID: packPrice.ID}, {PriceID: toolkitPrice.ID}}}
}

func (m *mixedSale) buy(t *testing.T, key string) billing.PaymentID {
	t.Helper()
	input := billing.CreateMyInvoiceParams{Lines: m.lines, ExpectedTotal: ptr(int64(100_000_000)), Reusable: ptr(true),
		Payment: &billing.InvoicePaymentParams{Token: m.p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
	status, raw := m.a.request(t, http.MethodPost, "/v1/me/invoices", m.a.aliceToken, input, map[string]string{"Idempotency-Key": key})
	require.Equal(t, http.StatusCreated, status, string(raw))
	var invoice billing.Invoice
	require.NoError(t, json.Unmarshal(raw, &invoice))
	require.Equal(t, billing.InvoiceComplete, invoice.Status)
	require.NotNil(t, invoice.Payment.PaymentID)
	return *invoice.Payment.PaymentID
}

// charge names the provider charge and payment intent of payment.
func (m *mixedSale) charge(t *testing.T, payment billing.PaymentID) (string, string) {
	t.Helper()
	paid, err := m.a.alpha.GetPayment(t.Context(), payment)
	require.NoError(t, err)
	var charge, intent string
	for _, effect := range m.p.effects(t) {
		if effect.Kind == "charge" && (effect.ID == paid.TransactionID || effect.Operation == paid.TransactionID) {
			charge, intent = effect.ID, effect.Operation
		}
	}
	require.NotEmpty(t, charge)
	return charge, intent
}

func (m *mixedSale) notice(t *testing.T, id, kind string, object stripemock.Object) {
	t.Helper()
	body := stripeNotice(t, id, kind, object)
	status, raw := callback(t, m.a, "acct_e2e", body, stripeSignature(body, "whsec_critical_fixture"))
	require.Equal(t, http.StatusOK, status, raw)
}

func mixedPendingRefund(t *testing.T) {
	// Begun an hour ago: the refund settles twenty minutes on, never in the
	// future.
	m := newMixedSale(t, func(w *world) { w.clock.Advance(-time.Hour) })
	a, p := m.a, m.p
	payment := m.buy(t, "mixed-pending-refund")
	balance(t, a.alpha, m.customer, 25_000_000, 0, 25_000_000)
	// Credit without expiry is drawn after the purchased lot.
	_, err := a.alpha.CreateCreditGrants(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: m.customer, Currency: "USD", Amount: 5_000_000, Source: "critical", SourceID: "goodwill"}})
	require.NoError(t, err)
	balance(t, a.alpha, m.customer, 30_000_000, 0, 30_000_000)

	p.mu.Lock()
	p.lostRefundResponse = true
	p.mu.Unlock()
	params := billing.RefundPaymentParams{Amount: 10_000_000, Reason: "Return the credit pack"}
	_, _ = a.alpha.RefundPayment(t.Context(), "credit-pack-return", payment, params)
	refunded := 0
	for _, effect := range p.effects(t) {
		if effect.Kind == "refund" {
			refunded++
			require.EqualValues(t, 1000, effect.Amount)
		}
	}
	require.Equal(t, 1, refunded, "the provider returned the $10")
	read, err := a.alpha.GetPayment(t.Context(), payment)
	require.NoError(t, err)
	require.Zero(t, read.AmountRefunded, "the lost response leaves the refund pending")
	// $10 is the credit line's whole amount: all 25 credits left the balance
	// when the refund was asked for.
	balance(t, a.alpha, m.customer, 5_000_000, 0, 5_000_000)
	lot := paymentLot(t, a.alpha, m.customer, payment)
	grant := lotMatchesLedger(t, a.world, lot)
	require.Equal(t, billing.CreditGrantRefundPending, grant.State)
	require.EqualValues(t, 25_000_000, grant.RefundingAmount)
	require.Zero(t, grant.RefundedAmount)
	refundType := func() billing.BalanceTransactionType {
		transactions, err := a.alpha.ListBalanceTransactions(t.Context(), m.customer, billing.BalanceTransactionListParams{Currency: "USD"})
		require.NoError(t, err)
		for _, entry := range transactions.Items {
			if entry.CreditGrantID != nil && *entry.CreditGrantID == lot && entry.Amount == -25_000_000 {
				return entry.Type
			}
		}
		require.FailNow(t, "refund withdrawal is in the balance history")
		return ""
	}
	require.Equal(t, billing.BalanceTransactionRefundPending, refundType())
	_, err = a.alpha.RevokeCreditGrant(t.Context(), "", paymentLot(t, a.alpha, m.customer, payment), billing.RevokeCreditGrantParams{Reason: "abuse"})
	requireCode(t, err, billing.CodeCreditGrantHeld)

	compute, err := a.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: "compute", DisplayName: "Compute"})
	require.NoError(t, err)
	_, err = setMeterAndPrice(t.Context(), a.alpha, "compute", billing.SetMeterParams{
		EventType: "compute", ValueProperty: "units", Aggregation: catalog.AggregationSum,
	}, billing.CreatePriceParams{Kind: catalog.PriceMetered, ProductID: compute.ID, Metered: &catalog.MeteredPrice{MeteredTerms: catalog.MeteredTerms{Pricing: catalog.RatePrice{Model: catalog.ModelDynamic}}}, Currency: "USD"},
	)
	require.NoError(t, err)
	out := syncLease(t, a.alpha, billing.SyncLeasesParams{LeaseID: newLease(), Views: []billing.ViewParams{computeView(m.customer)}})
	require.EqualValues(t, 5_000_000, lineOf(t, viewOf(t, out, m.customer), catalog.BalanceLimit).Remaining, "refunding credit is not offered")
	spend(t, a.alpha, m.customer, "unrefunded", 5_000_000)
	// The usage is pending; a top-up does not post it.
	a.clock.Advance(time.Second)
	_, err = a.alpha.CreateCreditGrants(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: m.customer, Currency: "USD", Amount: 1_000_000, Source: "critical", SourceID: "top-up"}})
	require.NoError(t, err)
	balance(t, a.alpha, m.customer, 1_000_000, 5_000_000, 6_000_000)

	p.mu.Lock()
	p.lostRefundResponse = false
	p.mu.Unlock()
	a.clock.Advance(20 * time.Minute)
	fleet := startFleet(t, a.world)
	jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.provider_operation"))
	require.NoError(t, err)
	for _, job := range jobs.Jobs {
		if job.State != rivertype.JobStateCompleted && job.State != rivertype.JobStateRunning {
			_, err = fleet.JobRetry(t.Context(), job.ID)
			require.NoError(t, err)
		}
	}
	require.Eventually(t, func() bool {
		read, err := a.alpha.GetPayment(t.Context(), payment)
		return err == nil && read.AmountRefunded == 10_000_000
	}, 20*time.Second, 20*time.Millisecond)
	// The refund's settlement posted the usage first: it drew the goodwill
	// credit, and the refund's lot was already off the balance.
	balance(t, a.alpha, m.customer, 1_000_000, 0, 1_000_000)
	grant = lotMatchesLedger(t, a.world, lot)
	require.Equal(t, billing.CreditGrantRefunded, grant.State)
	require.EqualValues(t, 25_000_000, grant.RefundedAmount)
	require.Zero(t, grant.RefundingAmount)
	require.Equal(t, billing.BalanceTransactionRefund, refundType())
	var losses int
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "ledger_transfers"}.Sanitize()+
		" WHERE merchant_id = $1 AND operation = 'purchased_credit_refund' AND source = 'consumed_credit'", a.alpha.MerchantID().UUID()).Scan(&losses))
	require.Zero(t, losses, "no refunded credit was spent")
	require.Equal(t, []int64{10_000_000}, lotLegs(t, a.world, lot, "refund_deferred"), "its 25 unspent credits were worth the line's $10")
	require.Empty(t, lotLegs(t, a.world, lot, "refund_recognized"))
}

func mixedRefusedRefund(t *testing.T) {
	m := newMixedSale(t)
	a, p := m.a, m.p
	payment := m.buy(t, "mixed-refused-refund")
	balance(t, a.alpha, m.customer, 25_000_000, 0, 25_000_000)
	updated, err := a.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{a.schema, "balance_watches"}.Sanitize()+" SET funded_at = NULL WHERE merchant_id = $1 AND customer_id = $2", a.alpha.MerchantID().UUID(), m.customer.UUID())
	require.NoError(t, err)
	require.EqualValues(t, 1, updated.RowsAffected())
	p.mu.Lock()
	p.refuseRefund = true
	p.mu.Unlock()
	_, _ = a.alpha.RefundPayment(t.Context(), "credit-pack-refused", payment, billing.RefundPaymentParams{Amount: 10_000_000, Reason: "Return the credit pack"})
	var statuses []string
	rows, err := a.pool.Query(t.Context(), "SELECT status FROM "+pgx.Identifier{a.schema, "payments"}.Sanitize()+" WHERE merchant_id = $1 AND refunded_payment_id = $2",
		a.alpha.MerchantID().UUID(), payment.UUID())
	require.NoError(t, err)
	for rows.Next() {
		var status string
		require.NoError(t, rows.Scan(&status))
		statuses = append(statuses, status)
	}
	require.NoError(t, rows.Err())
	require.Equal(t, []string{"failed"}, statuses, "the provider refused the refund")
	var funded bool
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT funded_at IS NOT NULL FROM "+pgx.Identifier{a.schema, "balance_watches"}.Sanitize()+" WHERE merchant_id = $1 AND customer_id = $2", a.alpha.MerchantID().UUID(), m.customer.UUID()).Scan(&funded))
	require.True(t, funded, "the restore re-armed the balance notices")
	read, err := a.alpha.GetPayment(t.Context(), payment)
	require.NoError(t, err)
	require.Zero(t, read.AmountRefunded)
	// The refund took the lot off the balance when it was asked for, and gave
	// it back when the provider refused it; its money never left deferral.
	balance(t, a.alpha, m.customer, 25_000_000, 0, 25_000_000)
	lot := paymentLot(t, a.alpha, m.customer, payment)
	grant, err := a.alpha.GetCreditGrant(t.Context(), lot)
	require.NoError(t, err)
	require.EqualValues(t, 25_000_000, grant.RemainingAmount)
	require.Zero(t, grant.RefundedAmount, "the refund is net of its restore")
	var withdrawn, restored int64
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT COALESCE(sum(amount) FILTER (WHERE transfer_type = 'credit_refund'), 0), COALESCE(sum(amount) FILTER (WHERE transfer_type = 'credit_refund_restore'), 0) FROM "+
		pgx.Identifier{a.schema, "ledger_transfers"}.Sanitize()+" WHERE merchant_id = $1 AND credit_grant_id = $2 AND book = 'units'", a.alpha.MerchantID().UUID(), lot.UUID()).Scan(&withdrawn, &restored))
	require.EqualValues(t, 25_000_000, withdrawn)
	require.EqualValues(t, 25_000_000, restored)
	require.Empty(t, lotLegs(t, a.world, lot, "refund_deferred"))
	transactions, err := a.alpha.ListBalanceTransactions(t.Context(), m.customer, billing.BalanceTransactionListParams{Currency: "USD"})
	require.NoError(t, err)
	amounts := map[billing.BalanceTransactionType][]int64{}
	for _, entry := range transactions.Items {
		if entry.CreditGrantID != nil && *entry.CreditGrantID == lot {
			amounts[entry.Type] = append(amounts[entry.Type], entry.Amount)
		}
	}
	require.Equal(t, []int64{-25_000_000}, amounts[billing.BalanceTransactionRefundFailed])
	require.Equal(t, []int64{25_000_000}, amounts[billing.BalanceTransactionRefundReversed])
	require.Empty(t, amounts[billing.BalanceTransactionRevoke])
	require.Empty(t, amounts[billing.BalanceTransactionReinstate])
}

func mixedRefundRefusedAcrossLapse(t *testing.T) {
	m := newMixedSale(t, func(w *world) { w.clock.Advance(-366 * 24 * time.Hour) })
	a, p := m.a, m.p
	payment := m.buy(t, "mixed-refused-refund-across-lapse")
	lot := paymentLot(t, a.alpha, m.customer, payment)
	grant, err := a.alpha.GetCreditGrant(t.Context(), lot)
	require.NoError(t, err)
	require.NotNil(t, grant.ExpiresAt)
	gate := &wireGate{arrived: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(gate.unblock)
	p.mu.Lock()
	p.refuseRefund = true
	p.refundGate = gate
	p.mu.Unlock()
	done := make(chan struct{})
	go func() {
		_, _ = a.alpha.RefundPayment(t.Context(), "credit-pack-refused-across-lapse", payment, billing.RefundPaymentParams{Amount: 4_000_000, Reason: "Return part of the credit pack"})
		close(done)
	}()
	select {
	case <-gate.arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("refund did not reach the provider barrier")
	}
	balance(t, a.alpha, m.customer, 15_000_000, 0, 15_000_000)
	a.clock.Advance(grant.ExpiresAt.Add(time.Second).Sub(a.clock.Now()))
	fleet := startFleet(t, a.world)
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	balance(t, a.alpha, m.customer, 0, 0, 0)
	gate.unblock()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("refused refund did not finish")
	}
	var status string
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT status FROM "+pgx.Identifier{a.schema, "payments"}.Sanitize()+" WHERE merchant_id = $1 AND refunded_payment_id = $2",
		a.alpha.MerchantID().UUID(), payment.UUID()).Scan(&status))
	require.Equal(t, "failed", status)
	balance(t, a.alpha, m.customer, 0, 0, 0)
	grant, err = a.alpha.GetCreditGrant(t.Context(), lot)
	require.NoError(t, err)
	require.Zero(t, grant.RemainingAmount)
	require.EqualValues(t, 25_000_000, grant.ExpiredAmount)
	require.Zero(t, grant.RefundedAmount)
	require.Equal(t, billing.CreditGrantExpired, grant.State)
	var expired, restored int
	var restoredAmount int64
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FILTER (WHERE lt.transfer_type = 'credit_expire'), count(*) FILTER (WHERE lt.transfer_type = 'credit_refund_restore' AND ca.account_type = 'units_expired'), COALESCE(sum(lt.amount) FILTER (WHERE lt.transfer_type = 'credit_refund_restore' AND ca.account_type = 'units_expired'), 0) FROM "+
		pgx.Identifier{a.schema, "ledger_transfers"}.Sanitize()+" lt JOIN "+pgx.Identifier{a.schema, "ledger_accounts"}.Sanitize()+" ca ON ca.id = lt.credit_account_id AND ca.merchant_id = lt.merchant_id WHERE lt.merchant_id = $1 AND lt.credit_grant_id = $2 AND lt.book = 'units'",
		a.alpha.MerchantID().UUID(), lot.UUID()).Scan(&expired, &restored, &restoredAmount))
	require.Equal(t, 1, expired)
	require.Equal(t, 1, restored)
	require.EqualValues(t, 10_000_000, restoredAmount)
	deferred, released := lotMoney(t, a.world, lot)
	require.Equal(t, deferred, released)
	var breakage int64
	for _, amount := range lotLegs(t, a.world, lot, "credit_breakage") {
		breakage += amount
	}
	require.EqualValues(t, 10_000_000, breakage)
	require.Empty(t, lotLegs(t, a.world, lot, "refund_deferred"))
}

func mixedArrearsRefusedRefund(t *testing.T) {
	m := newMixedSale(t, func(w *world) { w.clock.Advance(-366 * 24 * time.Hour) })
	a, p := m.a, m.p
	_, err := a.alpha.UpdateCustomer(t.Context(), m.customer, billing.UpdateCustomerParams{CreditLimits: []billing.CreditLimit{{Currency: "USD", Amount: 5000}}})
	require.NoError(t, err)
	payment := m.buy(t, "mixed-arrears-refused")
	lot := paymentLot(t, a.alpha, m.customer, payment)
	grant, err := a.alpha.GetCreditGrant(t.Context(), lot)
	require.NoError(t, err)
	require.NotNil(t, grant.ExpiresAt)
	gate := &wireGate{arrived: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(gate.unblock)
	p.mu.Lock()
	p.refuseRefund = true
	p.refundGate = gate
	p.mu.Unlock()
	done := make(chan struct{})
	go func() {
		_, _ = a.alpha.RefundPayment(t.Context(), "arrears-pack-refused", payment, billing.RefundPaymentParams{Amount: 10_000_000, Reason: "Return the credit pack"})
		close(done)
	}()
	select {
	case <-gate.arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("refund did not reach the provider barrier")
	}
	balance(t, a.alpha, m.customer, 0, 0, 0)
	fleet := quietFleet(t, a.world)
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	var watches int
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+booksTable(a.world, "balance_watches")+" WHERE merchant_id=$1 AND customer_id=$2",
		a.alpha.MerchantID().UUID(), m.customer.UUID()).Scan(&watches))
	require.Zero(t, watches)
	gate.unblock()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("refused refund did not finish")
	}
	var status string
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT status FROM "+booksTable(a.world, "payments")+" WHERE merchant_id=$1 AND refunded_payment_id=$2",
		a.alpha.MerchantID().UUID(), payment.UUID()).Scan(&status))
	require.Equal(t, "failed", status)
	balance(t, a.alpha, m.customer, 25_000_000, 0, 25_000_000)
	a.clock.Advance(grant.ExpiresAt.Add(time.Second).Sub(a.clock.Now()))
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	grant, err = a.alpha.GetCreditGrant(t.Context(), lot)
	require.NoError(t, err)
	require.EqualValues(t, 25_000_000, grant.ExpiredAmount)
	require.Zero(t, grant.RemainingAmount)
	balance(t, a.alpha, m.customer, 0, 0, 0)
}

func mixedRefundExcessAcrossLapse(t *testing.T) {
	m := newMixedSale(t, func(w *world) { w.clock.Advance(-366 * 24 * time.Hour) })
	a, p := m.a, m.p
	pack, err := a.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: "small-pack", DisplayName: "Small pack", Ownership: catalog.OwnershipConsumable,
		CreditGrant: &catalog.CreditGrantSpec{Currency: "USD", Amount: ptr(int64(7)), ExpiresAfterDays: ptr(365)}})
	require.NoError(t, err)
	price, err := a.alpha.CreatePrice(t.Context(), billing.CreatePriceParams{ProductID: pack.ID, Key: "small-pack", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 10_000_000}})
	require.NoError(t, err)
	m.lines = []billing.InvoiceLineParams{{PriceID: price.ID}, m.lines[1]}
	payment := m.buy(t, "mixed-excess-across-lapse")
	lot := paymentLot(t, a.alpha, m.customer, payment)
	grant, err := a.alpha.GetCreditGrant(t.Context(), lot)
	require.NoError(t, err)
	require.NotNil(t, grant.ExpiresAt)
	p.mu.Lock()
	p.lostRefundResponse = true
	p.mu.Unlock()
	_, _ = a.alpha.RefundPayment(t.Context(), "excess-first", payment, billing.RefundPaymentParams{Amount: 4_000_000, Reason: "Part back"})
	balance(t, a.alpha, m.customer, 5, 0, 5)
	// Keep the first refund unresolved while the second settles.
	p.core.Intercept(func(r *http.Request) bool { return r.Method == http.MethodGet && r.URL.Path == "/v1/refunds" },
		func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
			return answer(r, http.StatusServiceUnavailable, `{"error":{"type":"api_error","message":"refund evidence unavailable"}}`), nil
		})
	gate := &wireGate{arrived: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(gate.unblock)
	p.mu.Lock()
	p.lostRefundResponse = false
	p.refundGate = gate
	p.mu.Unlock()
	done := make(chan struct{})
	go func() {
		_, _ = a.alpha.RefundPayment(t.Context(), "excess-second", payment, billing.RefundPaymentParams{Amount: 6_000_000, Reason: "Rest back"})
		close(done)
	}()
	select {
	case <-gate.arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("refund did not reach the provider barrier")
	}
	balance(t, a.alpha, m.customer, 0, 0, 0)
	a.clock.Advance(grant.ExpiresAt.Add(time.Second).Sub(a.clock.Now()))
	fleet := quietFleet(t, a.world)
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	gate.unblock()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("refund did not finish")
	}
	read, err := a.alpha.GetPayment(t.Context(), payment)
	require.NoError(t, err)
	require.EqualValues(t, 6_000_000, read.AmountRefunded)
	p.core.ClearIntercepts()
	a.clock.Advance(20 * time.Minute)
	jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.provider_operation"))
	require.NoError(t, err)
	for _, job := range jobs.Jobs {
		if job.State != rivertype.JobStateCompleted && job.State != rivertype.JobStateRunning {
			_, err = fleet.JobRetry(t.Context(), job.ID)
			require.NoError(t, err)
		}
	}
	require.Eventually(t, func() bool {
		read, err := a.alpha.GetPayment(t.Context(), payment)
		return err == nil && read.AmountRefunded == 10_000_000
	}, 20*time.Second, 20*time.Millisecond)
	balance(t, a.alpha, m.customer, 0, 0, 0)
	var excess int
	var amount int64
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*), COALESCE(sum(lt.amount), 0) FROM "+booksTable(a.world, "ledger_transfers")+
		" lt JOIN "+booksTable(a.world, "ledger_accounts")+" da ON da.id=lt.debit_account_id AND da.merchant_id=lt.merchant_id JOIN "+booksTable(a.world, "ledger_accounts")+
		" ca ON ca.id=lt.credit_account_id AND ca.merchant_id=lt.merchant_id WHERE lt.merchant_id=$1 AND lt.credit_grant_id=$2 AND lt.book='units' AND lt.source='credit_excess' AND da.account_type='units_refunded' AND ca.account_type='units_expired'",
		a.alpha.MerchantID().UUID(), lot.UUID()).Scan(&excess, &amount))
	require.Equal(t, 1, excess)
	require.EqualValues(t, 1, amount)
	deferred, released := lotMoney(t, a.world, lot)
	require.Equal(t, deferred, released)
	// The retired unit breaks $1.428572; the refunds take that part from recognized revenue.
	require.ElementsMatch(t, []int64{5_714_285, 2_857_143}, lotLegs(t, a.world, lot, "refund_deferred"))
	require.ElementsMatch(t, []int64{285_715, 1_142_857}, lotLegs(t, a.world, lot, "refund_recognized"))
	require.Equal(t, []int64{1_428_572}, lotLegs(t, a.world, lot, "credit_breakage"))
	require.Contains(t, hostCLI(t, a.world, "ledger-audit", "--merchant", "id:"+a.alpha.MerchantID().String()), "Ledger integrity OK")
}

func mixedArrearsRefundExcess(t *testing.T) {
	m := newMixedSale(t, func(w *world) { w.clock.Advance(-366 * 24 * time.Hour) })
	a, p := m.a, m.p
	_, err := a.alpha.UpdateCustomer(t.Context(), m.customer, billing.UpdateCustomerParams{CreditLimits: []billing.CreditLimit{{Currency: "USD", Amount: 5000}}})
	require.NoError(t, err)
	pack, err := a.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: "small-pack", DisplayName: "Small pack", Ownership: catalog.OwnershipConsumable,
		CreditGrant: &catalog.CreditGrantSpec{Currency: "USD", Amount: ptr(int64(7)), ExpiresAfterDays: ptr(365)}})
	require.NoError(t, err)
	price, err := a.alpha.CreatePrice(t.Context(), billing.CreatePriceParams{ProductID: pack.ID, Key: "small-pack", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 10_000_000}})
	require.NoError(t, err)
	m.lines = []billing.InvoiceLineParams{{PriceID: price.ID}, m.lines[1]}
	payment := m.buy(t, "mixed-arrears-excess")
	lot := paymentLot(t, a.alpha, m.customer, payment)
	grant, err := a.alpha.GetCreditGrant(t.Context(), lot)
	require.NoError(t, err)
	require.NotNil(t, grant.ExpiresAt)
	p.mu.Lock()
	p.lostRefundResponse = true
	p.mu.Unlock()
	_, _ = a.alpha.RefundPayment(t.Context(), "arrears-excess-first", payment, billing.RefundPaymentParams{Amount: 4_000_000, Reason: "Part back"})
	balance(t, a.alpha, m.customer, 5, 0, 5)
	// Keep the first refund unresolved while the second settles.
	p.core.Intercept(func(r *http.Request) bool { return r.Method == http.MethodGet && r.URL.Path == "/v1/refunds" },
		func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
			return answer(r, http.StatusServiceUnavailable, `{"error":{"type":"api_error","message":"refund evidence unavailable"}}`), nil
		})
	gate := &wireGate{arrived: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(gate.unblock)
	p.mu.Lock()
	p.lostRefundResponse = false
	p.refundGate = gate
	p.mu.Unlock()
	done := make(chan struct{})
	go func() {
		_, _ = a.alpha.RefundPayment(t.Context(), "arrears-excess-second", payment, billing.RefundPaymentParams{Amount: 6_000_000, Reason: "Rest back"})
		close(done)
	}()
	select {
	case <-gate.arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("refund did not reach the provider barrier")
	}
	balance(t, a.alpha, m.customer, 0, 0, 0)
	fleet := quietFleet(t, a.world)
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	var watches int
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+booksTable(a.world, "balance_watches")+" WHERE merchant_id=$1 AND customer_id=$2",
		a.alpha.MerchantID().UUID(), m.customer.UUID()).Scan(&watches))
	require.Zero(t, watches)
	gate.unblock()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("refund did not finish")
	}
	read, err := a.alpha.GetPayment(t.Context(), payment)
	require.NoError(t, err)
	require.EqualValues(t, 6_000_000, read.AmountRefunded)
	balance(t, a.alpha, m.customer, 1, 0, 1)
	a.clock.Advance(grant.ExpiresAt.Add(time.Second).Sub(a.clock.Now()))
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	grant, err = a.alpha.GetCreditGrant(t.Context(), lot)
	require.NoError(t, err)
	require.EqualValues(t, 1, grant.ExpiredAmount)
	require.Zero(t, grant.RemainingAmount)
	balance(t, a.alpha, m.customer, 0, 0, 0)
}

func mixedReversals(t *testing.T) {
	m := newMixedSale(t)
	a := m.a

	t.Run("full-refund", func(t *testing.T) {
		payment := m.buy(t, "mixed-full-refund")
		balance(t, a.alpha, m.customer, 25_000_000, 0, 25_000_000)
		refund, err := a.alpha.RefundPayment(t.Context(), "mixed-full-refund", payment, billing.RefundPaymentParams{Full: true, Reason: "Refund the invoice"})
		require.NoError(t, err)
		require.Equal(t, billing.PaymentSucceeded, refund.Status)
		require.EqualValues(t, -100_000_000, refund.Amount)
		balance(t, a.alpha, m.customer, 0, 0, 0)
		charge, err := a.alpha.GetPayment(t.Context(), payment)
		require.NoError(t, err)
		require.Equal(t, billing.PaymentRefunded, charge.Status)
		require.EqualValues(t, 100_000_000, charge.AmountRefunded)
		// The line's $10 leaves deferral; the toolkit's $90 is not the lot's.
		lot := paymentLot(t, a.alpha, m.customer, payment)
		require.Equal(t, []int64{10_000_000}, lotLegs(t, a.world, lot, "cash_applied"))
		require.Equal(t, []int64{10_000_000}, lotLegs(t, a.world, lot, "refund_deferred"))
		deferred, released := lotMoney(t, a.world, lot)
		require.Equal(t, deferred, released)
	})

	t.Run("credit-line-first-then-the-rest", func(t *testing.T) {
		payment := m.buy(t, "mixed-split-refund")
		balance(t, a.alpha, m.customer, 25_000_000, 0, 25_000_000)
		first, err := a.alpha.RefundPayment(t.Context(), "mixed-half", payment, billing.RefundPaymentParams{Amount: 50_000_000, Reason: "Half back"})
		require.NoError(t, err)
		require.EqualValues(t, -50_000_000, first.Amount)
		balance(t, a.alpha, m.customer, 0, 0, 0)
		rest, err := a.alpha.RefundPayment(t.Context(), "mixed-rest", payment, billing.RefundPaymentParams{Full: true, Reason: "The rest"})
		require.NoError(t, err)
		require.EqualValues(t, -50_000_000, rest.Amount, "the rest is the toolkit's and needs no credit")
		balance(t, a.alpha, m.customer, 0, 0, 0)
		charge, err := a.alpha.GetPayment(t.Context(), payment)
		require.NoError(t, err)
		require.EqualValues(t, 100_000_000, charge.AmountRefunded)
	})

	t.Run("chargeback-then-won-dispute", func(t *testing.T) {
		payment := m.buy(t, "mixed-chargeback")
		balance(t, a.alpha, m.customer, 25_000_000, 0, 25_000_000)
		charge, intent := m.charge(t, payment)
		dispute := stripemock.Object{"id": "dp_mixed", "object": "dispute", "amount": 10_000, "currency": "usd", "charge": charge, "payment_intent": intent, "status": "needs_response", "reason": "fraudulent"}
		m.notice(t, "evt_mixed_dispute", "charge.dispute.created", dispute)
		read, err := a.alpha.GetPayment(t.Context(), payment)
		require.NoError(t, err)
		require.Len(t, read.Refunds, 1, "the chargeback is recorded")
		require.Equal(t, billing.PaymentChargeback, read.Refunds[0].Kind)
		require.EqualValues(t, -100_000_000, read.Refunds[0].Amount)
		balance(t, a.alpha, m.customer, 0, 0, 0)

		dispute["status"] = "won"
		m.notice(t, "evt_mixed_dispute_won", "charge.dispute.closed", dispute)
		read, err = a.alpha.GetPayment(t.Context(), payment)
		require.NoError(t, err)
		require.Len(t, read.Refunds, 2, "the won dispute is recorded")
		// The recovered $100 restores what the chargeback took from the lot.
		balance(t, a.alpha, m.customer, 25_000_000, 0, 25_000_000)
		lot := paymentLot(t, a.alpha, m.customer, payment)
		require.Equal(t, []int64{10_000_000}, lotLegs(t, a.world, lot, "chargeback_deferred"))
		require.Equal(t, []int64{10_000_000}, lotLegs(t, a.world, lot, "dispute_won"), "its money returns to deferral")
		deferred, released := lotMoney(t, a.world, lot)
		require.EqualValues(t, 10_000_000, deferred-released)
	})
}

// A $10 chargeback takes the credit line; a $90 refund then finds none to take
// and refunds the toolkit. Its share was decided when it settled: the credit
// the won dispute restores stays with the customer.
func mixedDisputeAroundRefund(t *testing.T) {
	m := newMixedSale(t)
	a := m.a
	payment := m.buy(t, "mixed-dispute-around-refund")
	balance(t, a.alpha, m.customer, 25_000_000, 0, 25_000_000)
	charge, intent := m.charge(t, payment)
	dispute := stripemock.Object{"id": "dp_credit_line", "object": "dispute", "amount": 1000, "currency": "usd", "charge": charge, "payment_intent": intent, "status": "needs_response", "reason": "fraudulent"}
	m.notice(t, "evt_credit_line_dispute", "charge.dispute.created", dispute)
	balance(t, a.alpha, m.customer, 0, 0, 0)

	refund, err := a.alpha.RefundPayment(t.Context(), "toolkit-return", payment, billing.RefundPaymentParams{Amount: 90_000_000, Reason: "Return the toolkit"})
	require.NoError(t, err)
	require.Equal(t, billing.PaymentSucceeded, refund.Status)
	require.EqualValues(t, -90_000_000, refund.Amount)
	balance(t, a.alpha, m.customer, 0, 0, 0)

	dispute["status"] = "won"
	m.notice(t, "evt_credit_line_dispute_won", "charge.dispute.closed", dispute)
	read, err := a.alpha.GetPayment(t.Context(), payment)
	require.NoError(t, err)
	require.Len(t, read.Refunds, 3, "the chargeback, the refund and the won dispute are recorded")
	balance(t, a.alpha, m.customer, 25_000_000, 0, 25_000_000)
	var withdrawals int
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "ledger_transfers"}.Sanitize()+
		" WHERE merchant_id = $1 AND operation = 'purchased_credit_refund' AND source_id = $2", a.alpha.MerchantID().UUID(), refund.ID.UUID().String()).Scan(&withdrawals))
	require.Zero(t, withdrawals, "the refund took none of the restored credit")
	lot := paymentLot(t, a.alpha, m.customer, payment)
	require.Equal(t, []int64{10_000_000}, lotLegs(t, a.world, lot, "chargeback_deferred"))
	require.Equal(t, []int64{10_000_000}, lotLegs(t, a.world, lot, "dispute_won"))
	require.Empty(t, lotLegs(t, a.world, lot, "refund_deferred"))
	deferred, released := lotMoney(t, a.world, lot)
	require.EqualValues(t, 10_000_000, deferred-released, "the restored credit's money is deferred again")
}
