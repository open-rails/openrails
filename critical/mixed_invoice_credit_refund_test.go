//go:build integration

package critical_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

// An invoice buys a $10 pack of 25 credits beside a $90 toolkit. A reversal of
// its $100 payment reverses the credit line first, up to the line's $10; only
// that part touches the wallet grant.
func TestMixedInvoiceCreditRefunds(t *testing.T) {
	t.Run("OR-J22-S07/only-a-settled-credit-refund-draws-available-units", mixedPendingRefund)
	t.Run("OR-J22-S51/a-refused-refund-gives-its-credit-back", mixedRefusedRefund)
	t.Run("OR-J22-S52/a-refund-refused-after-its-grant-lapsed-expires-what-it-gives-back", mixedRefundRefusedAcrossLapse)
	t.Run("OR-J22-S55/a-refused-whole-pack-refund-of-an-arrears-customer-still-expires-at-its-lapse", mixedArrearsRefusedRefund)
	t.Run("OR-J22-S56/a-refund-settling-for-less-than-it-withdrew-after-the-lapse-retires-the-difference", mixedRefundExcessAcrossLapse)
	t.Run("OR-J22-S57/units-a-settled-refund-gives-back-to-an-arrears-customers-grant-still-expire-at-its-lapse", mixedArrearsRefundExcess)
	t.Run("OR-J22-S08/refunds-and-chargebacks-reverse-the-credit-line-first", mixedReversals)
	t.Run("OR-J22-S09/won-dispute-credit-stays-when-a-refund-found-none", mixedDisputeAroundRefund)
}

type mixedSale struct {
	a        *authorityWorld
	p        *providerLedger
	customer billing.CustomerID
	lines    []billing.LineParams
}

func newMixedSale(t *testing.T, configure ...func(*world)) *mixedSale {
	t.Helper()
	a, p := newPaymentWorld(t, configure...)
	armDestructive(t, a, true)
	pack, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "credit-pack", DisplayName: "Credit pack", Ownership: catalog.OwnershipConsumable,
		CreditGrant: &catalog.CreditGrantSpec{Currency: walletUnit, Amount: ptr(decCredits(25_000_000)), ExpiresAfterDays: ptr(365)}})
	require.NoError(t, err)
	packPrice, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: pack.ID, Key: "pack", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000)}})
	require.NoError(t, err)
	toolkit, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "toolkit", DisplayName: "Toolkit", Ownership: catalog.OwnershipConsumable, Entitlements: []string{"toolkit:owned"}})
	require.NoError(t, err)
	toolkitPrice, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: toolkit.ID, Key: "toolkit", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(90_000_000)}})
	require.NoError(t, err)
	return &mixedSale{a: a, p: p, customer: billing.CustomerID(uuid.MustParse(a.alice.ID)), lines: []billing.LineParams{{PriceID: packPrice.ID}, {PriceID: toolkitPrice.ID}}}
}

