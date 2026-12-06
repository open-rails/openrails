//go:build integration

package critical_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/modules/ledger"
)

// A customer's usage and running charges post at their pricing period's end,
// onto the period's usage invoice; a day's end posts nothing.
func TestPeriodPosting(t *testing.T) {
	t.Run("OR-J25-S45/usage-and-a-running-charge-post-at-the-periods-end-through-it-and-nothing-at-a-days-end", chargeAtPeriodEnd)
	t.Run("OR-J25-S46/a-stop-posts-nothing-until-its-periods-end", stopPostsNothing)
	t.Run("OR-J24-S88/an-invoice-nets-a-periods-volume-fall-against-new-usage", invoiceNetsAFall)
	t.Run("OR-J48-S20/a-posting-in-a-unit-waits-for-the-event-store-then-overdraws-once", unitPostingWithoutStore)
	t.Run("OR-J24-S89/a-periods-end-posts-its-own-usage-and-dates-its-owed-before-its-end", owedInItsPeriod)
	t.Run("OR-J24-S90", func(t *testing.T) {
		t.Run("a-fall-pays-a-later-rise-in-usd", fallPaysRiseOwed)
		t.Run("a-fall-pays-a-later-rise-in-a-unit", fallPaysRise)
	})
}

// calendarMonthsAtMonthEnd prices usage by calendar month and starts at noon
// on the first month's last day a day or more ahead, so nextDay ends the
// period: within a stream's replay horizon of the real clock its stream ids are
// minted by.
func calendarMonthsAtMonthEnd(w *world) {
	calendarMonths(w)
	now := w.clock.Now().UTC()
	end := time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, time.UTC).Add(-12 * time.Hour)
	if end.Before(now.Add(24 * time.Hour)) {
		end = time.Date(now.Year(), now.Month()+2, 1, 0, 0, 0, 0, time.UTC).Add(-12 * time.Hour)
	}
	w.clock.advanceTo(end)
}

// priceMeter prices an event type's property in a currency.
func priceMeter(t *testing.T, client *openrails.Client, key, eventType, property string, currency catalog.Currency, price catalog.RatePrice) {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), client, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: key})
	require.NoError(t, err)
	_, err = setMeterAndPrice(t.Context(), client, key, billing.SetMeterParams{EventType: eventType, ValueProperty: property, Aggregation: catalog.AggregationSum}, billing.CreatePriceParams{Kind: catalog.PriceMetered, ProductID: product.ID, Metered: &catalog.MeteredPrice{MeteredTerms: catalog.MeteredTerms{Pricing: price}}, Currency: currency})
	require.NoError(t, err)
}

func tiersIn(currency catalog.Currency, mode catalog.TierMode, first, rest, upTo int64) catalog.RatePrice {
	return catalog.RatePrice{Model: catalog.ModelTiered, Tiered: &catalog.TieredPrice{Mode: mode,
		Tiers: []catalog.RateTier{{UpTo: ptr(decQty(upTo * catalog.Unit)), UnitAmount: decIn(first, currency)}, {UnitAmount: decIn(rest, currency)}}}}
}

