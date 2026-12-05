//go:build integration

package critical_test

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/nmimock"
)

// A customer's wallet holds what it was given or bought, spent in priority
// order and stamped with its balance after every movement; its receivable is
// what its usage invoices leave due, never below zero, what a payment brings
// beyond it landing in the wallet. Amounts are micros of USD unless named.
func TestWallets(t *testing.T) {
	t.Run("OR-J22-S303/free-grants-are-spent-before-paid-ones-whatever-their-expiry", freeBeforePaid)
	t.Run("OR-J22-S304/each-transaction-ends-at-the-wallets-balance-through-concurrent-writes", endingBalanceUnderConcurrency)
	t.Run("OR-J40-S69/a-settlement-past-what-is-due-leaves-nothing-owed-and-never-less", settlementPastDue)
	t.Run("OR-J40-S70/an-overpayment-is-refunded-through-the-payments-rail-and-nothing-is-granted", overpaymentIsRefunded)
	t.Run("OR-J40-S72/a-remittances-overpayment-is-recorded-for-staff-to-refund-and-nothing-is-granted", remittanceOverpaidForStaff)
	t.Run("OR-J40-S73/two-partial-chargebacks-won-in-turn-each-refund-what-was-paid-twice", partialWinsRefundEach)
	t.Run("OR-J40-S74/a-won-dispute-of-a-voided-reopened-debt-refunds-nothing-and-is-the-merchants-recovery", voidThenWinKept)
	t.Run("OR-J40-S75/a-staff-refund-cannot-claim-the-overpayment-reason", staffOverpaymentReasonRefused)
	t.Run("OR-J40-S76/a-usage-line-grown-into-the-next-month-is-revenue-in-each-month-and-a-closed-month-keeps", lineGrowthByMonth)
	t.Run("OR-J40-S77/credit-paid-usage-beside-a-voided-reopened-debt-won-refunds-nothing", creditsBesideVoidedWin)
	t.Run("OR-J40-S78/of-two-payments-chargebacks-won-only-the-one-paid-twice-is-refunded-once", twoPaymentsOneRefund)
	t.Run("OR-J40-S79/a-win-while-the-reopened-debts-collection-is-in-flight-refunds-when-it-settles", winWhileCollecting)
	t.Run("OR-J40-S80/credit-granted-after-a-chargeback-never-pays-its-reopened-debt", creditNeverPaysReopened)
	t.Run("OR-J40-S81/two-remittances-on-a-won-reopened-debt-each-raise-their-own-refund-item", twoRemittancesTwoItems)
	t.Run("OR-J40-S82/a-payment-support-refunded-is-not-refunded-again-when-the-dispute-is-won", refundedNotRefundedAgain)
	t.Run("OR-J40-S83/a-partial-win-takes-off-only-what-it-covered-and-a-later-win-the-rest", partialWinLeavesRest)
	t.Run("OR-J40-S84/a-win-awaiting-a-collection-across-a-month-end-leaves-the-closed-month-unchanged", winAcrossMonthEnd)
	t.Run("OR-J40-S85/a-collection-declined-after-a-win-voids-the-reopened-debt", declineAfterWin)
	t.Run("OR-J40-S86/a-win-whose-reopened-debts-payment-was-charged-back-too-is-held-for-staff-not-revenue", serialChargebackHeld)
	t.Run("OR-J40-S87/a-win-holds-only-what-the-reopened-debts-payment-lost-to-its-chargeback-not-what-support-refunded", serialChargebackHoldsItsOwn)
	t.Run("OR-J40-S88/a-win-on-a-partly-paid-reopened-debt-takes-off-what-is-due-first-and-refunds-only-beyond-it", partlyPaidWinRefundsNothing)
	t.Run("OR-J40-S71/credits-bought-below-face-earn-and-refund-what-was-paid-pro-rata", creditsBelowFace)
	t.Run("OR-J25-S304/the-amount-due-alert-is-told-once-per-crossing-and-re-arms", amountDueAlert)
	t.Run("OR-J48-S21/a-live-gate-hold-keeps-its-units-from-an-invoice-paid-from-the-wallet", heldUnitsPayNoInvoice)
	t.Run("OR-J25-S305/a-merchants-default-credit-line-lets-a-running-charge-start", runningChargeOnDefaultLine)
	t.Run("OR-J25-S306/a-customer-whose-usage-cannot-be-collected-starts-no-running-charge-on-credit", runningChargeUncollectible)
}

// A paid pack expiring in five days, a staff grant expiring in three hundred
// and one with priority 0 and no expiry: the 0 is drawn first, then the free
// grant, then the pack, whatever their expiry.
func freeBeforePaid(t *testing.T) {
	s := newCreditShop(t)
	a, w := s.a, s.a.world
	_, pack := s.buy(t, s.pack(t, "s303-pack", 10_000_000, 10_000_000, 5), 10_000_000, "s303-pack")
	gift, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{{CustomerID: s.customer, Currency: walletUnit, Amount: decCredits(5_000_000),
		Source: "critical", SourceID: "s303-gift", ExpiresAt: ptr(a.clock.Now().Add(300 * 24 * time.Hour))}})
	require.NoError(t, err)
	first, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{{CustomerID: s.customer, Currency: walletUnit, Amount: decCredits(1_000_000),
		Source: "critical", SourceID: "s303-first", Priority: ptr(0)}})
	require.NoError(t, err)
	read := func(id billing.WalletGrantID) *billing.WalletGrant {
		g, err := invoke[*billing.WalletGrant](t.Context(), a.alpha, "GetWalletGrant", id)
		require.NoError(t, err)
		return g
	}
	require.Equal(t, [3]int{2, 1, 0}, [3]int{read(pack).Priority, read(gift[0].ID).Priority, read(first[0].ID).Priority}, "paid 2, free 1, as set 0")

	s.spend(t, 3_000_000, "s303-spend")
	require.Equal(t, []int64{-1_000_000}, grantTransactions(t, w, first[0].ID, "spend"), "priority 0 first")
	require.Equal(t, []int64{-2_000_000}, grantTransactions(t, w, gift[0].ID, "spend"), "then the free grant, though it lapses last")
	require.Empty(t, grantTransactions(t, w, pack, "spend"), "the paid pack waits, though it lapses first")
	s.spend(t, 4_000_000, "s303-more")
	require.Equal(t, []int64{-2_000_000, -3_000_000}, grantTransactions(t, w, gift[0].ID, "spend"))
	require.Equal(t, []int64{-1_000_000}, grantTransactions(t, w, pack, "spend"), "the paid pack only once nothing free is left")
	require.EqualValues(t, 9_000_000, balanceAgrees(t, w, s.customer, walletUnit))
	booksAudited(t, w)
}