func (m *mixedSale) buy(t *testing.T, key string) billing.PaymentID {
	t.Helper()
	input := billing.CreateMyCheckoutSessionParams{Lines: m.lines, ExpectedTotal: ptr(decUSD(100_000_000)), Reusable: ptr(true),
		Payment: &billing.PaymentParams{Token: m.p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
	status, raw := m.a.request(t, http.MethodPost, "/v1/me/checkout-sessions", m.a.aliceToken, input, map[string]string{"Idempotency-Key": key})
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoice(t, m.a, raw)
	require.Equal(t, billing.InvoicePaid, invoice.Status)
	require.NotNil(t, invoice.Payment.PaymentID)
	return *invoice.Payment.PaymentID
}

// charge names the provider charge and payment intent of payment.
func (m *mixedSale) charge(t *testing.T, payment billing.PaymentID) (string, string) {
	t.Helper()
	paid, err := m.a.alpha.Payments().Get(t.Context(), payment)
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
	m := newMixedSale(t)
	a, p := m.a, m.p
	payment := m.buy(t, "mixed-pending-refund")
	walletBalance(t, a.alpha, m.customer, 25_000_000, 0, 25_000_000)
	// Credit without expiry, given at a paid grant's priority, is drawn
	// after the purchased grant.
	gift, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: m.customer, Currency: walletUnit, Amount: decCredits(5_000_000), Source: "critical", SourceID: "goodwill",
		Priority: ptr(2)}})
	require.NoError(t, err)
	walletBalance(t, a.alpha, m.customer, 30_000_000, 0, 30_000_000)

	p.mu.Lock()
	p.lostRefundResponse = true
	p.mu.Unlock()
	params := billing.RefundPaymentParams{Amount: decUSD(10_000_000), Reason: "Return the credit pack"}
	_, _ = a.alpha.Payments().Refund(t.Context(), payment, params, openrails.WithIdempotencyKey("credit-pack-return"))
	refunded := 0
	for _, effect := range p.effects(t) {
		if effect.Kind == "refund" {
			refunded++
			require.EqualValues(t, 1000, effect.Amount)
		}
	}
	require.Equal(t, 1, refunded, "the provider returned the $10")
	read, err := a.alpha.Payments().Get(t.Context(), payment)
	require.NoError(t, err)
	require.Equal(t, decUSD(0), read.AmountRefunded, "the lost response leaves the refund pending")
	// Until settlement the purchased credits are available and their value
	// remains deferred.
	walletBalance(t, a.alpha, m.customer, 30_000_000, 0, 30_000_000)
	grantID := paymentGrant(t, a.alpha, m.customer, payment)
	grant := grantMatchesTransactions(t, a.world, grantID)
	require.Equal(t, billing.CreditGrantActive, grant.Status)
	require.Equal(t, decCredits(0), grant.RefundedAmount)
	require.EqualValues(t, 10_000_000, held(t, a.alpha, "deferred_revenue_credit", "USD", window(a.world)))

	compute, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "compute", DisplayName: "Compute"})
	require.NoError(t, err)
	_, err = setMeterAndPrice(t.Context(), a.alpha, "compute", billing.SetMeterParams{
		EventType: "compute", ValueProperty: "units", Aggregation: catalog.AggregationSum,
	}, billing.CreatePriceParams{Kind: catalog.PriceMetered, ProductID: compute.ID, Metered: &catalog.MeteredPrice{MeteredTerms: catalog.MeteredTerms{Pricing: catalog.RatePrice{Model: catalog.ModelDynamic}}}, Currency: walletUnit},
	)
	require.NoError(t, err)
	out := syncUsage(t, a.alpha, billing.SyncUsageParams{SessionID: newStream(), Views: []billing.ViewParams{walletView(m.customer)}})
	require.Equal(t, decCredits(30_000_000), lineOf(t, viewOf(t, out, m.customer), catalog.BalanceAllowance).Remaining)
	spend(t, a.alpha, m.customer, "unrefunded", 5_000_000)
	// The usage is pending; a top-up does not post it.
	a.clock.Advance(time.Second)
	_, err = a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: m.customer, Currency: walletUnit, Amount: decCredits(1_000_000), Source: "critical", SourceID: "top-up",
		Priority: ptr(2)}})
	require.NoError(t, err)
	walletBalance(t, a.alpha, m.customer, 26_000_000, 5_000_000, 31_000_000)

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
	eventually(t, func() bool {
		read, err := a.alpha.Payments().Get(t.Context(), payment)
		return err == nil && read.AmountRefunded == decUSD(10_000_000)
	}, 20*time.Second, 20*time.Millisecond)
	// Settlement posts the usage first, which draws the pack, then withdraws
	// the 20 the pack holds. The gift and the later top-up remain.
	walletBalance(t, a.alpha, m.customer, 6_000_000, 0, 6_000_000)
	grant = grantMatchesTransactions(t, a.world, grantID)
	require.Equal(t, billing.CreditGrantSpent, grant.Status)
	require.Equal(t, decCredits(20_000_000), grant.RefundedAmount)
	transactions, err := invoke[*billing.ListPage[billing.CreditTransaction]](t.Context(), a.alpha, "ListCreditTransactions", m.customer, billing.CreditTransactionListParams{Currency: walletUnit})
	require.NoError(t, err)
	refundedUnits := int64(0)
	for _, entry := range transactions.Items {
		if entry.Type == billing.CreditTransactionRefund {
			refundedUnits -= parseCredits(t, entry.Amount)
		}
	}
	require.EqualValues(t, 20_000_000, refundedUnits)
	require.Equal(t, []int64{-20_000_000}, grantTransactions(t, a.world, grantID, "refund"), "the pack's 20 left; the 5 spent stay spent")
	require.Empty(t, grantTransactions(t, a.world, gift[0].ID, "refund"), "the gift keeps its credit")
	require.Equal(t, map[billing.CreditTransactionType]int64{billing.CreditTransactionDeposit: 31_000_000, billing.CreditTransactionSpend: -5_000_000,
		billing.CreditTransactionRefund: -20_000_000}, balanceMoves(t, a.alpha, m.customer, walletUnit))
	require.Equal(t, map[string]int64{"one_time_revenue": 90_000_000, "usage_revenue": 2_000_000, "refunds": -2_000_000}, revenueIn(t, a.alpha, window(a.world), "USD"),
		"five credits spent at the pack's rate, then refunded with the rest")
	require.Zero(t, held(t, a.alpha, "deferred_revenue_credit", "USD", window(a.world)))
}

