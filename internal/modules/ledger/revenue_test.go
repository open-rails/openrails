package ledger

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func at(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339Nano, s)
	require.NoError(t, err)
	return v
}

type revPosting struct {
	At      string
	Account Account
	Amount  int64
}

func postings(ps []Posting) []revPosting {
	var out []revPosting
	for _, p := range ps {
		out = append(out, revPosting{p.At.UTC().Format(time.RFC3339Nano), p.Account, p.Amount})
	}
	return out
}

func byAccount(ps []Posting) map[Account]int64 {
	out := map[Account]int64{}
	for _, p := range ps {
		out[p.Account] += p.Amount
	}
	return out
}

func TestRecognitionFollowsTheMonth(t *testing.T) {
	far := at(t, "2030-01-01T00:00:00Z")

	// A month bought mid-June: 15.5 of 30 days in June.
	start := at(t, "2026-06-15T12:00:00Z")
	month := RevenueLine{Account: SubscriptionRevenue, Service: ServicePeriod{Starts: start, Ends: start.AddDate(0, 1, 0)}, Paid: start, Moves: []Move{{At: start, Amount: 10_000_000}}}
	require.Equal(t, []revPosting{
		{"2026-06-30T23:59:59.999999Z", SubscriptionRevenue, 5_166_666},
		{"2026-07-15T11:59:59.999999Z", SubscriptionRevenue, 4_833_334},
	}, postings(month.Postings(time.UTC, far, far)))
	require.EqualValues(t, 4_833_334, month.Deferred(time.UTC, at(t, "2026-07-01T00:00:00Z"), far))
	require.EqualValues(t, 4_833_334, month.Deferred(time.UTC, at(t, "2026-07-10T00:00:00Z"), far), "deferral moves at the month's end, not daily")
	require.Zero(t, month.Deferred(time.UTC, far, far))

	// A year by the calendar month: a twelfth each, leap February included.
	year := RevenueLine{Account: SubscriptionRevenue, Service: ServicePeriod{Starts: at(t, "2024-01-01T00:00:00Z"), Ends: at(t, "2025-01-01T00:00:00Z"), Months: 12},
		Paid: at(t, "2024-01-01T00:00:00Z"), Moves: []Move{{At: at(t, "2024-01-01T00:00:00Z"), Amount: 120_000_000}}}
	got := year.Postings(time.UTC, at(t, "2024-03-01T01:00:00Z"), far)
	require.Equal(t, []revPosting{
		{"2024-01-31T23:59:59.999999Z", SubscriptionRevenue, 10_000_000},
		{"2024-02-29T23:59:59.999999Z", SubscriptionRevenue, 10_000_000},
	}, postings(got))
	all := year.Postings(time.UTC, far, far)
	require.Len(t, all, 12)
	require.EqualValues(t, 120_000_000, byAccount(all)[SubscriptionRevenue])

	// New York's April starts at 04:00 UTC once DST began: 743 of 744 hours
	// fall in March.
	ny, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	bought := time.Date(2026, time.March, 1, 0, 0, 0, 0, ny).UTC()
	nyMonth := RevenueLine{Account: SubscriptionRevenue, Service: ServicePeriod{Starts: bought, Ends: bought.AddDate(0, 1, 0)}, Paid: bought, Moves: []Move{{At: bought, Amount: 10_000_000}}}
	require.Equal(t, []revPosting{
		{"2026-04-01T03:59:59.999999Z", SubscriptionRevenue, 9_986_559},
		{"2026-04-01T04:59:59.999999Z", SubscriptionRevenue, 13_441},
	}, postings(nyMonth.Postings(ny, far, far)))

	// An immediate cancellation six hours into a day earns the rest there.
	day := at(t, "2026-09-10T08:00:00Z")
	ended := day.Add(6 * time.Hour)
	cut := RevenueLine{Account: SubscriptionRevenue, Service: ServicePeriod{Starts: day, Ends: day.Add(24 * time.Hour)}, Ended: &ended, Paid: day, Moves: []Move{{At: day, Amount: 10_000_000}}}
	require.Equal(t, []revPosting{{"2026-09-10T13:59:59.999999Z", SubscriptionRevenue, 10_000_000}}, postings(cut.Postings(time.UTC, far, far)))

	// Recognition starts at payment: an hour of a 720-hour period paid late.
	period := at(t, "2026-08-03T00:00:00Z")
	late := RevenueLine{Account: SubscriptionRevenue, Service: ServicePeriod{Starts: period, Ends: period.Add(720 * time.Hour)}, Paid: period.Add(time.Hour), Moves: []Move{{At: period.Add(time.Hour), Amount: 18_000_000}}}
	require.Equal(t, revPosting{"2026-08-03T01:00:00Z", SubscriptionRevenue, 25_000}, postings(late.Postings(time.UTC, far, far))[0])

	// Delivery at once.
	once := RevenueLine{Account: OneTimeRevenue, Service: ServicePeriod{Starts: period, Ends: period}, Paid: period, Moves: []Move{{At: period, Amount: 25_000_000}}}
	require.Equal(t, []revPosting{{"2026-08-03T00:00:00Z", OneTimeRevenue, 25_000_000}}, postings(once.Postings(time.UTC, far, far)))
}