// Twelve grants and twelve spends race on one wallet: every transaction ends
// at the running balance in the order they were stored, the last at the
// wallet's.
func endingBalanceUnderConcurrency(t *testing.T) {
	w := newWorld(t)
	customer := billing.CustomerID(uuid.New())
	mid := w.alpha.MerchantID().UUID()
	_, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(1_000_000), Source: "critical", SourceID: "s304-seed"}})
	require.NoError(t, err)
	var group sync.WaitGroup
	errs := make(chan error, 24)
	for i := range 12 {
		group.Add(2)
		go func() {
			defer group.Done()
			_, err := w.alpha.Customers().Credit(context.Background(), []billing.CreateWalletGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(100_000),
				Source: "critical", SourceID: "s304-grant-" + string(rune('a'+i))}})
			errs <- err
		}()
		go func() {
			defer group.Done()
			errs <- booksTx(t, w, func(ctx context.Context, q *gen.Queries) error {
				_, err := ledger.NewBook(q, mid, w.clock.Now).Spend(ctx, customer.UUID(), walletUnit, 50_000, customer.String(), "critical",
					ledger.Coord{Operation: ledger.OpCapture, Source: "critical", SourceID: "s304-spend-" + string(rune('a'+i))})
				return err
			})
		}()
	}
	group.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.EqualValues(t, 1_000_000+12*100_000-12*50_000, balanceAgrees(t, w, customer, walletUnit))
	var below int
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+booksTable(w, "wallet_transactions")+" WHERE merchant_id = $1 AND ending_balance < 0", mid).Scan(&below))
	require.Zero(t, below)
}

// $45 remitted for an open usage invoice of $30 pays the $30: nothing is
// owed, the invoice is paid, and the receivable refuses to go below zero.
func settlementPastDue(t *testing.T) {
	a, customer, invoice := openUsageInvoice(t)
	w := a.world
	owedIsReceivable(t, a, customer, 30_000_000)
	remit(t, a, invoice, 45_000_000, "s69-past-due")
	owedIsReceivable(t, a, customer, 0)
	require.Equal(t, billing.InvoicePaid, oneUsageInvoice(t, a, customer).Status)
	require.Equal(t, []int64{30_000_000}, usageSettlements(t, w), "the remittance settled what was due")
	_, err := w.pool.Exec(t.Context(), "UPDATE "+booksTable(w, "receivables")+" SET amount_due = amount_due - 1 WHERE merchant_id = $1 AND customer_id = $2",
		w.alpha.MerchantID().UUID(), customer.UUID())
	require.ErrorContains(t, err, "receivables_amount_due_check", "what is owed is never below zero")
	booksAudited(t, w)
}

// Alice's $30.00 usage invoice is paid by card, charged back, its reopened
// $30 collected from her card again, and the dispute then won: the network's
// $30 pays the one debt twice, an overpayment. It is refunded on the first
// charge through its rail, once, and nothing is granted.
func overpaymentIsRefunded(t *testing.T) {
	a, customer, payment, fleet := cardCollectedUsage(t)
	w := a.world
	ctx, service := paymentService(t, w)
	chargeback, err := service.Refund(ctx, payment.UUID(), "s70-chargeback", 30_000_000, payments.ReversalChargeback)
	require.NoError(t, err)
	owedIsReceivable(t, a, customer, 30_000_000)
	runUsageDue(t, fleet)
	eventually(t, func() bool {
		rows, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
		return err == nil && len(rows.Items) == 2 && rows.Items[0].Status == billing.InvoicePaid && rows.Items[1].Status == billing.InvoicePaid
	}, 15*time.Second, 20*time.Millisecond, "the reopened debt is collected again")
	owedIsReceivable(t, a, customer, 0)
	win(t, w, service, payment, chargeback.ID, 30_000_000, "s70-won")
	owedIsReceivable(t, a, customer, 0)
	require.Equal(t, []int64{30_000_000}, overpaymentRefunds(t, w, customer), "refunded on the payment that paid it twice, through its rail")
	noGrants(t, a.alpha, customer)
	// Replayed, the chargeback syncs again and refunds nothing more.
	_, err = service.Refund(ctx, payment.UUID(), "s70-chargeback", 30_000_000, payments.ReversalChargeback)
	require.NoError(t, err)
	require.Equal(t, []int64{30_000_000}, overpaymentRefunds(t, w, customer))
	require.Equal(t, map[string]int64{"usage_revenue": 30_000_000}, revenueIn(t, a.alpha, window(w), "USD"), "an overpayment's refund is no contra")
	booksAudited(t, w)
}

// $45 remitted for Alice's $30 usage invoice settles the $30. The $15
// beyond is hers, and no rail can return money received by hand: it is a
// charge.unexpected item naming the payment, for staff to refund, and
// nothing is granted. Recorded again, the remittance records nothing more.
func remittanceOverpaidForStaff(t *testing.T) {
	a, customer, invoice := openUsageInvoice(t)
	w := a.world
	remit(t, a, invoice, 45_000_000, "s72-past-due")
	owedIsReceivable(t, a, customer, 0)
	require.Equal(t, []int64{30_000_000}, usageSettlements(t, w))
	var payment uuid.UUID
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT id FROM "+booksTable(w, "payments")+" WHERE merchant_id = $1 AND transaction_id = 's72-past-due'",
		w.alpha.MerchantID().UUID()).Scan(&payment))
	overpaid := incidentsOf(t, a.alpha, incidents.ChargeUnexpected, incidents.ChargeOverpaid, "")
	require.Len(t, overpaid, 1)
	require.Equal(t, payment.String(), overpaid[0].ItemKey)
	require.True(t, overpaid[0].NeedsPerson)
	require.Contains(t, *overpaid[0].Action, "refund refund_amount to the payer the way it was received")
	require.Empty(t, overpaymentRefunds(t, w, customer), "no rail refunds a remittance")
	noGrants(t, a.alpha, customer)
	remit(t, a, invoice, 45_000_000, "s72-past-due")
	require.Len(t, incidentItems(t, a.alpha, overpaid[0].ID), 1)
	noGrants(t, a.alpha, customer)
	booksAudited(t, w)
}