func owedInItsPeriod(t *testing.T) {
	w := newWorld(t, calendarMonthsAtMonthEnd)
	usageMeter(t, w.alpha, 100)
	// An unfunded customer: what posts is owed.
	customer := billing.CustomerID(uuid.New())
	settleUsage(t, w.alpha, newStream(), usageInput(customer, "last-day", 2))
	month, boundary := monthOf(w.clock.Now())
	w.clock.advanceTo(boundary.Add(30 * time.Second))
	settleUsage(t, w.alpha, newStream(), usageInput(customer, "first-minute", 3))
	fleet := quietFleet(t, w)
	w.clock.advanceTo(boundary.Add(time.Minute))
	postDays(t, fleet)
	require.Zero(t, owed(t, w.alpha, customer), "the ended period waits out its grace")
	w.clock.advanceTo(boundary.Add(time.Hour + time.Minute))
	postDays(t, fleet)
	require.EqualValues(t, 200, owed(t, w.alpha, customer), "the ended period posts; the new one's usage waits for its own end")

	type dated struct {
		at     time.Time
		amount int64
	}
	accruals := func() []dated {
		t.Helper()
		schema := pgx.Identifier{w.schema}.Sanitize()
		rows, err := w.pool.Query(t.Context(), "SELECT GREATEST(LEAST(COALESCE(l.period_ends_at - interval '1 microsecond', p.posted_at), p.posted_at), i.period_starts_at) AS at, sum(p.amount)::bigint"+
			" FROM "+schema+".usage_line_postings p JOIN "+schema+".invoice_lines l ON l.merchant_id = p.merchant_id AND l.id = p.line_id"+
			" JOIN "+schema+".invoices i ON i.merchant_id = l.merchant_id AND i.id = l.invoice_id"+
			" WHERE l.customer_id = $1 AND i.origin = 'usage' GROUP BY 1 ORDER BY 1", customer.UUID())
		require.NoError(t, err)
		defer rows.Close()
		var out []dated
		for rows.Next() {
			var d dated
			require.NoError(t, rows.Scan(&d.at, &d.amount))
			d.at = d.at.UTC()
			out = append(out, d)
		}
		require.NoError(t, rows.Err())
		return out
	}
	same(t, []dated{{boundary.Add(-time.Microsecond), 200}}, accruals(), "the period's owed is dated before its end, not at its posting")
	invoices := periodUsageInvoices(t, w.alpha, customer)
	require.Len(t, invoices, 1)
	require.Equal(t, billing.InvoiceOpen, invoices[0].Status)
	require.Equal(t, decUSD(200), invoices[0].Usage.AmountDue)
	require.Equal(t, billing.CollectSendInvoice, invoices[0].Usage.CollectionMethod, "without usage terms nothing is charged")
	require.Empty(t, invoiceLegs(t, w.alpha, customer, "USD", invoices[0].ID), "the wallet paid none of it: the invoice is what is owed")

	// The next period's end posts the usage that waited, dated before that end.
	next := boundary.AddDate(0, 1, 0)
	nextMonth(w)
	postDays(t, fleet)
	require.EqualValues(t, 500, owed(t, w.alpha, customer))
	same(t, []dated{{boundary.Add(-time.Microsecond), 200}, {next.Add(-time.Microsecond), 300}}, accruals(),
		"each period's usage line accrued in its period, where its revenue is read")
	require.Len(t, periodUsageInvoices(t, w.alpha, customer), 2, "one invoice a period")
	require.Equal(t, map[string]int64{month.Format("2006-01") + "|usage_revenue": 200, boundary.Format("2006-01") + "|usage_revenue": 300},
		revenueByMonth(t, w.alpha, time.UTC, month.Format("2006-01-02"), next.AddDate(0, 0, -1).Format("2006-01-02"), "USD"), "usage revenue by the month it accrued in")
}