func TestReversalsReduceThePrice(t *testing.T) {
	far := at(t, "2030-01-01T00:00:00Z")
	start := at(t, "2026-06-01T00:00:00Z")
	plan := ServicePeriod{Starts: start, Ends: start.AddDate(0, 1, 0)}
	first, second := start.Add(156*time.Hour), start.Add(240*time.Hour)

	// Refunds in pieces each reduce the price from where the last left it.
	bill := Bill{Completed: start, Lines: []BillLine{{Amount: 10_000_000}},
		Payments: []Payment{{ID: "p", At: start, Amount: 10_000_000, Reversals: []Reversal{
			{ID: "r1", Kind: ReversalRefund, At: first, Recorded: first, Amount: 4_000_000},
			{ID: "r2", Kind: ReversalRefund, At: second, Recorded: second, Amount: 2_000_000},
		}}}}
	a := bill.Apply()
	require.WithinDuration(t, start, a.Paid, 0)
	line := RevenueLine{Account: SubscriptionRevenue, Service: plan, Paid: a.Paid, Moves: a.Lines[0]}
	require.Equal(t, []revPosting{
		{"2026-06-07T12:00:00Z", SubscriptionRevenue, 2_166_666},
		{"2026-06-07T12:00:00Z", Refunds, -866_666},
		{"2026-06-11T00:00:00Z", SubscriptionRevenue, 700_000},
		{"2026-06-11T00:00:00Z", Refunds, -666_667},
		{"2026-06-30T23:59:59.999999Z", SubscriptionRevenue, 2_666_667},
	}, postings(line.Postings(time.UTC, far, far)))
	require.EqualValues(t, 4_000_000-1_333_333, line.Deferred(time.UTC, second.Add(time.Hour), far))

	// A refund of a two-line bill takes each line pro rata.
	two := Bill{Completed: start, Lines: []BillLine{{Amount: 10_000_000}, {Amount: 20_000_000}},
		Payments: []Payment{{ID: "p", At: start, Amount: 30_000_000, Reversals: []Reversal{{ID: "r", Kind: ReversalRefund, At: first, Recorded: first, Amount: 6_000_000}}}}}
	a = two.Apply()
	planLine := RevenueLine{Account: SubscriptionRevenue, Service: plan, Paid: a.Paid, Moves: a.Lines[0]}
	kitLine := RevenueLine{Account: OneTimeRevenue, Service: ServicePeriod{Starts: a.Paid, Ends: a.Paid}, Paid: a.Paid, Moves: a.Lines[1]}
	require.Equal(t, map[Account]int64{SubscriptionRevenue: 10_000_000 - 2_000_000 + 433_333, Refunds: -433_333}, byAccount(planLine.Postings(time.UTC, far, far)))
	require.Equal(t, map[Account]int64{OneTimeRevenue: 20_000_000, Refunds: -4_000_000}, byAccount(kitLine.Postings(time.UTC, far, far)))
	require.EqualValues(t, 8_000_000-1_733_333, planLine.Deferred(time.UTC, first.Add(time.Microsecond), far))

	// A duplicate capture's refund returns it from unapplied cash.
	twice := Bill{Completed: start, Lines: []BillLine{{Amount: 10_000_000}}, Payments: []Payment{
		{ID: "first", At: start, Amount: 10_000_000},
		{ID: "second", At: start, Amount: 10_000_000, Reversals: []Reversal{{ID: "r", Kind: ReversalRefund, At: first, Recorded: first, Amount: 10_000_000}}},
	}}
	a = twice.Apply()
	require.Equal(t, []Move{{At: start, Amount: 10_000_000}}, a.Lines[0]) //openrails:testequal values computed from UTC dates, no zone or monotonic reading
	require.Empty(t, a.Postings)

	// A mixed credit invoice: the credit line's 10.00 comes out of its grant's
	// deferral, 30.00 of the delivered toolkit is contra; the other 60.00
	// is charged back and won, each dollar once.
	mixed := Bill{Completed: start, Lines: []BillLine{{Amount: 10_000_000, Credit: true}, {Amount: 90_000_000}}, Payments: []Payment{
		{ID: "p", At: start, Amount: 100_000_000, Credit: 10_000_000, Reversals: []Reversal{
			{ID: "refund", Kind: ReversalRefund, At: first, Recorded: first, Amount: 40_000_000, Released: 10_000_000},
			{ID: "chargeback", Kind: ReversalChargeback, At: second, Recorded: second, Amount: 60_000_000},
			{ID: "won", Kind: ReversalDisputeWon, Reverses: "chargeback", At: second.Add(time.Hour), Recorded: second.Add(time.Hour), Amount: 60_000_000},
		}},
	}}
	a = mixed.Apply()
	require.Nil(t, a.Lines[0], "the credit line's money is its grant's")
	require.Empty(t, a.Postings, "the refund's credit part came out of the grant's deferral")
	toolkit := RevenueLine{Account: OneTimeRevenue, Service: ServicePeriod{Starts: a.Paid, Ends: a.Paid}, Paid: a.Paid, Moves: a.Lines[1]}
	require.Equal(t, map[Account]int64{OneTimeRevenue: 90_000_000, Refunds: -30_000_000, Chargebacks: 0}, byAccount(toolkit.Postings(time.UTC, far, far)))
}