// A product sold for $80 grants $100 of credit. $50 of it spent on usage
// earns $40; the unspent rest refunded returns $40, its paid value, and
// takes the $50 left whole: $40 of revenue stands.
func creditsBelowFace(t *testing.T) {
	s := newCreditShop(t)
	a, w := s.a, s.a.world
	payment, grant := s.buy(t, s.pack(t, "s71-api-credits", 100_000_000, 80_000_000, 365), 80_000_000, "s71-api-credits")
	read, err := invoke[*billing.WalletGrant](t.Context(), a.alpha, "GetWalletGrant", grant)
	require.NoError(t, err)
	require.Equal(t, [2]catalog.Decimal{decCredits(100_000_000), decUSD(80_000_000)}, [2]catalog.Decimal{read.Amount, read.PaidAmount}, "face $100, paid $80")
	s.usage(t, 50_000_000, "s71-usage")
	walletBalance(t, a.alpha, s.customer, 50_000_000, 0, 50_000_000)
	require.Equal(t, map[string]int64{"usage_revenue": 40_000_000}, revenueIn(t, a.alpha, window(w), "USD"), "$50 of credit spent earns $40")

	refund, err := a.alpha.Payments().Refund(t.Context(), "s71-the-rest", payment, billing.RefundPaymentParams{Amount: decUSD(40_000_000), Reason: "The unspent rest"})
	require.NoError(t, err)
	require.Equal(t, billing.PaymentSucceeded, refund.Status)
	require.Equal(t, []int64{-50_000_000}, grantTransactions(t, w, grant, "refund"), "$40 back takes the $50 left")
	walletBalance(t, a.alpha, s.customer, 0, 0, 0)
	require.Equal(t, map[string]int64{"usage_revenue": 40_000_000}, revenueIn(t, a.alpha, window(w), "USD"), "the refund returns deferred money only")
	require.EqualValues(t, 40_000_000, netRevenueIn(t, a.alpha, window(w), "USD"))
	require.Zero(t, held(t, a.alpha, "deferred_revenue_credit", "USD", window(w)))
	booksAudited(t, w)
}

// dueAt20 sets a merchant amount-due line of $20.
func dueAt20(w *world) {
	m := cfgMerchant(w.cfg, "alpha")
	m.MerchantSettings.BalanceNotices = &billing.BalanceNoticeSettings{DueAmounts: []billing.BalanceNoticeAmount{{Currency: "USD", Amount: decUSD(20_000_000)}}}
	setCfgMerchant(&w.cfg, "alpha", m)
}

// receivableHighs are the customer's receivable.high host events and
// receivable_high notices.
func receivableHighs(t *testing.T, w *world, customer billing.CustomerID) (events, notices int) {
	t.Helper()
	events = len(balanceFacts(t, w, customer, string(billing.HostEventReceivableHigh)))
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema, "eventlog_events"}.Sanitize()+
		" WHERE source = 'notification' AND subject_id = $1 AND event_type = 'receivable_high'", customer.UUID().String()).Scan(&notices))
	return events, notices
}

// $30 owed against the merchant's $20 line is told once; paying $1 keeps it
// over and tells nothing; paying down to $15 re-arms it; the customer's own
// $10 line judges it again and tells it once more.
func amountDueAlert(t *testing.T) {
	a, _, customer := usageBillingWorld(t, true, dueAt20)
	w := a.world
	oneUsage(t, a.alpha, usageInput(customer, "s304-owed", 3))
	fleet := quietFleet(t, w)
	postUsageMonth(t, w, fleet)
	runUsageDue(t, fleet)
	invoice := oneUsageInvoice(t, a, customer)
	owedIsReceivable(t, a, customer, 30_000_000)
	events, notices := receivableHighs(t, w, customer)
	require.Equal(t, [2]int{1, 1}, [2]int{events, notices}, "$30 at the $20 line is told once")
	data := balanceFacts(t, w, customer, string(billing.HostEventReceivableHigh))[0]
	require.Equal(t, string(decUSD(30_000_000)), data["amount_due"])
	require.Equal(t, string(decUSD(20_000_000)), data["alert_amount"])

	remit(t, a, invoice.ID, 1_000_000, "s304-a-dollar")
	events, notices = receivableHighs(t, w, customer)
	require.Equal(t, [2]int{1, 1}, [2]int{events, notices}, "still over the line: one crossing, one alert")
	remit(t, a, invoice.ID, 14_000_000, "s304-down-to-15")
	owedIsReceivable(t, a, customer, 15_000_000)
	var alerted *time.Time
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT due_alerted_at FROM "+booksTable(w, "receivables")+" WHERE merchant_id = $1 AND customer_id = $2 AND currency = 'USD'",
		w.alpha.MerchantID().UUID(), customer.UUID()).Scan(&alerted))
	require.Nil(t, alerted, "back under the line, the alert re-arms")

	_, err := a.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{AmountDueLines: []billing.AmountDueLine{{Currency: "USD", Amount: ptr(decUSD(10_000_000))}}})
	require.NoError(t, err)
	events, notices = receivableHighs(t, w, customer)
	require.Equal(t, [2]int{2, 2}, [2]int{events, notices}, "the customer's own $10 line is crossed: told again")
	settings, err := a.alpha.Customers().Get(t.Context(), customer)
	require.NoError(t, err)
	require.Equal(t, []billing.AmountDueLine{{Currency: "USD", Amount: ptr(decUSD(10_000_000))}}, settings.Settings.AmountDueLines)
}