// fallPaysRise is a fall paying a later rise in a unit a wallet holds: what
// is left of it is credited.
func fallPaysRise(t *testing.T) {
	const currency = "GOLD"
	a := unitWorld(t, calendarMonthsAtMonthEnd)
	w, client, customer := a.world, a.alpha, billing.CustomerID(uuid.MustParse(a.alice.ID))
	// 10 a unit, 5 each once there are more than 10; storage 3 a gigabyte.
	priceMeter(t, client, "compute", "compute", "units", currency, tiersIn(currency, catalog.TierModeVolume, 10, 5, 10))
	priceMeter(t, client, "storage", "storage", "gb", currency, catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: decIn(3, currency), DivideBy: 1}})
	_, err := client.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: currency, Amount: decIn(80, currency), Source: "critical", SourceID: "eighty"}})
	require.NoError(t, err)
	use := func(id, eventType, property string, n int64, at time.Time) billing.UsageEvent {
		return billing.UsageEvent{CustomerID: customer, Invoker: customer.String(), Currency: currency, EventType: eventType,
			Properties: billing.UsageProperties{property: n}, Source: "critical", ID: id, Timestamp: at}
	}
	last := w.clock.Now().UTC()
	stream := newStream()
	settleUsage(t, client, stream, use("eight", "compute", "units", 8, time.Time{}))
	fleet := startFleet(t, w)
	nextDay(w)
	postDays(t, fleet)
	unitBalance(t, client, customer, currency, 0, 0, 0)

	// Four more of the last month's day bring its price to 60, 20 less than
	// billed; the new month's storage costs 15. The new period's posting nets
	// them: the fall pays the rise and 5 is credited, nothing owed.
	w.clock.Advance(10 * time.Hour)
	settleUsage(t, client, stream, use("late", "compute", "units", 4, last.Add(time.Hour)), use("storage", "storage", "gb", 5, time.Time{}))
	nextMonth(w)
	postDays(t, fleet)
	b := unitBalance(t, client, customer, currency, 5, 0, 5)
	require.Zero(t, owedOf(b), "the rise draws the fall, nothing is owed")
	invoices := periodUsageInvoices(t, client, customer)
	require.Len(t, invoices, 2)
	require.Equal(t, decIn(-5, catalog.Currency(currency)), invoices[1].Total)
	require.Equal(t, []int64{5}, invoiceLegs(t, client, customer, currency, invoices[1].ID), "only the net fall moves the balance")
}

// fallPaysRiseOwed is the fall in dollars, with no dollar credit: the first
// period's 80 is owed, the fall pays the new period's rise, and the 5 left
// comes off the issued invoice still due, never a credit.
func fallPaysRiseOwed(t *testing.T) {
	w := newWorld(t, calendarMonthsAtMonthEnd)
	customer := billing.CustomerID(uuid.New())
	// 10 a unit, 5 each once there are more than 10; storage 3 a gigabyte.
	priceMeter(t, w.alpha, "compute", "compute", "units", "USD", tiersIn("USD", catalog.TierModeVolume, 10, 5, 10))
	priceMeter(t, w.alpha, "storage", "storage", "gb", "USD", catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: decUSD(3), DivideBy: 1}})
	use := func(id, eventType, property string, n int64, at time.Time) billing.UsageEvent {
		return billing.UsageEvent{CustomerID: customer, Invoker: customer.String(), Currency: "USD", EventType: eventType,
			Properties: billing.UsageProperties{property: n}, Source: "critical", ID: id, Timestamp: at}
	}
	last := w.clock.Now().UTC()
	stream := newStream()
	settleUsage(t, w.alpha, stream, use("eight", "compute", "units", 8, time.Time{}))
	fleet := startFleet(t, w)
	nextDay(w)
	postDays(t, fleet)
	require.EqualValues(t, 80, owed(t, w.alpha, customer))

	// Four more of the last month's day bring its price to 60, 20 less than
	// billed; the new month's storage costs 15. The fall pays the rise; the
	// 5 left comes off the issued invoice, nothing credited.
	w.clock.Advance(10 * time.Hour)
	settleUsage(t, w.alpha, stream, use("late", "compute", "units", 4, last.Add(time.Hour)), use("storage", "storage", "gb", 5, time.Time{}))
	nextMonth(w)
	postDays(t, fleet)
	invoices := periodUsageInvoices(t, w.alpha, customer)
	require.Len(t, invoices, 2)
	lines := sortedLines(meteredLines(t, invoices[1]))
	require.Len(t, lines, 2)
	require.Equal(t, [2]int64{-20, 15}, [2]int64{lines[0].amount, lines[1].amount})
	require.Equal(t, decUSD(75), invoices[0].Usage.AmountDue, "the 5 left came off the issued invoice")
	require.EqualValues(t, 75, owed(t, w.alpha, customer))
	require.Empty(t, invoiceLegs(t, w.alpha, customer, "USD", invoices[1].ID), "no dollar credit moved")
}