func TestAWonDisputeRestoresWhatItsChargebackTook(t *testing.T) {
	far := at(t, "2030-01-01T00:00:00Z")
	// A day's membership charged back six hours in, won after the day ended:
	// the chargeback's contra comes back to it, the rest is earned at once.
	start := at(t, "2026-06-15T10:00:00Z")
	bill := Bill{Completed: start, Lines: []BillLine{{Amount: 10_000_000}}, Payments: []Payment{{ID: "p", At: start, Amount: 10_000_000, Reversals: []Reversal{
		{ID: "cb", Kind: ReversalChargeback, At: start.Add(6 * time.Hour), Recorded: start.Add(6 * time.Hour), Amount: 10_000_000},
		{ID: "won", Kind: ReversalDisputeWon, Reverses: "cb", At: start.Add(78 * time.Hour), Recorded: start.Add(78 * time.Hour), Amount: 10_000_000},
	}}}}
	a := bill.Apply()
	day := RevenueLine{Account: SubscriptionRevenue, Service: ServicePeriod{Starts: start, Ends: start.Add(24 * time.Hour)}, Paid: a.Paid, Moves: a.Lines[0]}
	require.Equal(t, []revPosting{
		{"2026-06-15T16:00:00Z", SubscriptionRevenue, 2_500_000},
		{"2026-06-15T16:00:00Z", Chargebacks, -2_500_000},
		{"2026-06-18T16:00:00Z", Chargebacks, 2_500_000},
		{"2026-06-18T16:00:00Z", SubscriptionRevenue, 7_500_000},
	}, postings(day.Postings(time.UTC, far, far)))
	require.Zero(t, day.Deferred(time.UTC, far, far))

	// Won while it still serves: the price is restored with catch-up.
	serving := Bill{Completed: start, Lines: []BillLine{{Amount: 10_000_000}}, Payments: []Payment{{ID: "p", At: start, Amount: 10_000_000, Reversals: []Reversal{
		{ID: "cb", Kind: ReversalChargeback, At: start.Add(6 * time.Hour), Recorded: start.Add(6 * time.Hour), Amount: 10_000_000},
		{ID: "won", Kind: ReversalDisputeWon, Reverses: "cb", At: start.Add(12 * time.Hour), Recorded: start.Add(12 * time.Hour), Amount: 10_000_000},
	}}}}
	a = serving.Apply()
	day.Moves = a.Lines[0]
	require.Equal(t, map[Account]int64{SubscriptionRevenue: 7_500_000, Chargebacks: 2_500_000}, byAccount(day.Postings(time.UTC, far, far)), "half the day earned at the restored price comes back to chargebacks")
}