// A gate holds 80 of the 100 GOLD Alice holds: an invoice of 40 GOLD cannot
// be paid from the wallet, and the 80 the hold's usage costs posts in full,
// nothing forgiven.
func heldUnitsPayNoInvoice(t *testing.T) {
	s, _ := unitPaymentWorld(t, calendarMonthDeclared)
	a := s.a
	imageMeter(t, a)
	_, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{{CustomerID: s.alice, Currency: "GOLD", Amount: catalog.Decimal("100"), Source: "critical", SourceID: "s21-gold"}})
	require.NoError(t, err)
	stream := newStream()
	syncUsage(t, a.alpha, billing.SyncUsageParams{StreamID: stream, Holds: []billing.UsageHold{{CustomerID: s.alice, Allowance: catalog.BalanceAllowance, Unit: "GOLD", Amount: catalog.Decimal("80")}}})
	chest := s.item(t, "chest", catalog.OwnershipConsumable, 40, "GOLD")
	status, raw := s.spend(t, chest, "s21-chest-under-a-hold")
	require.Equal(t, http.StatusPaymentRequired, status, string(raw))
	require.Contains(t, string(raw), string(billing.CodeInsufficientCredits))
	unitBalance(t, a.alpha, s.alice, "GOLD", 100, 0, 100)

	settleUsage(t, a.alpha, stream, billing.UsageEvent{CustomerID: s.alice, Invoker: s.alice.String(),
		Currency: "GOLD", EventType: "image", Properties: billing.UsageProperties{"images": 20}, Source: "critical", ID: "s21-held-work"})
	unitBalance(t, a.alpha, s.alice, "GOLD", 20, 80, 100)
	fleet := quietFleet(t, a.world)
	nextMonth(a.world)
	require.False(t, runPass(t, fleet))
	unitBalance(t, a.alpha, s.alice, "GOLD", 20, 0, 20)
	invoices := periodUsageInvoices(t, a.alpha, s.alice)
	require.Len(t, invoices, 1)
	lines := meteredLines(t, invoices[0])
	require.Len(t, lines, 1)
	require.Equal(t, [2]any{"images", int64(80)}, [2]any{lines[0].meter, lines[0].amount}, "the hold's usage posted in full")
}

// Alice's $30 credit line is the merchant's usage terms' own, not hers: a
// running charge that needs $1 of capacity starts on it.
func runningChargeOnDefaultLine(t *testing.T) {
	a, _, customer := usageBillingAccount(t, false)
	charge, err := a.alpha.Charges().Start(t.Context(), billing.StartRunningChargeParams{Reference: "s305-on-credit", CustomerID: customer, Currency: "USD",
		RatePerHour: decUSD(360_000), MinimumAmount: decUSD(1_000_000)})
	require.NoError(t, err, "the merchant's default line is capacity")
	require.Equal(t, "s305-on-credit", charge.Reference)
}

// Bob has his own $20 credit line, but no card to collect usage on: a
// running charge that needs $1 of capacity is refused, as admission refuses
// his usage on credit.
func runningChargeUncollectible(t *testing.T) {
	a, _, _ := usageBillingAccount(t, false)
	bob := billing.CustomerID(uuid.MustParse(a.bob.ID))
	require.NoError(t, a.alpha.Customers().Ensure(t.Context(), []billing.CustomerID{bob}))
	_, err := a.alpha.Customers().Update(t.Context(), bob, billing.UpdateCustomerParams{CreditLimits: []billing.CreditLimit{{Currency: "USD", Amount: decUSD(20_000_000)}}})
	require.NoError(t, err)
	_, err = a.alpha.Charges().Start(t.Context(), billing.StartRunningChargeParams{Reference: "s306-on-credit", CustomerID: bob, Currency: "USD",
		RatePerHour: decUSD(360_000), MinimumAmount: decUSD(1_000_000)})
	requireCode(t, err, billing.CodeInsufficientCredits)
}

// collectReopened runs the usage pass until every one of the customer's
// usage invoices is paid: a chargeback's reopened debt, collected again.
func collectReopened(t *testing.T, a *authorityWorld, customer billing.CustomerID, fleet *river.Client[pgx.Tx], invoices int) {
	t.Helper()
	runUsageDue(t, fleet)
	eventually(t, func() bool {
		rows, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
		if err != nil || len(rows.Items) != invoices {
			return false
		}
		for _, row := range rows.Items {
			if row.Status != billing.InvoicePaid {
				return false
			}
		}
		return true
	}, 15*time.Second, 20*time.Millisecond, "the reopened debt is collected again")
}

// Alice's $30.00 card payment is charged back $18, which her card pays
// again, and the dispute is won: $18 is refunded. Then $12 more is charged
// back, paid again and won: that $12 is refunded too, each won dispute's
// refund its own.
func partialWinsRefundEach(t *testing.T) {
	a, customer, payment, fleet := cardCollectedUsage(t)
	w := a.world
	ctx, service := paymentService(t, w)
	first, err := service.Refund(ctx, payment.UUID(), "s73-first", 18_000_000, payments.ReversalChargeback)
	require.NoError(t, err)
	collectReopened(t, a, customer, fleet, 2)
	win(t, w, service, payment, first.ID, 18_000_000, "s73-first-won")
	require.Equal(t, []int64{18_000_000}, overpaymentRefunds(t, w, customer))
	second, err := service.Refund(ctx, payment.UUID(), "s73-second", 12_000_000, payments.ReversalChargeback)
	require.NoError(t, err)
	owedIsReceivable(t, a, customer, 12_000_000)
	collectReopened(t, a, customer, fleet, 3)
	win(t, w, service, payment, second.ID, 12_000_000, "s73-second-won")
	require.Equal(t, []int64{18_000_000, 12_000_000}, overpaymentRefunds(t, w, customer), "each won dispute refunds its own")
	owedIsReceivable(t, a, customer, 0)
	noGrants(t, a.alpha, customer)
	booksAudited(t, w)
}

// Alice's $30.00 is charged back and staff void the reopened debt instead of
// collecting it. The dispute is then won: she never paid twice, so nothing
// is refunded, and the $30 is the merchant's recovery, revenue again beside
// the void that wrote it off.
func voidThenWinKept(t *testing.T) {
	a, customer, payment, _ := cardCollectedUsage(t)
	w := a.world
	ctx, service := paymentService(t, w)
	chargeback, err := service.Refund(ctx, payment.UUID(), "s74-chargeback", 30_000_000, payments.ReversalChargeback)
	require.NoError(t, err)
	reopened := chargebackInvoice(t, a, customer)
	_, err = invoke[*billing.Invoice](t.Context(), a.alpha, "WaiveInvoiceBalance", reopened.ID)
	require.NoError(t, err)
	owedIsReceivable(t, a, customer, 0)
	win(t, w, service, payment, chargeback.ID, 30_000_000, "s74-won")
	owedIsReceivable(t, a, customer, 0)
	require.Empty(t, overpaymentRefunds(t, w, customer), "a voided debt was never paid twice")
	noGrants(t, a.alpha, customer)
	revenue := revenueIn(t, a.alpha, window(w), "USD")
	require.EqualValues(t, 30_000_000, revenue["chargebacks"], "the won money is the merchant's recovery")
	require.EqualValues(t, 30_000_000, netRevenueIn(t, a.alpha, window(w), "USD"), "the $30 paid, taken back and won")
	booksAudited(t, w)
}