func chargeAtPeriodEnd(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	w := newWorld(t, calendarMonths, func(w *world) {
		m := cfgMerchant(w.cfg, "alpha")
		m.Accounting = &billing.AccountingSettings{Timezone: "America/New_York"}
		setCfgMerchant(&w.cfg, "alpha", m)
	})
	now := w.clock.Now().UTC()
	month, end := monthOf(now)
	if end.Before(now.Add(48 * time.Hour)) {
		month, end = end, end.AddDate(0, 1, 0)
	}
	// 18:00 UTC on the day before the period's last: UTC's midnight and New
	// York's pass before the period ends.
	start := end.Add(-30 * time.Hour)
	utcMidnight := end.Add(-24 * time.Hour)
	local := start.In(ny)
	nyMidnight := time.Date(local.Year(), local.Month(), local.Day()+1, 0, 0, 0, 0, ny)
	require.True(t, nyMidnight.After(utcMidnight) && nyMidnight.Before(end))
	w.clock.advanceTo(start)
	walletMeter(t, w.alpha, 100)
	customer, _ := fundedCustomer(t, w)
	charge, err := w.alpha.UsageSessions().Start(t.Context(), billing.StartUsageSessionParams{Reference: "evening", CustomerID: customer, Currency: walletUnit, RatePerHour: decCredits(20)})
	require.NoError(t, err)
	w.clock.Advance(10 * time.Minute)
	settleUsage(t, w.alpha, newStream(), walletInput(customer, "evening-work", 2))
	require.True(t, usagePendingDue(t, w, customer).Equal(end.Add(UsageGrace)), "due the grace after the period's end")
	fleet := quietFleet(t, w)

	// Neither UTC's midnight nor New York's ends the period: nothing posts.
	for _, midnight := range []time.Time{utcMidnight, nyMidnight} {
		w.clock.advanceTo(midnight.Add(30 * time.Minute))
		postDays(t, fleet)
		require.Equal(t, []int64{1000}, ledgerAmounts(t, w.alpha, customer), "nothing posts at %s", midnight)
		require.Empty(t, periodUsageInvoices(t, w.alpha, customer))
	}
	running, err := w.alpha.UsageSessions().Get(t.Context(), "evening")
	require.NoError(t, err)
	require.Equal(t, decCredits(0), running.PostedAmount)

	// The period's end posts its usage and the charge through it, on the
	// period's invoice, paid from the grant.
	w.clock.advanceTo(end.Add(time.Hour + 3*time.Minute))
	postDays(t, fleet)
	invoices := periodUsageInvoices(t, w.alpha, customer)
	require.Len(t, invoices, 1)
	invoice := invoices[0]
	charged := int64(end.Sub(start)/time.Hour) * 20
	require.Equal(t, billing.InvoicePaid, invoice.Status)
	require.True(t, invoice.Usage.PeriodStartsAt.Equal(month) && invoice.Usage.PeriodEndsAt.Equal(end), "%s to %s", invoice.Usage.PeriodStartsAt, invoice.Usage.PeriodEndsAt)
	require.Equal(t, decCredits(200+charged), invoice.Total)
	same(t, []meteredLine{{meter: "compute", price: computePrice(t, w.alpha), period: month, quantity: 2 * catalog.Unit, amount: 200}}, meteredLines(t, invoice))
	lines := chargeLines(invoice)
	require.Len(t, lines, 1)
	require.Equal(t, charge.ID, *lines[0].Usage.UsageSessionID)
	require.Equal(t, decCredits(charged), lines[0].Amount)
	require.True(t, lines[0].Usage.PeriodStartsAt.Equal(start), "from its start: %s", lines[0].Usage.PeriodStartsAt)
	require.True(t, lines[0].Usage.PeriodEndsAt.Equal(end), "through the period's end: %s", lines[0].Usage.PeriodEndsAt)
	require.Equal(t, []int64{-(200 + charged)}, invoiceLegs(t, w.alpha, customer, walletUnit, invoice.ID), "one spend names the invoice")
	require.Equal(t, []int64{-(200 + charged), 1000}, ledgerAmounts(t, w.alpha, customer))
	running, err = w.alpha.UsageSessions().Get(t.Context(), "evening")
	require.NoError(t, err)
	require.Equal(t, decCredits(charged), running.PostedAmount)
	b, err := invoke[*billing.CreditBalance](t.Context(), w.alpha, "GetCreditBalance", customer, billing.GetCreditBalanceParams{Currency: walletUnit})
	require.NoError(t, err)
	require.Equal(t, [3]int64{1000 - 200 - charged, 21, 1000 - 200 - charged - 21}, [3]int64{parseCredits(t, b.Balance), parseCredits(t, b.AccruedAmount), parseCredits(t, b.AvailableAmount)},
		"the grace hour and three minutes since the period's end accrue: 63 minutes at 20 an hour")
	// It runs on: due the grace after the next period's end.
	next := end.AddDate(0, 1, 0).Add(UsageGrace)
	require.True(t, usagePendingDue(t, w, customer).Equal(next), "due at %s", next)
}