func mixedRefusedRefund(t *testing.T) {
	m := newMixedSale(t)
	a, p := m.a, m.p
	payment := m.buy(t, "mixed-refused-refund")
	walletBalance(t, a.alpha, m.customer, 25_000_000, 0, 25_000_000)
	p.mu.Lock()
	p.refuseRefund = true
	p.mu.Unlock()
	_, _ = a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Amount: decUSD(10_000_000), Reason: "Return the credit pack"}, openrails.WithIdempotencyKey("credit-pack-refused"))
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
	read, err := a.alpha.Payments().Get(t.Context(), payment)
	require.NoError(t, err)
	require.Equal(t, decUSD(0), read.AmountRefunded)
	// The pending refund never moved units or deferred cash.
	walletBalance(t, a.alpha, m.customer, 25_000_000, 0, 25_000_000)
	grantID := paymentGrant(t, a.alpha, m.customer, payment)
	grant := grantMatchesTransactions(t, a.world, grantID)
	require.Equal(t, decCredits(25_000_000), grant.RemainingAmount)
	require.Equal(t, decCredits(0), grant.RefundedAmount)
	require.Empty(t, grantTransactions(t, a.world, grantID, "refund"))
	require.Empty(t, balanceFacts(t, a.world, m.customer, "balance.depleted"))
	require.Equal(t, map[string]int64{"one_time_revenue": 90_000_000}, revenueIn(t, a.alpha, window(a.world), "USD"))
	require.EqualValues(t, 10_000_000, held(t, a.alpha, "deferred_revenue_credit", "USD", window(a.world)), "a refused refund moved nothing")

	meterForCapture(t, a.world)
	a.clock.Advance(time.Second)
	spend(t, a.alpha, m.customer, "refused-refund-later-spend", 25_000_000)
	require.Len(t, balanceFacts(t, a.world, m.customer, "balance.depleted"), 1)
}

func mixedRefundRefusedAcrossLapse(t *testing.T) {
	m := newMixedSale(t)
	a, p := m.a, m.p
	payment := m.buy(t, "mixed-refused-refund-across-lapse")
	grantID := paymentGrant(t, a.alpha, m.customer, payment)
	grant, err := invoke[*billing.CreditGrant](t.Context(), a.alpha, "GetCreditGrant", grantID)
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
		_, _ = a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Amount: decUSD(4_000_000), Reason: "Return part of the credit pack"}, openrails.WithIdempotencyKey("credit-pack-refused-across-lapse"))
		close(done)
	}()
	select {
	case <-gate.arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("refund did not reach the provider barrier")
	}
	walletBalance(t, a.alpha, m.customer, 25_000_000, 0, 25_000_000)
	a.clock.advanceTo(grant.ExpiresAt.Add(time.Second))
	fleet := startFleet(t, a.world)
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	walletBalance(t, a.alpha, m.customer, 0, 0, 0)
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
	walletBalance(t, a.alpha, m.customer, 0, 0, 0)
	grant, err = invoke[*billing.CreditGrant](t.Context(), a.alpha, "GetCreditGrant", grantID)
	require.NoError(t, err)
	require.Equal(t, decCredits(0), grant.RemainingAmount)
	require.Equal(t, decCredits(25_000_000), grant.ExpiredAmount)
	require.Equal(t, decCredits(0), grant.RefundedAmount)
	require.Equal(t, billing.CreditGrantExpired, grant.Status)
	require.Equal(t, []int64{-25_000_000}, grantTransactions(t, a.world, grantID, "expire"))
	require.Empty(t, grantTransactions(t, a.world, grantID, "refund"))
	require.Equal(t, map[string]int64{"breakage_revenue": 10_000_000}, revenueIn(t, a.alpha, instants(*grant.ExpiresAt, a.clock.Now().Add(time.Hour)), "USD"),
		"from the lapse on, the lapsed pack; its sale was a year before")
	require.Zero(t, held(t, a.alpha, "deferred_revenue_credit", "USD", window(a.world)))
	require.Equal(t, map[billing.CreditTransactionType]int64{billing.CreditTransactionDeposit: 25_000_000, billing.CreditTransactionExpire: -25_000_000},
		balanceMoves(t, a.alpha, m.customer, walletUnit))
}