func TestAGrantIsWorthItsRate(t *testing.T) {
	// 55 credits for $50.00: each spend releases the grant's money at its
	// rate, the last credit the remainder.
	const paid, units = 50_000_000, 55_000_000
	remaining := int64(units)
	var released []int64
	for _, spend := range []int64{1_000_000, 10_000_000, 43_000_000, 1_000_000} {
		before := Worth(paid, units, remaining)
		remaining -= spend
		released = append(released, before-Worth(paid, units, remaining))
	}
	require.Equal(t, []int64{909_090, 9_090_910, 39_090_909, 909_091}, released)
	require.Zero(t, Worth(paid, units, 0))
	require.Zero(t, Worth(0, units, units), "a gift is worth nothing")
	// 11 credits for $10.00 with ten left are worth $9.090910.
	require.EqualValues(t, 9_090_910, Worth(10_000_000, 11_000_000, 10_000_000))
}

func TestSpreadSumsExactly(t *testing.T) {
	require.Equal(t, []int64{2_000_000, 4_000_000}, Spread(6_000_000, []int64{10_000_000, 20_000_000}))
	require.Equal(t, []int64{1, 1, 1}, Spread(3, []int64{1, 1, 1}))
	require.Equal(t, []int64{0, 1, 0, 1}, Spread(2, []int64{1, 1, 1, 1}))
	require.Equal(t, int64(7), sum(Spread(7, []int64{3, 5, 0, 11})))
	require.Equal(t, []int64{0, 0}, Spread(5, []int64{-1, 0}))
}

func TestTheClockAndTheEndOrderRecognition(t *testing.T) {
	far := at(t, "2030-01-01T00:00:00Z")
	start := at(t, "2026-06-01T00:00:00Z")
	pass := ServicePeriod{Starts: start, Ends: start.Add(720 * time.Hour)}

	// Nothing is earned past the clock: deferral stays until it gets there.
	month := RevenueLine{Account: SubscriptionRevenue, Service: ServicePeriod{Starts: start, Ends: start.AddDate(0, 1, 0)}, Paid: start, Moves: []Move{{At: start, Amount: 10_000_000}}}
	require.EqualValues(t, 10_000_000, month.Deferred(time.UTC, far, start.Add(time.Hour)))
	require.Zero(t, month.Deferred(time.UTC, far, far))

	// A full refund at the instant access is revoked comes before the
	// forfeit: the five days earned are reversed, the rest leaves deferral.
	revoked := start.Add(120 * time.Hour)
	full := RevenueLine{Account: OneTimeRevenue, Service: pass, Ended: &revoked, Paid: start, Moves: []Move{{At: start, Amount: 9_000_000}, {At: revoked, Amount: -9_000_000, Account: Refunds}}}
	require.Equal(t, map[Account]int64{OneTimeRevenue: 1_500_000, Refunds: -1_500_000}, byAccount(full.Postings(time.UTC, far, far)))
	require.Zero(t, full.Deferred(time.UTC, far, far))

	// A refund after the forfeit posted is contra.
	after := RevenueLine{Account: OneTimeRevenue, Service: pass, Ended: &revoked, Paid: start, Moves: []Move{{At: start, Amount: 9_000_000}, {At: revoked.Add(2 * time.Hour), Amount: -3_000_000, Account: Refunds}}}
	require.Equal(t, map[Account]int64{OneTimeRevenue: 9_000_000, Refunds: -3_000_000}, byAccount(after.Postings(time.UTC, far, far)))

	// A line paid after its service ended earns it all at payment.
	late := RevenueLine{Account: SubscriptionRevenue, Service: pass, Paid: pass.Ends.Add(time.Hour), Moves: []Move{{At: pass.Ends.Add(time.Hour), Amount: 9_000_000}}}
	require.Equal(t, []revPosting{{"2026-07-01T01:00:00Z", SubscriptionRevenue, 9_000_000}}, postings(late.Postings(time.UTC, far, far)))
}