func stopPostsNothing(t *testing.T) {
	w := runningChargeWorld(t)
	customer, _ := fundedCustomer(t, w)
	started := w.clock.Now()
	_, end := monthOf(started)
	_, err := w.alpha.UsageSessions().Start(t.Context(), billing.StartUsageSessionParams{Reference: "quarter-hour", CustomerID: customer, Currency: walletUnit, RatePerHour: decCredits(3600)})
	require.NoError(t, err)
	w.clock.Advance(900 * time.Second)
	stoppedAt := w.clock.Now()
	stopped, err := w.alpha.UsageSessions().Stop(t.Context(), "quarter-hour", billing.StopUsageSessionParams{StoppedAt: ptr(stoppedAt)})
	require.NoError(t, err)
	require.Equal(t, billing.UsageSessionStopped, stopped.Status)
	require.Equal(t, [2]int64{900, 0}, [2]int64{parseCredits(t, stopped.ChargedAmount), parseCredits(t, stopped.PostedAmount)}, "the stop posts nothing")
	accrued := func(balance, accrued, available int64) {
		t.Helper()
		b, err := invoke[*billing.CreditBalance](t.Context(), w.alpha, "GetCreditBalance", customer, billing.GetCreditBalanceParams{Currency: walletUnit})
		require.NoError(t, err)
		require.Equal(t, [3]int64{balance, accrued, available}, [3]int64{parseCredits(t, b.Balance), parseCredits(t, b.AccruedAmount), parseCredits(t, b.AvailableAmount)})
	}
	accrued(1000, 900, 100)
	require.Equal(t, []int64{1000}, ledgerAmounts(t, w.alpha, customer))
	require.Empty(t, periodUsageInvoices(t, w.alpha, customer))
	require.True(t, usagePendingDue(t, w, customer).Equal(end.Add(UsageGrace)), "due the grace after its period's end")

	// The accrual stopped with the charge, and a day's end posts nothing.
	w.clock.Advance(2 * time.Hour)
	fleet := quietFleet(t, w)
	postDays(t, fleet)
	nextDay(w)
	postDays(t, fleet)
	accrued(1000, 900, 100)
	require.Equal(t, []int64{1000}, ledgerAmounts(t, w.alpha, customer))
	require.Empty(t, periodUsageInvoices(t, w.alpha, customer))

	// The period's end posts it, through its stop, once.
	nextMonth(w)
	postDays(t, fleet)
	postDays(t, fleet)
	accrued(100, 0, 100)
	require.Equal(t, []int64{-900, 1000}, ledgerAmounts(t, w.alpha, customer))
	final, err := w.alpha.UsageSessions().Get(t.Context(), "quarter-hour")
	require.NoError(t, err)
	require.Equal(t, [2]int64{900, 900}, [2]int64{parseCredits(t, final.ChargedAmount), parseCredits(t, final.PostedAmount)})
	invoices := periodUsageInvoices(t, w.alpha, customer)
	require.Len(t, invoices, 1)
	require.Equal(t, billing.InvoicePaid, invoices[0].Status)
	require.Empty(t, meteredLines(t, invoices[0]))
	lines := chargeLines(invoices[0])
	require.Len(t, lines, 1)
	require.Equal(t, decCredits(900), lines[0].Amount)
	require.True(t, lines[0].Usage.PeriodStartsAt.Equal(started) && lines[0].Usage.PeriodEndsAt.Equal(stoppedAt), "%+v", lines[0].Usage)
	// The account stays queued, marked checked, until a check a read lag
	// later finds nothing either.
	require.EqualValues(t, 1, queuedCount(t, w, customer))
	w.clock.Advance(ledger.UsageReadLag)
	postDays(t, fleet)
	require.Zero(t, queuedCount(t, w, customer), "nothing is left to post")
}