func mixedArrearsRefusedRefund(t *testing.T) {
	m := newMixedSale(t)
	a, p := m.a, m.p
	_, err := a.alpha.Customers().Update(t.Context(), m.customer, billing.UpdateCustomerParams{Reason: "credit line", CreditLimits: []billing.CreditLimit{{Currency: "USD", Amount: decUSD(5000)}}})
	require.NoError(t, err)
	payment := m.buy(t, "mixed-arrears-refused")
	grantID := paymentGrant(t, a.alpha, m.customer, payment)
	grant, err := invoke[*billing.CreditGrant](t.Context(), a.alpha, "GetCreditGrant", grantID)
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
		_, _ = a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Amount: decUSD(10_000_000), Reason: "Return the credit pack"}, openrails.WithIdempotencyKey("arrears-pack-refused"))
		close(done)
	}()
	select {
	case <-gate.arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("refund did not reach the provider barrier")
	}
	walletBalance(t, a.alpha, m.customer, 25_000_000, 0, 25_000_000)
	fleet := quietFleet(t, a.world)
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	stillReserved, err := invoke[*billing.CreditGrant](t.Context(), a.alpha, "GetCreditGrant", grantID)
	require.NoError(t, err)
	require.Equal(t, decCredits(25_000_000), stillReserved.RemainingAmount)
	require.Equal(t, decCredits(0), stillReserved.ExpiredAmount)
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
	walletBalance(t, a.alpha, m.customer, 25_000_000, 0, 25_000_000)
	a.clock.advanceTo(grant.ExpiresAt.Add(time.Second))
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	grant, err = invoke[*billing.CreditGrant](t.Context(), a.alpha, "GetCreditGrant", grantID)
	require.NoError(t, err)
	require.Equal(t, decCredits(25_000_000), grant.ExpiredAmount)
	require.Equal(t, decCredits(0), grant.RemainingAmount)
	walletBalance(t, a.alpha, m.customer, 0, 0, 0)
	require.Equal(t, map[billing.CreditTransactionType]int64{billing.CreditTransactionDeposit: 25_000_000, billing.CreditTransactionExpire: -25_000_000},
		balanceMoves(t, a.alpha, m.customer, walletUnit))
}