// The overpayment refund reason is OpenRails' own: a staff refund naming it
// is refused, so a refund of the merchant's choosing is never read as one.
func staffOverpaymentReasonRefused(t *testing.T) {
	a, customer, payment, _ := cardCollectedUsage(t)
	_, err := a.alpha.Payments().Refund(t.Context(), "s75-overpayment", payment, billing.RefundPaymentParams{Amount: decUSD(1_000_000), Reason: "Overpaid", RefundReason: billing.RefundOverpayment})
	refusal := requireCode(t, err, billing.CodeInvalidParam)
	require.Equal(t, "refund_reason", *refusal.Param)
	require.Empty(t, overpaymentRefunds(t, a.world, customer))
}

// A running charge accrues on one line of Alice's usage invoice, whose
// period runs from the 25th to the next 25th. A gift lapsing before the
// month's end posts what accrued so far; the period's end posts the rest
// onto the same line. Each part is usage revenue in its own month, and the
// month that closed reads the same after the line grows.
func lineGrowthByMonth(t *testing.T) {
	// A collection threshold of one native unit and a minimum invoice of
	// the whole line: a check posts the period so far and issues nothing.
	a, _, customer := usageBillingAccount(t, false, func(w *world) {
		m := cfgMerchant(w.cfg, "alpha")
		terms := *m.UsageBilling
		terms.Currencies = append([]billing.UsageBillingCurrency(nil), terms.Currencies...)
		terms.Currencies[0].CollectionThreshold, terms.Currencies[0].MinimumInvoiceAmount = ptr(decUSD(1)), terms.Currencies[0].CreditLimit
		m.UsageBilling = &terms
		setCfgMerchant(&w.cfg, "alpha", m)
	})
	w := a.world
	a.clock.advanceTo(dayOfMonth(w.clock.Now(), 26))
	start := w.clock.Now().UTC()
	monthEnd := time.Date(start.Year(), start.Month()+1, 1, 0, 0, 0, 0, time.UTC)
	check := monthEnd.Add(-2 * time.Hour)
	_, err := a.alpha.Charges().Start(t.Context(), billing.StartRunningChargeParams{Reference: "s76-machine", CustomerID: customer, Currency: "USD", RatePerHour: decUSD(30_000)})
	require.NoError(t, err)
	fleet := quietFleet(t, w)
	a.clock.advanceTo(check)
	// Past its threshold, the account is due its check now: it posts what
	// accrued so far onto the period's draft.
	tag, err := w.pool.Exec(t.Context(), "UPDATE "+booksTable(w, "receivables")+" SET usage_due_at = $3 WHERE merchant_id = $1 AND customer_id = $2 AND currency = 'USD'",
		w.alpha.MerchantID().UUID(), customer.UUID(), check)
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected(), "the running charge opened the account")
	runUsageDue(t, fleet)
	month := instants(monthEnd.AddDate(0, -1, 0), monthEnd)
	closed := revenueIn(t, a.alpha, month, "USD")["usage_revenue"]
	require.Positive(t, closed, "what accrued before the check is this month's revenue")
	closedDue := held(t, a.alpha, "usage_receivable", "USD", month)

	// The period's end posts the rest onto the same line.
	a.clock.advanceTo(dayOfMonth(monthEnd, 25).Add(2 * time.Hour))
	require.False(t, runPass(t, fleet))
	require.Equal(t, closed, revenueIn(t, a.alpha, month, "USD")["usage_revenue"], "a closed month reads the same")
	require.Equal(t, closedDue, held(t, a.alpha, "usage_receivable", "USD", month), "and so does what was owed at its end")
	next := revenueIn(t, a.alpha, instants(monthEnd, monthEnd.AddDate(0, 1, 0)), "USD")["usage_revenue"]
	require.Positive(t, next, "what accrued after the month's end is the next month's")
	// Below the minimum invoice, the period's end carries the draft into
	// the next period: the line grew there.
	rows, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
	require.NoError(t, err)
	lines := 0
	for _, row := range rows.Items {
		invoice, err := a.alpha.Invoices().Get(t.Context(), row.ID)
		require.NoError(t, err)
		for _, l := range invoice.Lines {
			if l.Usage != nil && l.Usage.RunningChargeID != nil {
				lines++
			}
		}
	}
	require.Equal(t, 1, lines, "the charge's one line grew")
}

// Alice's next usage, 10 CREDITS of a meter priced in credits, waits on its
// month's posting, which her gift of 10 CREDITS will pay, when her $30.00
// card payment is charged back: the reopened debt is an invoice of its own,
// and no credit pays a dollar debt. Staff void it, and the dispute is won:
// she never paid it, and what the gift paid is no payment of it, so nothing
// goes back.
func creditsBesideVoidedWin(t *testing.T) {
	a, customer, payment, fleet := cardCollectedUsage(t, calendarMonths)
	w := a.world
	priceMeter(t, a.alpha, "credit-compute", "credit-compute", "units", walletUnit, catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: decCredits(1_000)}})
	_, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(1_000), Source: "critical", SourceID: "s77-gift"}})
	require.NoError(t, err)
	oneUsage(t, a.alpha, billing.UsageEvent{CustomerID: customer, Invoker: customer.String(), Currency: walletUnit,
		EventType: "credit-compute", Properties: billing.UsageProperties{"units": 1}, Source: "critical", ID: "s77-later"})
	ctx, service := paymentService(t, w)
	chargeback, err := service.Refund(ctx, payment.UUID(), "s77-chargeback", 30_000_000, payments.ReversalChargeback)
	require.NoError(t, err)
	reopened := chargebackInvoice(t, a, customer)
	require.Equal(t, map[string]int64{"chargeback": 30_000_000}, usageLines(reopened), "the reopened debt is an invoice of its own")
	_, err = invoke[*billing.Invoice](t.Context(), a.alpha, "WaiveInvoiceBalance", reopened.ID)
	require.NoError(t, err)
	nextMonth(w)
	require.False(t, runPass(t, fleet))
	walletBalance(t, a.alpha, customer, 0, 0, 0)
	win(t, w, service, payment, chargeback.ID, 30_000_000, "s77-won")
	require.Empty(t, overpaymentRefunds(t, w, customer), "credit and a void are no payment of the debt")
	nothingHeld(t, a)
	owedIsReceivable(t, a, customer, 0)
	booksAudited(t, w)
}