func invoiceNetsAFall(t *testing.T) {
	w := newWorld(t, calendarMonthsAtMonthEnd)
	// 10 a unit, 5 each once there are more than 10; storage 3 a gigabyte:
	// in the unit the customer's wallet holds.
	priceMeter(t, w.alpha, "compute", "compute", "units", walletUnit, tiersIn(walletUnit, catalog.TierModeVolume, 10, 5, 10))
	priceMeter(t, w.alpha, "storage", "storage", "gb", walletUnit, catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: decCredits(3), DivideBy: 1}})
	customer, _ := fundedCustomer(t, w)
	last := w.clock.Now().UTC()
	october, november := monthOf(last)
	stream := newStream()
	settleUsage(t, w.alpha, stream, walletInput(customer, "eight", 8))
	fleet := quietFleet(t, w)
	nextDay(w)
	postDays(t, fleet)
	walletBalance(t, w.alpha, customer, 920, 0, 920)

	// Four more of the last month's day, reported late, bring its price to
	// 12 at 5: 20 less than billed; the new month's storage costs 30.
	w.clock.Advance(10 * time.Hour)
	late := walletInput(customer, "late", 4)
	late.Timestamp = last.Add(time.Hour)
	storage := billing.UsageEvent{CustomerID: customer, Invoker: customer.String(), Currency: walletUnit, EventType: "storage",
		Properties: billing.UsageProperties{"gb": 10}, Source: "critical", ID: "storage"}
	settleUsage(t, w.alpha, stream, late, storage)
	walletBalance(t, w.alpha, customer, 890, 30, 920)
	nextMonth(w)
	postDays(t, fleet)
	invoices := periodUsageInvoices(t, w.alpha, customer)
	require.Len(t, invoices, 2, "the fall and the new usage are on the new period's invoice")
	second := invoices[1]
	require.True(t, second.Usage.PeriodStartsAt.Equal(november), "%s", second.Usage.PeriodStartsAt)
	lines := sortedLines(meteredLines(t, second))
	require.Len(t, lines, 2)
	require.Equal(t, [2][4]any{{"compute", october, qty("4"), int64(-20)}, {"storage", november, qty("10"), int64(30)}},
		[2][4]any{{lines[0].meter, lines[0].period, lines[0].quantity, lines[0].amount}, {lines[1].meter, lines[1].period, lines[1].quantity, lines[1].amount}})
	require.Equal(t, decCredits(10), second.Total)
	require.Equal(t, billing.InvoicePaid, second.Status)
	// The posting moves the net: the rise less the fall, spent from the grant.
	require.Equal(t, []int64{-10}, invoiceLegs(t, w.alpha, customer, walletUnit, second.ID))
	walletBalance(t, w.alpha, customer, 910, 0, 910)
	// Each period's lines sum to the price of its quantity.
	require.Equal(t, map[string]int64{"compute": 60, "storage": 30}, invoicedByMeter(t, w.alpha, customer))
}