func mixedRefundExcessAcrossLapse(t *testing.T) {
	m := newMixedSale(t)
	a, p := m.a, m.p
	pack, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "small-pack", DisplayName: "Small pack", Ownership: catalog.OwnershipConsumable,
		CreditGrant: &catalog.CreditGrantSpec{Currency: walletUnit, Amount: ptr(decCredits(7)), ExpiresAfterDays: ptr(365)}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: pack.ID, Key: "small-pack", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000)}})
	require.NoError(t, err)
	m.lines = []billing.LineParams{{PriceID: price.ID}, m.lines[1]}
	payment := m.buy(t, "mixed-excess-across-lapse")
	grantID := paymentGrant(t, a.alpha, m.customer, payment)
	grant, err := invoke[*billing.CreditGrant](t.Context(), a.alpha, "GetCreditGrant", grantID)
	require.NoError(t, err)
	require.NotNil(t, grant.ExpiresAt)
	p.mu.Lock()
	p.lostRefundResponse = true
	p.mu.Unlock()
	_, _ = a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Amount: decUSD(4_000_000), Reason: "Part back"}, openrails.WithIdempotencyKey("excess-first"))
	walletBalance(t, a.alpha, m.customer, 7, 0, 7)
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
		_, _ = a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Amount: decUSD(6_000_000), Reason: "Rest back"}, openrails.WithIdempotencyKey("excess-second"))
		close(done)
	}()
	select {
	case <-gate.arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("refund did not reach the provider barrier")
	}
	walletBalance(t, a.alpha, m.customer, 7, 0, 7)
	a.clock.advanceTo(grant.ExpiresAt.Add(time.Second))
	fleet := quietFleet(t, a.world)
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	gate.unblock()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("refund did not finish")
	}
	read, err := a.alpha.Payments().Get(t.Context(), payment)
	require.NoError(t, err)
	require.Equal(t, decUSD(6_000_000), read.AmountRefunded)
	p.core.ClearIntercepts()
	// A verify of the first refund may still be reading behind the intercept:
	// it ends, and schedules its next read, before the clock moves past it.
	// Submitted a year before that read, it waits the backoff's cap.
	settleOperations(t, fleet)
	a.clock.Advance(intents.DefaultBackoff.Cap + time.Minute)
	jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.provider_operation"))
	require.NoError(t, err)
	for _, job := range jobs.Jobs {
		if job.State != rivertype.JobStateCompleted && job.State != rivertype.JobStateRunning {
			_, err = fleet.JobRetry(t.Context(), job.ID)
			require.NoError(t, err)
		}
	}
	eventually(t, func() bool {
		read, err := a.alpha.Payments().Get(t.Context(), payment)
		return err == nil && read.AmountRefunded == decUSD(10_000_000)
	}, 20*time.Second, 20*time.Millisecond)
	walletBalance(t, a.alpha, m.customer, 0, 0, 0)
	expired := grantMatchesTransactions(t, a.world, grantID)
	require.Equal(t, decCredits(7), expired.ExpiredAmount)
	require.Equal(t, decCredits(0), expired.RefundedAmount)
	require.Equal(t, []int64{-7}, grantTransactions(t, a.world, grantID, "expire"))
	require.Empty(t, grantTransactions(t, a.world, grantID, "refund"), "nothing was left for the refunds to withdraw")
	booksAudited(t, a.world)
	require.Equal(t, map[string]int64{"breakage_revenue": 10_000_000, "refunds": -10_000_000}, revenueIn(t, a.alpha, instants(*grant.ExpiresAt, a.clock.Now().Add(time.Hour)), "USD"),
		"from the lapse on, the pack lapsed whole, then both refunds settled against it; its sale was a year before")
	require.Equal(t, map[billing.CreditTransactionType]int64{billing.CreditTransactionDeposit: 7, billing.CreditTransactionExpire: -7},
		balanceMoves(t, a.alpha, m.customer, walletUnit))
}

func mixedArrearsRefundExcess(t *testing.T) {
	m := newMixedSale(t)
	a, p := m.a, m.p
	_, err := a.alpha.Customers().Update(t.Context(), m.customer, billing.UpdateCustomerParams{Reason: "credit line", CreditLimits: []billing.CreditLimit{{Currency: "USD", Amount: decUSD(5000)}}})
	require.NoError(t, err)
	pack, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "small-pack", DisplayName: "Small pack", Ownership: catalog.OwnershipConsumable,
		CreditGrant: &catalog.CreditGrantSpec{Currency: walletUnit, Amount: ptr(decCredits(7)), ExpiresAfterDays: ptr(365)}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: pack.ID, Key: "small-pack", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000)}})
	require.NoError(t, err)
	m.lines = []billing.LineParams{{PriceID: price.ID}, m.lines[1]}
	payment := m.buy(t, "mixed-arrears-excess")
	grantID := paymentGrant(t, a.alpha, m.customer, payment)
	grant, err := invoke[*billing.CreditGrant](t.Context(), a.alpha, "GetCreditGrant", grantID)
	require.NoError(t, err)
	require.NotNil(t, grant.ExpiresAt)
	p.mu.Lock()
	p.lostRefundResponse = true
	p.mu.Unlock()
	_, _ = a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Amount: decUSD(4_000_000), Reason: "Part back"}, openrails.WithIdempotencyKey("arrears-excess-first"))
	walletBalance(t, a.alpha, m.customer, 7, 0, 7)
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
		_, _ = a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Amount: decUSD(6_000_000), Reason: "Rest back"}, openrails.WithIdempotencyKey("arrears-excess-second"))
		close(done)
	}()
	select {
	case <-gate.arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("refund did not reach the provider barrier")
	}
	walletBalance(t, a.alpha, m.customer, 7, 0, 7)
	fleet := quietFleet(t, a.world)
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	stillReserved, err := invoke[*billing.CreditGrant](t.Context(), a.alpha, "GetCreditGrant", grantID)
	require.NoError(t, err)
	require.Equal(t, decCredits(7), stillReserved.RemainingAmount)
	require.Equal(t, decCredits(0), stillReserved.ExpiredAmount)
	gate.unblock()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("refund did not finish")
	}
	read, err := a.alpha.Payments().Get(t.Context(), payment)
	require.NoError(t, err)
	require.Equal(t, decUSD(6_000_000), read.AmountRefunded)
	walletBalance(t, a.alpha, m.customer, 3, 0, 3)
	a.clock.advanceTo(grant.ExpiresAt.Add(time.Second))
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	grant, err = invoke[*billing.CreditGrant](t.Context(), a.alpha, "GetCreditGrant", grantID)
	require.NoError(t, err)
	require.Equal(t, decCredits(3), grant.ExpiredAmount)
	require.Equal(t, decCredits(0), grant.RemainingAmount)
	walletBalance(t, a.alpha, m.customer, 0, 0, 0)
	require.Equal(t, map[billing.CreditTransactionType]int64{billing.CreditTransactionDeposit: 7, billing.CreditTransactionRefund: -4, billing.CreditTransactionExpire: -3},
		balanceMoves(t, a.alpha, m.customer, walletUnit))
}