// Two of Alice's usage payments, $30.00 and then $20.00, are charged back.
// The first reopened debt is collected from her card again; staff void the
// second. Both disputes are won: only the first was paid twice, and it is
// refunded once, on the payment that paid it again.
func twoPaymentsOneRefund(t *testing.T) {
	a, customer, first, fleet := cardCollectedUsage(t)
	w := a.world
	oneUsage(t, a.alpha, usageInput(customer, "s78-second", 2))
	toBillDate(w)
	collectReopened(t, a, customer, fleet, 2)
	var second billing.PaymentID
	for _, row := range usageInvoices(t, a.alpha, customer) {
		if row.Payment.PaymentID != nil && *row.Payment.PaymentID != first {
			second = *row.Payment.PaymentID
		}
	}
	require.False(t, second.IsZero())
	ctx, service := paymentService(t, w)
	one, err := service.Refund(ctx, first.UUID(), "s78-first", 30_000_000, payments.ReversalChargeback)
	require.NoError(t, err)
	two, err := service.Refund(ctx, second.UUID(), "s78-second", 20_000_000, payments.ReversalChargeback)
	require.NoError(t, err)
	_, err = invoke[*billing.Invoice](t.Context(), a.alpha, "WaiveInvoiceBalance", reopenedOf(t, a, customer, 20_000_000).ID)
	require.NoError(t, err)
	runUsageDue(t, fleet)
	eventually(t, func() bool { return reopenedOf(t, a, customer, 30_000_000).Status == billing.InvoicePaid }, 15*time.Second, 20*time.Millisecond,
		"the first reopened debt is collected again")
	win(t, w, service, first, one.ID, 30_000_000, "s78-first-won")
	win(t, w, service, second, two.ID, 20_000_000, "s78-second-won")
	require.Equal(t, []int64{30_000_000}, overpaymentRefunds(t, w, customer), "the debt paid twice, refunded once")
	nothingHeld(t, a)
	owedIsReceivable(t, a, customer, 0)
	booksAudited(t, w)
}

// Alice's $30.00 card payment is charged back and the dispute is won while
// the reopened debt's collection is in flight: nothing can go back yet. When
// the collection settles, she has paid twice, and it is refunded then.
func winWhileCollecting(t *testing.T) {
	a, customer, payment, fleet := cardCollectedUsage(t)
	w := a.world
	ctx, service := paymentService(t, w)
	chargeback, err := service.Refund(ctx, payment.UUID(), "s79-chargeback", 30_000_000, payments.ReversalChargeback)
	require.NoError(t, err)
	reopened := chargebackInvoice(t, a, customer)
	// Its collection is in flight as the win lands.
	var status string
	invoices := booksTable(w, "invoices")
	require.NoError(t, w.pool.QueryRow(t.Context(), "UPDATE "+invoices+" i SET payment_status = 'processing' FROM "+invoices+
		" o WHERE i.merchant_id = $1 AND i.id = $2 AND o.merchant_id = i.merchant_id AND o.id = i.id RETURNING o.payment_status",
		w.alpha.MerchantID().UUID(), reopened.ID.UUID()).Scan(&status))
	win(t, w, service, payment, chargeback.ID, 30_000_000, "s79-won")
	require.Empty(t, overpaymentRefunds(t, w, customer), "nothing is paid twice yet")
	owedIsReceivable(t, a, customer, 30_000_000)
	_, err = w.pool.Exec(t.Context(), "UPDATE "+invoices+" SET payment_status = $3 WHERE merchant_id = $1 AND id = $2", w.alpha.MerchantID().UUID(), reopened.ID.UUID(), status)
	require.NoError(t, err)
	collectReopened(t, a, customer, fleet, 2)
	require.Equal(t, []int64{30_000_000}, overpaymentRefunds(t, w, customer), "refunded as the collection settled")
	booksAudited(t, w)
}

// reopenedOf is the customer's reopened-debt invoice of amount.
func reopenedOf(t *testing.T, a *authorityWorld, customer billing.CustomerID, amount int64) *billing.Invoice {
	t.Helper()
	for _, row := range usageInvoices(t, a.alpha, customer) {
		invoice, err := a.alpha.Invoices().Get(t.Context(), row.ID)
		require.NoError(t, err)
		if usageLines(invoice)["chargeback"] == amount {
			return invoice
		}
	}
	t.Fatalf("no reopened debt of %d", amount)
	return nil
}

// Alice's $30.00 card payment is charged back and $50 of credit is granted
// her: credit never pays a reopened debt, which is payable in cash only, so
// a win finds it unpaid and voids it, refunding nothing.
func creditNeverPaysReopened(t *testing.T) {
	a, customer, payment, _ := cardCollectedUsage(t)
	w := a.world
	ctx, service := paymentService(t, w)
	chargeback, err := service.Refund(ctx, payment.UUID(), "s80-chargeback", 30_000_000, payments.ReversalChargeback)
	require.NoError(t, err)
	_, err = a.alpha.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(50_000_000), Source: "critical", SourceID: "s80-gift"}})
	require.NoError(t, err)
	owedIsReceivable(t, a, customer, 30_000_000)
	reopened := chargebackInvoice(t, a, customer)
	require.Equal(t, decUSD(30_000_000), reopened.Usage.AmountDue, "the credit paid none of it")
	win(t, w, service, payment, chargeback.ID, 30_000_000, "s80-won")
	require.Equal(t, billing.InvoiceVoid, chargebackInvoice(t, a, customer).Status)
	require.Empty(t, overpaymentRefunds(t, w, customer))
	owedIsReceivable(t, a, customer, 0)
	booksAudited(t, w)
}