func TestHistoricalPulledInvoiceRefundsPostContraRevenue(t *testing.T) {
	far := at(t, "2030-01-01T00:00:00Z")
	pulledAt := at(t, "2026-12-11T12:00:00Z")

	// Same-month refund on a historical one-time invoice whose completed_at was
	// stamped at pull time (months after both payment and refund).
	paidAt := at(t, "2026-01-10T10:00:00Z")
	refundedAt := at(t, "2026-01-20T15:00:00Z")
	sameMonth := Bill{
		Completed: pulledAt,
		Lines:     []BillLine{{Amount: 10_000_000}},
		Payments: []Payment{{
			ID: "p-same", At: paidAt, Amount: 10_000_000,
			Reversals: []Reversal{{ID: "r-same", Kind: ReversalRefund, At: refundedAt, Recorded: pulledAt, Amount: 10_000_000}},
		}},
	}
	a := sameMonth.Apply()
	require.WithinDuration(t, paidAt, a.Paid, 0)
	oneTime := RevenueLine{Account: OneTimeRevenue, Service: ServicePeriod{Starts: a.Paid, Ends: a.Paid}, Paid: a.Paid, Moves: a.Lines[0]}
	require.Equal(t, []revPosting{
		{"2026-01-10T10:00:00Z", OneTimeRevenue, 10_000_000},
		{"2026-01-20T15:00:00Z", Refunds, -10_000_000},
	}, postings(oneTime.Postings(time.UTC, far, far)))

	// Cross-month refund on a historical subscription invoice whose completed_at
	// was stamped at pull time: January retains its earned subscription revenue
	// and February posts the Refunds contra-revenue.
	janStart := at(t, "2026-01-01T00:00:00Z")
	febStart := at(t, "2026-02-01T00:00:00Z")
	febRefund := at(t, "2026-02-05T12:00:00Z")
	crossMonth := Bill{
		Completed: pulledAt,
		Lines:     []BillLine{{Amount: 29_990_000}},
		Payments: []Payment{{
			ID: "p-cross", At: janStart, Amount: 29_990_000,
			Reversals: []Reversal{{ID: "r-cross", Kind: ReversalRefund, At: febRefund, Recorded: pulledAt, Amount: 29_990_000}},
		}},
	}
	a = crossMonth.Apply()
	require.WithinDuration(t, janStart, a.Paid, 0)
	subLine := RevenueLine{Account: SubscriptionRevenue, Service: ServicePeriod{Starts: janStart, Ends: febStart, Months: 1}, Paid: a.Paid, Moves: a.Lines[0]}
	require.Equal(t, []revPosting{
		{"2026-01-31T23:59:59.999999Z", SubscriptionRevenue, 29_990_000},
		{"2026-02-05T12:00:00Z", Refunds, -29_990_000},
	}, postings(subLine.Postings(time.UTC, far, far)))

	// A reversal of a non-funding duplicate payment before completion still
	// drains unapplied cash rather than posting contra-revenue.
	jun1 := at(t, "2026-06-01T00:00:00Z")
	jun2 := at(t, "2026-06-02T00:00:00Z")
	jun5 := at(t, "2026-06-05T00:00:00Z")
	preComplete := Bill{
		Completed: jun5,
		Lines:     []BillLine{{Amount: 10_000_000}},
		Payments: []Payment{
			{ID: "own", At: jun5, Amount: 10_000_000},
			{ID: "dup", At: jun1, Amount: 10_000_000, Reversals: []Reversal{{ID: "r-dup", Kind: ReversalRefund, At: jun2, Recorded: jun2, Amount: 10_000_000}}},
		},
	}
	a = preComplete.Apply()
	require.WithinDuration(t, jun5, a.Paid, 0)
	require.Equal(t, []Move{{At: jun5, Amount: 10_000_000}}, a.Lines[0]) //openrails:testequal values computed from UTC dates, no zone or monotonic reading
	require.Empty(t, a.Postings)
}