func mixedReversals(t *testing.T) {
	m := newMixedSale(t)
	a := m.a

	t.Run("full-refund", func(t *testing.T) {
		payment := m.buy(t, "mixed-full-refund")
		walletBalance(t, a.alpha, m.customer, 25_000_000, 0, 25_000_000)
		refund, err := a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Full: true, Reason: "Refund the invoice"}, openrails.WithIdempotencyKey("mixed-full-refund"))
		require.NoError(t, err)
		require.Equal(t, billing.PaymentSucceeded, refund.Status)
		require.Equal(t, decUSD(-100_000_000), refund.Amount)
		walletBalance(t, a.alpha, m.customer, 0, 0, 0)
		charge, err := a.alpha.Payments().Get(t.Context(), payment)
		require.NoError(t, err)
		require.Equal(t, billing.PaymentRefunded, charge.Status)
		require.Equal(t, decUSD(100_000_000), charge.AmountRefunded)
		// The line's $10 leaves deferral; the toolkit's $90 is not the grant's.
		grantID := paymentGrant(t, a.alpha, m.customer, payment)
		require.Equal(t, []int64{-25_000_000}, grantTransactions(t, a.world, grantID, "refund"))
		require.Equal(t, map[string]int64{"one_time_revenue": 90_000_000, "refunds": -90_000_000}, revenueIn(t, a.alpha, window(a.world), "USD"))
		require.Zero(t, held(t, a.alpha, "deferred_revenue_credit", "USD", window(a.world)))
	})

	t.Run("credit-line-first-then-the-rest", func(t *testing.T) {
		payment := m.buy(t, "mixed-split-refund")
		walletBalance(t, a.alpha, m.customer, 25_000_000, 0, 25_000_000)
		first, err := a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Amount: decUSD(50_000_000), Reason: "Half back"}, openrails.WithIdempotencyKey("mixed-half"))
		require.NoError(t, err)
		require.Equal(t, decUSD(-50_000_000), first.Amount)
		walletBalance(t, a.alpha, m.customer, 0, 0, 0)
		rest, err := a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Full: true, Reason: "The rest"}, openrails.WithIdempotencyKey("mixed-rest"))
		require.NoError(t, err)
		require.Equal(t, decUSD(-50_000_000), rest.Amount, "the rest is the toolkit's and needs no credit")
		walletBalance(t, a.alpha, m.customer, 0, 0, 0)
		charge, err := a.alpha.Payments().Get(t.Context(), payment)
		require.NoError(t, err)
		require.Equal(t, decUSD(100_000_000), charge.AmountRefunded)
		require.Equal(t, map[string]int64{"one_time_revenue": 180_000_000, "refunds": -180_000_000}, revenueIn(t, a.alpha, window(a.world), "USD"), "both sales so far")
		require.Zero(t, held(t, a.alpha, "deferred_revenue_credit", "USD", window(a.world)))
	})

	t.Run("chargeback-then-won-dispute", func(t *testing.T) {
		payment := m.buy(t, "mixed-chargeback")
		walletBalance(t, a.alpha, m.customer, 25_000_000, 0, 25_000_000)
		charge, intent := m.charge(t, payment)
		dispute := stripemock.Object{"id": "dp_mixed", "object": "dispute", "amount": 10_000, "currency": "usd", "charge": charge, "payment_intent": intent, "status": "needs_response", "reason": "fraudulent", "created": a.clock.Now().Unix()}
		m.notice(t, "evt_mixed_dispute", "charge.dispute.created", dispute)
		read, err := a.alpha.Payments().Get(t.Context(), payment)
		require.NoError(t, err)
		require.Len(t, read.Refunds, 1, "the chargeback is recorded")
		require.Equal(t, billing.PaymentChargeback, read.Refunds[0].Kind)
		require.Equal(t, decUSD(-100_000_000), read.Refunds[0].Amount)
		walletBalance(t, a.alpha, m.customer, 0, 0, 0)

		dispute["status"] = "won"
		m.notice(t, "evt_mixed_dispute_won", "charge.dispute.closed", dispute)
		read, err = a.alpha.Payments().Get(t.Context(), payment)
		require.NoError(t, err)
		require.Len(t, read.Refunds, 2, "the won dispute is recorded")
		// The recovery brings back the cash, with the original grant exhausted.
		walletBalance(t, a.alpha, m.customer, 0, 0, 0)
		grantID := paymentGrant(t, a.alpha, m.customer, payment)
		require.Equal(t, []int64{-25_000_000}, grantTransactions(t, a.world, grantID, "refund"), "the won dispute reissues no credit")
		require.Equal(t, map[string]int64{"one_time_revenue": 270_000_000, "refunds": -180_000_000}, revenueIn(t, a.alpha, window(a.world), "USD"),
			"the won chargeback's contra came back; the credit line's cash stays unapplied")
		require.Zero(t, held(t, a.alpha, "deferred_revenue_credit", "USD", window(a.world)))
	})
}