// Alice pays her $30.00 reopened debt by two remittances, $10 and $20, and
// the dispute is won: no rail refunds a remittance, so each is an item for
// staff to refund.
func twoRemittancesTwoItems(t *testing.T) {
	a, customer, payment, _ := cardCollectedUsage(t)
	w := a.world
	ctx, service := paymentService(t, w)
	chargeback, err := service.Refund(ctx, payment.UUID(), "s81-chargeback", 30_000_000, payments.ReversalChargeback)
	require.NoError(t, err)
	reopened := chargebackInvoice(t, a, customer)
	remit(t, a, reopened.ID, 10_000_000, "s81-first")
	remit(t, a, reopened.ID, 20_000_000, "s81-second")
	owedIsReceivable(t, a, customer, 0)
	win(t, w, service, payment, chargeback.ID, 30_000_000, "s81-won")
	overpaid := incidentsOf(t, a.alpha, incidents.ChargeUnexpected, incidents.ChargeOverpaid, "")
	require.Len(t, overpaid, 1)
	require.Len(t, incidentItems(t, a.alpha, overpaid[0].ID), 2, "each remittance is refunded")
	booksAudited(t, w)
}

// Alice's $30.00 reopened debt is collected from her card again, and support
// refunds that payment; then the dispute is won: she has her money back
// already, so nothing is refunded and staff are asked for nothing.
func refundedNotRefundedAgain(t *testing.T) {
	a, customer, payment, fleet := cardCollectedUsage(t)
	w := a.world
	ctx, service := paymentService(t, w)
	chargeback, err := service.Refund(ctx, payment.UUID(), "s82-chargeback", 30_000_000, payments.ReversalChargeback)
	require.NoError(t, err)
	collectReopened(t, a, customer, fleet, 2)
	again := chargebackInvoice(t, a, customer).Payment.PaymentID
	require.NotNil(t, again)
	_, err = service.Refund(ctx, again.UUID(), "s82-support-refund", 30_000_000, payments.ReversalRefund)
	require.NoError(t, err)
	win(t, w, service, payment, chargeback.ID, 30_000_000, "s82-won")
	require.Empty(t, overpaymentRefunds(t, w, customer))
	require.Empty(t, incidentsOf(t, a.alpha, incidents.ChargeUnexpected, incidents.ChargeOverpaid, ""))
	nothingHeld(t, a)
	booksAudited(t, w)
}

// Alice's $30.00 card payment is charged back and $20 of it won: the win
// takes $20 off the unpaid reopened debt and leaves $10 due; a later $10 win
// takes the rest. The $30 she paid stays revenue throughout.
func partialWinLeavesRest(t *testing.T) {
	a, customer, payment, _ := cardCollectedUsage(t)
	w := a.world
	ctx, service := paymentService(t, w)
	chargeback, err := service.Refund(ctx, payment.UUID(), "s83-chargeback", 30_000_000, payments.ReversalChargeback)
	require.NoError(t, err)
	win(t, w, service, payment, chargeback.ID, 20_000_000, "s83-first")
	reopened := chargebackInvoice(t, a, customer)
	require.Equal(t, billing.InvoiceOpen, reopened.Status)
	require.Equal(t, decUSD(10_000_000), reopened.Total, "the win took off what it covered")
	owedIsReceivable(t, a, customer, 10_000_000)
	require.EqualValues(t, 30_000_000, netRevenueIn(t, a.alpha, window(w), "USD"))
	require.Zero(t, revenueIn(t, a.alpha, window(w), "USD")["chargebacks"])
	win(t, w, service, payment, chargeback.ID, 10_000_000, "s83-second")
	require.Equal(t, billing.InvoiceVoid, chargebackInvoice(t, a, customer).Status)
	owedIsReceivable(t, a, customer, 0)
	require.Empty(t, overpaymentRefunds(t, w, customer))
	require.EqualValues(t, 30_000_000, netRevenueIn(t, a.alpha, window(w), "USD"))
	booksAudited(t, w)
}

// heldSale parks the gateway's next sale before it acts: a collection in
// flight.
func heldSale(p *nmiJournal) *nmimock.Held {
	return p.core.Hold(func(r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/transact.php") {
			return false
		}
		_ = r.ParseForm()
		return r.Form.Get("type") == "sale"
	}, nmimock.HoldRequest)
}

// The dispute of Alice's charged-back $30.00 is won while her card is being
// charged for the reopened debt, and the charge settles next month: the
// month the win landed in shows nothing of it before or after; the refund
// and the win post when it resolves.
func winAcrossMonthEnd(t *testing.T) {
	a, p, customer, payment, fleet := cardCollectedUsageAt(t)
	w := a.world
	ctx, service := paymentService(t, w)
	chargeback, err := service.Refund(ctx, payment.UUID(), "s84-chargeback", 30_000_000, payments.ReversalChargeback)
	require.NoError(t, err)
	held := heldSale(p)
	defer held.Release()
	runUsageDue(t, fleet)
	<-held.Arrived()
	win(t, w, service, payment, chargeback.ID, 30_000_000, "s84-won")
	now := w.clock.Now().UTC()
	start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	month := instants(start, start.AddDate(0, 1, 0))
	before := revenueIn(t, a.alpha, month, "USD")
	nextMonth(w)
	held.Release()
	eventually(t, func() bool { return len(overpaymentRefunds(t, w, customer)) == 1 }, 15*time.Second, 20*time.Millisecond, "refunded as the collection settled")
	require.Equal(t, before, revenueIn(t, a.alpha, month, "USD"), "the closed month is unchanged")
	booksAudited(t, w)
}

// The dispute of Alice's charged-back $30.00 is won while her card is being
// charged for the reopened debt, and the charge declines: the win resolves
// then, voiding the debt, with nothing to refund.
func declineAfterWin(t *testing.T) {
	a, p, customer, payment, fleet := cardCollectedUsageAt(t)
	w := a.world
	ctx, service := paymentService(t, w)
	chargeback, err := service.Refund(ctx, payment.UUID(), "s85-chargeback", 30_000_000, payments.ReversalChargeback)
	require.NoError(t, err)
	held := heldSale(p)
	defer held.Release()
	runUsageDue(t, fleet)
	<-held.Arrived()
	win(t, w, service, payment, chargeback.ID, 30_000_000, "s85-won")
	owedIsReceivable(t, a, customer, 30_000_000)
	p.core.SetDecline("4242", "202")
	held.Release()
	eventually(t, func() bool { return chargebackInvoice(t, a, customer).Status == billing.InvoiceVoid }, 15*time.Second, 20*time.Millisecond,
		"the declined collection resolves the win")
	owedIsReceivable(t, a, customer, 0)
	require.Empty(t, overpaymentRefunds(t, w, customer))
	booksAudited(t, w)
}