func TestIssuerCreditFillsExcessLossBeforeRestoringFunding(t *testing.T) {
	start := at(t, "2026-06-15T10:00:00Z")
	bill := Bill{Completed: start, Lines: []BillLine{{Amount: 100}}, Payments: []Payment{{ID: "sale", At: start, Amount: 100, Reversals: []Reversal{
		{ID: "refund", Kind: ReversalRefund, Amount: 30, At: start.Add(time.Hour)},
		{ID: "debit", Kind: ReversalChargeback, Amount: 100, At: start.Add(2 * time.Hour)},
		{ID: "partial", Kind: ReversalDisputeWon, Reverses: "debit", Amount: 30, At: start.Add(3 * time.Hour)},
		{ID: "rest", Kind: ReversalDisputeWon, Reverses: "debit", Amount: 70, At: start.Add(4 * time.Hour)},
	}}}}
	moves := bill.Apply().Lines[0]
	require.Len(t, moves, 4)
	require.Equal(t, int64(100), moves[0].Amount)
	require.Equal(t, int64(-30), moves[1].Amount)
	require.Equal(t, int64(-70), moves[2].Amount)
	require.Equal(t, int64(70), moves[3].Amount)
	require.True(t, moves[3].At.Equal(start.Add(4*time.Hour)))
}

func TestUsageExposureUsesSettledPrincipal(t *testing.T) {
	exposure := UsageReversalExposure{Principal: 100}
	change, refund, _ := exposure.Apply(ReversalRefund, -30, false)
	require.Zero(t, change)
	require.Equal(t, int64(30), refund)
	change, _, loss := exposure.Apply(ReversalChargeback, -100, false)
	require.Equal(t, int64(70), change)
	require.Equal(t, int64(70), loss)
	change, _, loss = exposure.Apply(ReversalDisputeWon, 30, false)
	require.Zero(t, change)
	require.Zero(t, loss)
	change, _, loss = exposure.Apply(ReversalDisputeWon, 70, false)
	require.Equal(t, int64(-70), change)
	require.Equal(t, int64(-70), loss)

	exposure = UsageReversalExposure{Principal: 100}
	change, _, _ = exposure.Apply(ReversalChargeback, -100, false)
	require.Equal(t, int64(100), change)
	change, _, _ = exposure.Apply(ReversalRefund, -30, false)
	require.Equal(t, int64(-30), change)

	exposure = UsageReversalExposure{Principal: 90, Excess: 10}
	change, _, loss = exposure.Apply(ReversalChargeback, -20, false)
	require.Equal(t, int64(10), change)
	require.Equal(t, int64(20), loss, "the $10 unapplied loss still counts")
	change, _, loss = exposure.Apply(ReversalDisputeWon, 20, false)
	require.Equal(t, int64(-10), change)
	require.Equal(t, int64(-20), loss)
}

func TestRolloverEmitsZeroBreakageAndConservesPaidBasis(t *testing.T) {
	// A prepaid commit grant of 55 credits bought for $50 has 20 remaining at
	// expiry with a rollover cap of 12: 12 rolls into a successor grant (0
	// breakage) and 8 expires as breakage. When the 12 rolled credits are
	// later spent, total recognized revenue equals Worth(50, 55, 20) exactly.
	const paid, amount, remaining, cap = 50_000_000, 55_000_000, 20_000_000, 12_000_000
	roll, broken, rollPaid, brokenWorth := RolloverSplit(paid, amount, remaining, cap)
	require.Equal(t, int64(12_000_000), roll)
	require.Equal(t, int64(8_000_000), broken)

	// Simulate the ledger movement sequence on the expiring grant:
	// 1) Rollover (-roll) emits zero breakage revenue (deferred basis moves to successor grant).
	// 2) Expire (-broken) recognizes brokenWorth as BreakageRevenue.
	type move struct {
		typ    Type
		amount int64
	}
	moves := []move{
		{typ: Rollover, amount: -roll},
		{typ: Expire, amount: -broken},
	}
	bal := int64(remaining)
	var breakageRecognized int64
	for _, m := range moves {
		before := bal
		bal += m.amount
		if m.typ == Expire {
			breakageRecognized += Worth(paid, amount, before) - Worth(paid, amount, bal)
		}
	}
	require.Zero(t, bal)
	require.Equal(t, brokenWorth, breakageRecognized)
	require.Equal(t, Worth(paid, amount, remaining), breakageRecognized+rollPaid)

	// Full rollover (remaining <= cap) emits zero breakage.
	rollFull, brokenFull, rollPaidFull, brokenWorthFull := RolloverSplit(paid, amount, 10_000_000, 12_000_000)
	require.Equal(t, int64(10_000_000), rollFull)
	require.Zero(t, brokenFull)
	require.Zero(t, brokenWorthFull)
	require.Equal(t, Worth(paid, amount, 10_000_000), rollPaidFull)
}