// A $10 chargeback takes the credit line and a $90 refund returns the
// toolkit's cash. The dispute win does not reissue the credits.
func mixedDisputeAroundRefund(t *testing.T) {
	m := newMixedSale(t)
	a := m.a
	payment := m.buy(t, "mixed-dispute-around-refund")
	walletBalance(t, a.alpha, m.customer, 25_000_000, 0, 25_000_000)
	charge, intent := m.charge(t, payment)
	a.clock.Advance(time.Second)
	dispute := stripemock.Object{"id": "dp_credit_line", "object": "dispute", "amount": 1000, "currency": "usd", "charge": charge, "payment_intent": intent, "status": "needs_response", "reason": "fraudulent", "created": a.clock.Now().Unix()}
	m.notice(t, "evt_credit_line_dispute", "charge.dispute.created", dispute)
	walletBalance(t, a.alpha, m.customer, 0, 0, 0)

	a.clock.Advance(time.Second)
	refund, err := a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Amount: decUSD(90_000_000), Reason: "Return the toolkit"}, openrails.WithIdempotencyKey("toolkit-return"))
	require.NoError(t, err)
	require.Equal(t, billing.PaymentSucceeded, refund.Status)
	require.Equal(t, decUSD(-90_000_000), refund.Amount)
	walletBalance(t, a.alpha, m.customer, 0, 0, 0)

	m.notice(t, "evt_credit_line_dispute_won", "charge.dispute.closed", stripeFixtureWin(t, a, dispute))
	read, err := a.alpha.Payments().Get(t.Context(), payment)
	require.NoError(t, err)
	require.Len(t, read.Refunds, 3, "the chargeback, the refund and the won dispute are recorded")
	walletBalance(t, a.alpha, m.customer, 0, 0, 0)
	var withdrawals int
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "credit_transactions"}.Sanitize()+
		" WHERE merchant_id = $1 AND type = 'refund' AND payment_id = $2", a.alpha.MerchantID().UUID(), refund.ID.UUID()).Scan(&withdrawals))
	require.Zero(t, withdrawals, "the refund took none of the credit")
	grantID := paymentGrant(t, a.alpha, m.customer, payment)
	require.Equal(t, []int64{-25_000_000}, grantTransactions(t, a.world, grantID, "refund"), "the chargeback withdrew the pack; the won dispute reissued none")
	require.Equal(t, map[string]int64{"one_time_revenue": 90_000_000, "refunds": -90_000_000}, revenueIn(t, a.alpha, window(a.world), "USD"))
	require.Zero(t, held(t, a.alpha, "deferred_revenue_credit", "USD", window(a.world)))
	require.Equal(t, map[billing.CreditTransactionType]int64{billing.CreditTransactionDeposit: 25_000_000, billing.CreditTransactionRefund: -25_000_000},
		balanceMoves(t, a.alpha, m.customer, walletUnit))
}