func unitPostingWithoutStore(t *testing.T) {
	var conn *downConn
	a := unitWorld(t, calendarMonthsAtMonthEnd, func(w *world) {
		conn = &downConn{Conn: w.deps.ClickHouse}
		w.deps.ClickHouse = conn
	})
	imageMeter(t, a)
	alice := billing.CustomerID(uuid.MustParse(a.alice.ID))
	_, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: alice, Currency: "GOLD", Amount: decIn(10, "GOLD"), Source: "critical", SourceID: "ten"}})
	require.NoError(t, err)
	used := a.clock.Now()
	useImages(t, a, alice, "five", 5)
	unitBalance(t, a.alpha, alice, "GOLD", -10, 20, 10)

	// The period's end posting reads the store's total: while it is out of
	// reach the posting fails and is retried, then it bills the 20, takes the
	// 10 the grant holds and overdraws the wallet the rest, once.
	conn.down.Store(true)
	fleet := quietFleet(t, a.world)
	nextDay(a.world)
	require.True(t, runPass(t, fleet), "the posting waits for the store")
	require.Empty(t, periodUsageInvoices(t, a.alpha, alice))
	conn.down.Store(false)
	// Usage fails fast until the health probe hears the store again.
	storeAnswers(t, a.world)
	require.False(t, runPass(t, fleet))
	require.False(t, runPass(t, fleet))
	invoices := periodUsageInvoices(t, a.alpha, alice)
	require.Len(t, invoices, 1, "it posts once the store answers, and once")
	require.Equal(t, catalog.Decimal("10"), unitBalance(t, a.alpha, alice, "GOLD", -10, 0, 0).OverdraftAmount, "overdrawn once")
	invoice := invoices[0]
	require.Equal(t, [2]any{decIn(20, "GOLD"), billing.InvoicePaid}, [2]any{invoice.Total, invoice.Status})
	lines := meteredLines(t, invoice)
	require.Len(t, lines, 1)
	require.Equal(t, [2]any{"images", int64(20)}, [2]any{lines[0].meter, lines[0].amount})

	// The usage shows what it cost, by rate card and by invoker.
	require.Equal(t, map[string]int64{"": 20}, usageChargedBetween(t, a, alice, used, a.clock.Now()))
	require.Equal(t, map[string]int64{"image": 20}, usageChargedBetween(t, a, alice, used, a.clock.Now(), "event_type"))
	require.Equal(t, map[string]int64{alice.String(): 20}, usageChargedBetween(t, a, alice, used, a.clock.Now(), "invoker"))
}

// chargeLines are a usage invoice's running charge lines.
func chargeLines(invoice billing.Invoice) []billing.InvoiceLine {
	var out []billing.InvoiceLine
	for _, l := range invoice.Lines {
		if l.Usage != nil && l.Usage.UsageSessionID != nil {
			out = append(out, l)
		}
	}
	return out
}

// invoicedByMeter is what the customer's usage invoices billed per meter.
func invoicedByMeter(t *testing.T, client *openrails.Client, customer billing.CustomerID) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	for _, invoice := range periodUsageInvoices(t, client, customer) {
		for _, l := range meteredLines(t, invoice) {
			out[l.meter] += l.amount
		}
	}
	return out
}

// ledgerAmounts are the customer's wallet movements, newest first.
func ledgerAmounts(t *testing.T, client *openrails.Client, customer billing.CustomerID) []int64 {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.CreditTransaction]](t.Context(), client, "ListCreditTransactions", customer, billing.CreditTransactionListParams{Currency: walletUnit})
	require.NoError(t, err)
	out := make([]int64, 0, len(page.Items))
	for _, item := range page.Items {
		out = append(out, parseCredits(t, item.Amount))
	}
	return out
}

func queuedCount(t *testing.T, w *world, customer billing.CustomerID) int64 {
	t.Helper()
	var n int64
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema, "usage_accounts"}.Sanitize()+" WHERE customer_id = $1 AND post_due_at IS NOT NULL",
		customer.UUID()).Scan(&n))
	return n
}

// usagePendingDue is when the customer's usage next posts: the end of its
// draft's period, or of its oldest pending usage's.
func usagePendingDue(t *testing.T, w *world, customer billing.CustomerID) time.Time {
	t.Helper()
	var due time.Time
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT post_due_at FROM "+pgx.Identifier{w.schema, "usage_accounts"}.Sanitize()+" WHERE customer_id = $1 AND post_due_at IS NOT NULL",
		customer.UUID()).Scan(&due))
	return due.UTC()
}