// Alice's $30.00 card payment P is charged back, she pays the reopened debt
// by card (Q), and Q is charged back too; then P's dispute is won. Q's own
// chargeback took that cash back and the first debt is paid, so no refund
// or write-down takes the $30 won: it is held for staff on the win's
// incident item, and no revenue.
func serialChargebackHeld(t *testing.T) {
	a, customer, payment, fleet := cardCollectedUsage(t)
	w := a.world
	ctx, service := paymentService(t, w)
	first, err := service.Refund(ctx, payment.UUID(), "s86-first", 30_000_000, payments.ReversalChargeback)
	require.NoError(t, err)
	collectReopened(t, a, customer, fleet, 2)
	again := chargebackInvoice(t, a, customer).Payment.PaymentID
	require.NotNil(t, again)
	_, err = service.Refund(ctx, again.UUID(), "s86-second", 30_000_000, payments.ReversalChargeback)
	require.NoError(t, err)
	won := win(t, w, service, payment, first.ID, 30_000_000, "s86-won")
	require.Empty(t, overpaymentRefunds(t, w, customer))
	held := incidentsOf(t, a.alpha, incidents.ChargeUnexpected, incidents.ChargeRecoveryHeld, "")
	require.Len(t, held, 1)
	require.Equal(t, []string{won.String()}, incidentItems(t, a.alpha, held[0].ID), "keyed by the win")
	require.Zero(t, revenueIn(t, a.alpha, window(w), "USD")["chargebacks"], "nothing held is revenue")
	require.EqualValues(t, 30_000_000, netRevenueIn(t, a.alpha, window(w), "USD"))
	booksAudited(t, w)
}

// nothingHeld checks no won dispute was held for staff: a void or a support
// refund leaves the win the merchant's recovery.
func nothingHeld(t *testing.T, a *authorityWorld) {
	t.Helper()
	require.Empty(t, incidentsOf(t, a.alpha, incidents.ChargeUnexpected, incidents.ChargeRecoveryHeld, ""), "nothing is held for staff")
	require.Empty(t, int64s(t, a.world, "SELECT recovery_held FROM "+booksTable(a.world, "payments")+" WHERE merchant_id = $1 AND recovery_held IS NOT NULL"))
}

// Alice's $30.00 card payment P is charged back and her card pays the
// reopened debt again (Q). Support refunds $10 of Q and the network takes the
// other $20 back; then P's dispute is won. She has the $10 back already, so
// that much of the $30 won is the merchant's recovery: only the $20 Q's
// chargeback took is held for staff.
func serialChargebackHoldsItsOwn(t *testing.T) {
	a, customer, payment, fleet := cardCollectedUsage(t)
	w := a.world
	ctx, service := paymentService(t, w)
	first, err := service.Refund(ctx, payment.UUID(), "s87-first", 30_000_000, payments.ReversalChargeback)
	require.NoError(t, err)
	collectReopened(t, a, customer, fleet, 2)
	again := chargebackInvoice(t, a, customer).Payment.PaymentID
	require.NotNil(t, again)
	_, err = service.Refund(ctx, again.UUID(), "s87-support-refund", 10_000_000, payments.ReversalRefund)
	require.NoError(t, err)
	_, err = service.Refund(ctx, again.UUID(), "s87-second", 20_000_000, payments.ReversalChargeback)
	require.NoError(t, err)
	won := win(t, w, service, payment, first.ID, 30_000_000, "s87-won")
	require.Empty(t, overpaymentRefunds(t, w, customer))
	held := incidentsOf(t, a.alpha, incidents.ChargeUnexpected, incidents.ChargeRecoveryHeld, "")
	require.Len(t, held, 1)
	require.Equal(t, []string{won.String()}, incidentItems(t, a.alpha, held[0].ID), "keyed by the win")
	require.Equal(t, []int64{20_000_000}, int64s(t, w, "SELECT recovery_held FROM "+booksTable(w, "payments")+" WHERE merchant_id = $1 AND recovery_held IS NOT NULL"),
		"only what Q's chargeback took")
	require.EqualValues(t, 10_000_000, revenueIn(t, a.alpha, window(w), "USD")["chargebacks"], "what support refunded is the merchant's recovery")
	booksAudited(t, w)
}

// Alice's $30.00 card payment is charged back; she remits $10 of the
// reopened debt, and $20 of the dispute is won. The win takes the $20 still
// due off the debt first: she paid $10 of $30 and the network made the other
// $20 whole, so nothing is refunded and nothing is owed.
func partlyPaidWinRefundsNothing(t *testing.T) {
	a, customer, payment, _ := cardCollectedUsage(t)
	w := a.world
	ctx, service := paymentService(t, w)
	chargeback, err := service.Refund(ctx, payment.UUID(), "s88-chargeback", 30_000_000, payments.ReversalChargeback)
	require.NoError(t, err)
	remit(t, a, chargebackInvoice(t, a, customer).ID, 10_000_000, "s88-ten")
	owedIsReceivable(t, a, customer, 20_000_000)
	win(t, w, service, payment, chargeback.ID, 20_000_000, "s88-won")
	owedIsReceivable(t, a, customer, 0)
	reopened := chargebackInvoice(t, a, customer)
	require.Equal(t, billing.InvoicePaid, reopened.Status, "the $10 paid what the win left")
	require.Equal(t, decUSD(10_000_000), reopened.Total)
	require.Empty(t, overpaymentRefunds(t, w, customer))
	require.Empty(t, incidentsOf(t, a.alpha, incidents.ChargeUnexpected, incidents.ChargeOverpaid, ""), "nothing for staff to refund")
	nothingHeld(t, a)
	require.EqualValues(t, 30_000_000, netRevenueIn(t, a.alpha, window(w), "USD"))
	booksAudited(t, w)
}
