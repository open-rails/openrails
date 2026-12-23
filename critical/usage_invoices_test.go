//go:build integration

package critical_test

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

// Usage is billed on one invoice per customer, currency and period: a draft
// while the period runs, issued at its end, paid from the balance by the
// movements that name it, the rest collected as its collection method says.
func TestUsageInvoices(t *testing.T) {
	t.Run("OR-J24-S100/usage-in-a-period-is-billed-once-on-one-invoice-at-its-end-paid-from-the-balance", periodBilledOnce)
	t.Run("OR-J24-S101/a-price-version-change-mid-period-bills-two-lines-at-the-two-prices", priceVersionSplit)
	t.Run("OR-J24-S252/restored-terms-rate-in-activation-order-and-preserve-the-earlier-version", func(t *testing.T) {
		w := newWorld(t, calendarMonths)
		earlyInMonth(w)
		_, first := usageMeter(t, w.alpha, 1_000_000)
		a := computePrice(t, w.alpha)
		customer := billing.CustomerID(uuid.New())
		require.Empty(t, createEvents(t, w.alpha, usageInput(customer, "a-first", 1)).Refused)

		w.clock.Advance(time.Minute)
		second := first
		second.Metered = &catalog.MeteredPrice{Meter: "compute", MeteredTerms: catalog.MeteredTerms{Pricing: catalog.RatePrice{
			Model: catalog.ModelTiered, Tiered: &catalog.TieredPrice{Mode: catalog.TierModeGraduated, Tiers: []catalog.RateTier{
				{UpTo: ptr(catalog.Decimal("2")), UnitAmount: "2"}, {UnitAmount: "10"},
			}},
		}}}
		b, err := w.alpha.Catalog().CreatePrice(t.Context(), second)
		require.NoError(t, err)
		w.clock.advanceTo(*b.EffectiveFrom)
		require.Empty(t, createEvents(t, w.alpha, usageInput(customer, "b", 1)).Refused)

		w.clock.Advance(time.Minute)
		restored, err := w.alpha.Catalog().CreatePrice(t.Context(), first)
		require.NoError(t, err)
		require.NotEqual(t, a, restored.ID)
		earlier, err := w.alpha.Catalog().GetPrice(t.Context(), a)
		require.NoError(t, err)
		same(t, earlier.Metered, restored.Metered)
		sameInstant(t, *b.EffectiveFrom, *earlier.EffectiveUntil)
		w.clock.advanceTo(*restored.EffectiveFrom)
		retried, err := w.alpha.Catalog().CreatePrice(t.Context(), first)
		require.NoError(t, err)
		require.Equal(t, restored.ID, retried.ID)
		require.Empty(t, createEvents(t, w.alpha, usageInput(customer, "a-again", 1)).Refused)

		fleet := quietFleet(t, w)
		nextMonth(w)
		postDays(t, fleet)
		invoices := periodUsageInvoices(t, w.alpha, customer)
		require.Len(t, invoices, 1)
		require.EqualValues(t, 4_000_000, parseUSD(t, invoices[0].Total))
		amounts := map[billing.PriceID]int64{}
		for _, line := range meteredLines(t, invoices[0]) {
			amounts[line.price] += line.amount
		}
		require.Equal(t, map[billing.PriceID]int64{a: 1_000_000, b.ID: 2_000_000, restored.ID: 1_000_000}, amounts)
		postDays(t, fleet)
		require.Len(t, periodUsageInvoices(t, w.alpha, customer), 1)
	})
	t.Run("OR-J24-S102/a-grant-lapsing-mid-period-pays-the-usage-before-it-on-the-periods-invoice", lapseOnTheDraft)
	t.Run("OR-J24-S103", func(t *testing.T) {
		t.Run("a-running-charge-is-a-line-of-the-periods-invoice", runningChargeLine)
		t.Run("what-a-units-grants-cannot-pay-is-its-overdraft-which-the-next-grant-settles", overdraftOnTheLine)
	})
	t.Run("OR-J24-S104/a-volume-tier-crossed-late-is-a-negative-line-on-the-next-invoice", lateFallLine)
	t.Run("OR-J26-S82", func(t *testing.T) {
		t.Run("charge-automatically", func(t *testing.T) { postpaidCollected(t, false) })
		t.Run("send-invoice", func(t *testing.T) { postpaidCollected(t, true) })
	})
}

// periodUsageInvoices are the customer's usage invoices, oldest period first.
func periodUsageInvoices(t *testing.T, client *openrails.Client, customer billing.CustomerID) []billing.Invoice {
	t.Helper()
	rows, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), client, "ListInvoices", billing.InvoiceListParams{CustomerID: customer, Origin: billing.InvoiceOriginUsage})
	require.NoError(t, err)
	for _, o := range rows.Items {
		require.NotNil(t, o.Usage)
	}
	slices.SortFunc(rows.Items, func(x, y billing.Invoice) int { return x.Usage.PeriodStartsAt.Compare(y.Usage.PeriodStartsAt) })
	return rows.Items
}

// meteredLine is what a usage invoice's metered line says: its meter, price
// version, pricing period's start, quantity and amount.
type meteredLine struct {
	meter    string
	price    billing.PriceID
	period   time.Time
	quantity int64
	amount   int64
}

func meteredLines(t *testing.T, invoice billing.Invoice) []meteredLine {
	t.Helper()
	var out []meteredLine
	for _, l := range invoice.Lines {
		if l.Usage == nil || l.Usage.MeterKey == nil {
			continue
		}
		require.NotNil(t, l.PriceID, "a metered line names its price version")
		require.NotNil(t, l.Usage.Quantity)
		out = append(out, meteredLine{meter: *l.Usage.MeterKey, price: *l.PriceID, period: l.Usage.PeriodStartsAt.UTC(), quantity: parseQty(t, *l.Usage.Quantity),
			amount: parseDec(t, l.Amount, knownScale(string(invoice.Currency)))})
	}
	return out
}

// invoicePaidAmount is the amount the invoice's invoice.paid event states.
func invoicePaidAmount(t *testing.T, client *openrails.Client, invoice billing.InvoiceID) int64 {
	t.Helper()
	page, err := invoke[*billing.EventPage](t.Context(), client, "ListEvents", billing.EventListParams{Types: []string{string(billing.HostEventInvoicePaid)}, Limit: 100})
	require.NoError(t, err)
	for _, e := range page.Data {
		var data billing.InvoiceHostEvent
		require.NoError(t, json.Unmarshal(e.Data, &data))
		if data.InvoiceID == invoice {
			return parseDec(t, data.Amount, decScale(t, client, string(data.Currency)))
		}
	}
	t.Fatalf("no invoice.paid for %s", invoice)
	return 0
}

// invoiceLegs are the customer's balance movements in currency that name the
// invoice, by amount.
func invoiceLegs(t *testing.T, client *openrails.Client, customer billing.CustomerID, currency catalog.Currency, invoice billing.InvoiceID) []int64 {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.CreditTransaction]](t.Context(), client, "ListCreditTransactions", customer, billing.CreditTransactionListParams{Currency: currency})
	require.NoError(t, err)
	var out []int64
	for _, item := range page.Items {
		if item.InvoiceID != nil && *item.InvoiceID == invoice {
			out = append(out, parseDec(t, item.Amount, decScale(t, client, string(currency))))
		}
	}
	return out
}

// computePrice is the compute meter's price in force.
func computePrice(t *testing.T, client *openrails.Client) billing.PriceID {
	t.Helper()
	meter, err := invoke[*billing.Meter](t.Context(), client, "GetMeter", "compute")
	require.NoError(t, err)
	require.NotNil(t, meter.PriceID)
	return *meter.PriceID
}

// monthOf is the calendar month at falls in.
func monthOf(at time.Time) (time.Time, time.Time) {
	at = at.UTC()
	start := time.Date(at.Year(), at.Month(), 1, 0, 0, 0, 0, time.UTC)
	return start, start.AddDate(0, 1, 0)
}

func periodBilledOnce(t *testing.T) {
	w := newWorld(t, calendarMonthsAtMonthEnd)
	walletMeter(t, w.alpha, 100)
	price := computePrice(t, w.alpha)
	customer, grant := fundedCustomer(t, w)
	month, end := monthOf(w.clock.Now())
	stream := newStream()
	settleUsage(t, w.alpha, stream, walletInput(customer, "noon", 2))
	w.clock.Advance(time.Hour)
	settleUsage(t, w.alpha, stream, walletInput(customer, "one", 3))
	fleet := quietFleet(t, w)

	// The period runs: a pass posts nothing and bills nothing.
	postDays(t, fleet)
	require.Empty(t, periodUsageInvoices(t, w.alpha, customer), "nothing is billed before the period ends")
	walletBalance(t, w.alpha, customer, 500, 500, 1000)

	// Its end posts the period once, on one invoice the balance paid.
	nextDay(w)
	postDays(t, fleet)
	postDays(t, fleet)
	invoices := periodUsageInvoices(t, w.alpha, customer)
	require.Len(t, invoices, 1, "one invoice for the period")
	invoice := invoices[0]
	require.Equal(t, billing.InvoicePaid, invoice.Status)
	require.NotNil(t, invoice.Number)
	require.Equal(t, decCredits(500), invoice.Total)
	require.Equal(t, [2]catalog.Decimal{decCredits(500), decCredits(0)}, [2]catalog.Decimal{invoice.Usage.AmountPaid, invoice.Usage.AmountDue})
	require.True(t, invoice.Usage.PeriodStartsAt.Equal(month) && invoice.Usage.PeriodEndsAt.Equal(end), "the calendar month: %s to %s", invoice.Usage.PeriodStartsAt, invoice.Usage.PeriodEndsAt)
	same(t, []meteredLine{{meter: "compute", price: price, period: month, quantity: qty("5"), amount: 500}}, meteredLines(t, invoice))
	require.Equal(t, []int64{-500}, invoiceLegs(t, w.alpha, customer, walletUnit, invoice.ID), "the grant it drew names the invoice")
	g, err := invoke[*billing.CreditGrant](t.Context(), w.alpha, "GetCreditGrant", grant.ID)
	require.NoError(t, err)
	require.Equal(t, decCredits(500), g.SpentAmount)
	walletBalance(t, w.alpha, customer, 500, 0, 500)
}

func priceVersionSplit(t *testing.T) {
	w := newWorld(t, calendarMonthsAtMonthEnd)
	walletMeter(t, w.alpha, 100)
	first := computePrice(t, w.alpha)
	customer, _ := fundedCustomer(t, w)
	month, _ := monthOf(w.clock.Now())
	stream := newStream()
	settleUsage(t, w.alpha, stream, walletInput(customer, "before", 2))

	// A new version from the withdrawal: 150 a unit. The usage before stays at 100.
	w.clock.Advance(time.Hour)
	old, err := invoke[*billing.Price](t.Context(), w.alpha, "GetPrice", first)
	require.NoError(t, err)
	withdrawn, err := invoke[*billing.Price](t.Context(), w.alpha, "UpdatePrice", first, billing.UpdatePriceParams{Archived: catalog.Value(true), ExpectedRevision: &old.Revision})
	require.NoError(t, err)
	w.clock.Advance(time.Second)
	next, err := invoke[*billing.Price](t.Context(), w.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: old.ProductID, Key: "compute", Kind: catalog.PriceMetered, Currency: walletUnit,
		Metered: &catalog.MeteredPrice{Meter: "compute", MeteredTerms: catalog.MeteredTerms{Pricing: catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: decCredits(150), DivideBy: 1}}}}})
	require.NoError(t, err)
	require.NotEqual(t, first, next.ID)
	require.NotNil(t, withdrawn.EffectiveUntil)
	require.NotNil(t, next.EffectiveFrom)
	sameInstant(t, *withdrawn.EffectiveUntil, *next.EffectiveFrom)
	w.clock.advanceTo(*next.EffectiveFrom)
	settleUsage(t, w.alpha, stream, walletInput(customer, "after", 3))

	fleet := quietFleet(t, w)
	nextDay(w)
	postDays(t, fleet)
	invoices := periodUsageInvoices(t, w.alpha, customer)
	require.Len(t, invoices, 1)
	same(t, []meteredLine{{meter: "compute", price: first, period: month, quantity: qty("2"), amount: 200},
		{meter: "compute", price: next.ID, period: month, quantity: qty("3"), amount: 450}}, sortedLines(meteredLines(t, invoices[0])),
		"each version bills the usage it was in force for")
	require.Equal(t, decCredits(650), invoices[0].Total)
}

// sortedLines orders lines by amount, a stable order for the assertions.
func sortedLines(lines []meteredLine) []meteredLine {
	slices.SortFunc(lines, func(a, b meteredLine) int { return int(a.amount - b.amount) })
	return lines
}

func lapseOnTheDraft(t *testing.T) {
	w := newWorld(t, calendarMonthsAtMonthEnd)
	walletMeter(t, w.alpha, 1)
	customer, lasting := fundedCustomer(t, w)
	lapse := w.clock.Now().UTC().Add(time.Hour).Truncate(time.Second)
	grants, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(100),
		Source: "critical", SourceID: "lapsing", ExpiresAt: &lapse}})
	require.NoError(t, err)
	lapsing := grants[0]
	w.clock.advanceTo(lapse.Add(30 * time.Minute))
	before := walletInput(customer, "before", 60)
	before.Timestamp = lapse.Add(-30 * time.Minute)
	after := walletInput(customer, "after", 25)
	after.Timestamp = lapse.Add(10 * time.Minute)
	settleUsage(t, w.alpha, newStream(), before, after)

	// The lapse posts what came before it into the period's draft, drawing
	// the lapsing grant; the rest of the grant expires.
	fleet := quietFleet(t, w)
	require.False(t, runPass(t, fleet))
	eventually(t, func() bool { return grantExpired(t, w.alpha, lapsing.ID) > 0 }, 15*time.Second, 50*time.Millisecond)
	g, err := invoke[*billing.CreditGrant](t.Context(), w.alpha, "GetCreditGrant", lapsing.ID)
	require.NoError(t, err)
	require.Equal(t, [2]int64{60, 40}, [2]int64{parseCredits(t, g.SpentAmount), parseCredits(t, g.ExpiredAmount)}, "the grant paid the usage before its lapse")
	drafts := periodUsageInvoices(t, w.alpha, customer)
	require.Len(t, drafts, 1)
	draft := drafts[0]
	require.Equal(t, billing.InvoiceDraft, draft.Status, "the period runs")
	require.Nil(t, draft.Number)
	require.Equal(t, [2]int64{60, 60}, [2]int64{parseCredits(t, draft.Total), parseCredits(t, draft.Usage.AmountPaid)})
	require.Equal(t, []int64{-60}, invoiceLegs(t, w.alpha, customer, walletUnit, draft.ID))

	// The period's end bills the rest on the same invoice, from the grant left.
	nextDay(w)
	require.False(t, runPass(t, fleet))
	invoices := periodUsageInvoices(t, w.alpha, customer)
	require.Len(t, invoices, 1, "the draft is the period's one invoice")
	invoice := invoices[0]
	require.Equal(t, draft.ID, invoice.ID)
	require.Equal(t, billing.InvoicePaid, invoice.Status)
	require.Equal(t, decCredits(85), invoice.Total)
	lines := meteredLines(t, invoice)
	require.Len(t, lines, 1, "the line grew")
	require.Equal(t, [2]int64{qty("85"), 85}, [2]int64{lines[0].quantity, lines[0].amount})
	require.ElementsMatch(t, []int64{-60, -25}, invoiceLegs(t, w.alpha, customer, walletUnit, invoice.ID))
	g, err = invoke[*billing.CreditGrant](t.Context(), w.alpha, "GetCreditGrant", lasting.ID)
	require.NoError(t, err)
	require.Equal(t, decCredits(25), g.SpentAmount, "what came after the lapse drew the grant that lasts")
}

func runningChargeLine(t *testing.T) {
	w := newWorld(t, calendarMonthsAtMonthEnd)
	walletMeter(t, w.alpha, 100)
	customer, _ := fundedCustomer(t, w)
	month, end := monthOf(w.clock.Now())
	started := w.clock.Now().UTC()
	charge, err := w.alpha.UsageSessions().Start(t.Context(), billing.StartUsageSessionParams{Reference: "evening", CustomerID: customer, Currency: walletUnit, RatePerHour: decCredits(60)})
	require.NoError(t, err)
	settleUsage(t, w.alpha, newStream(), walletInput(customer, "work", 2))
	fleet := startFleet(t, w)
	nextDay(w)
	postDays(t, fleet)

	invoices := periodUsageInvoices(t, w.alpha, customer)
	require.Len(t, invoices, 1)
	invoice := invoices[0]
	charged := int64(end.Sub(started)/time.Hour) * 60
	same(t, []meteredLine{{meter: "compute", price: computePrice(t, w.alpha), period: month, quantity: qty("2"), amount: 200}}, meteredLines(t, invoice))
	var line *billing.InvoiceLine
	for i, l := range invoice.Lines {
		if l.Usage != nil && l.Usage.UsageSessionID != nil {
			line = &invoice.Lines[i]
		}
	}
	require.NotNil(t, line, "the running charge is a line")
	require.Equal(t, charge.ID, *line.Usage.UsageSessionID)
	require.Equal(t, decCredits(charged), line.Amount)
	require.True(t, line.Usage.PeriodStartsAt.Equal(started) && line.Usage.PeriodEndsAt.Equal(end), "from its start through the period's end: %s to %s",
		line.Usage.PeriodStartsAt, line.Usage.PeriodEndsAt)
	require.Equal(t, decCredits(200+charged), invoice.Total)
	require.Equal(t, billing.InvoicePaid, invoice.Status)
	running, err := w.alpha.UsageSessions().Get(t.Context(), "evening")
	require.NoError(t, err)
	require.Equal(t, decCredits(charged), running.PostedAmount)
}

// Alice holds 10 GOLD and uses 5 images at 4: the posting bills the 20 in
// full, her grant pays 10 and the other 10 are her wallet's overdraft, owed
// nowhere. Her next grant settles it first.
func overdraftOnTheLine(t *testing.T) {
	a := unitWorld(t, calendarMonthsAtMonthEnd)
	imageMeter(t, a)
	alice := billing.CustomerID(uuid.MustParse(a.alice.ID))
	_, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: alice, Currency: "GOLD", Amount: "10", Source: "critical", SourceID: "ten"}})
	require.NoError(t, err)
	useImages(t, a, alice, "five", 5)
	fleet := quietFleet(t, a.world)
	nextDay(a.world)
	require.False(t, runPass(t, fleet))

	invoices := periodUsageInvoices(t, a.alpha, alice)
	require.Len(t, invoices, 1)
	invoice := invoices[0]
	require.Equal(t, catalog.Currency("GOLD"), invoice.Currency)
	lines := meteredLines(t, invoice)
	require.Len(t, lines, 1)
	require.Equal(t, [2]any{"images", int64(20)}, [2]any{lines[0].meter, lines[0].amount}, "20 GOLD of images")
	require.Equal(t, catalog.Decimal("20"), invoice.Total, "the total is the usage, in full")
	require.Equal(t, billing.InvoicePaid, invoice.Status)
	require.Equal(t, []int64{-10}, invoiceLegs(t, a.alpha, alice, "GOLD", invoice.ID), "the grant paid 10")
	b := unitBalance(t, a.alpha, alice, "GOLD", -10, 0, 0)
	require.Equal(t, catalog.Decimal("10"), b.OverdraftAmount, "the other 10 are the overdraft")

	_, err = a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: alice, Currency: "GOLD", Amount: "15", Source: "critical", SourceID: "fifteen"}})
	require.NoError(t, err)
	b = unitBalance(t, a.alpha, alice, "GOLD", 5, 0, 5)
	require.Equal(t, catalog.Decimal("0"), b.OverdraftAmount, "the next grant settled it")
	booksAudited(t, a.world)
}

func lateFallLine(t *testing.T) {
	w := newWorld(t, calendarMonthsAtMonthEnd)
	// 10 a unit, 5 each once there are more than 10; storage 3 a gigabyte:
	// in the unit the customer's wallet holds, which a net fall credits.
	priceMeter(t, w.alpha, "compute", "compute", "units", walletUnit, tiers(catalog.TierModeVolume, 10, 5, 10))
	priceMeter(t, w.alpha, "storage", "storage", "gb", walletUnit, catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: decCredits(3), DivideBy: 1}})
	customer, _ := fundedCustomer(t, w)
	last := w.clock.Now().UTC()
	october, november := monthOf(last)
	stream := newStream()
	settleUsage(t, w.alpha, stream, walletInput(customer, "eight", 8))
	fleet := quietFleet(t, w)
	nextDay(w)
	postDays(t, fleet)
	first := periodUsageInvoices(t, w.alpha, customer)
	require.Len(t, first, 1)
	require.Equal(t, [2]int64{8 * catalog.Unit, 80}, [2]int64{meteredLines(t, first[0])[0].quantity, parseCredits(t, first[0].Total)})

	// Four more of October, reported late, bring its price to 12 at 5: 20
	// less than billed. November's storage costs 15.
	w.clock.Advance(10 * time.Hour)
	late := walletInput(customer, "late", 4)
	late.Timestamp = last.Add(time.Hour)
	storage := billing.UsageEvent{CustomerID: customer, Invoker: customer.String(), Currency: walletUnit, EventType: "storage",
		Properties: billing.UsageProperties{"gb": 5}, Source: "critical", ID: "storage"}
	settleUsage(t, w.alpha, stream, late, storage)
	nextMonth(w)
	postDays(t, fleet)

	invoices := periodUsageInvoices(t, w.alpha, customer)
	require.Len(t, invoices, 2)
	second := invoices[1]
	require.True(t, second.Usage.PeriodStartsAt.Equal(november), "the next period's invoice: %s", second.Usage.PeriodStartsAt)
	lines := sortedLines(meteredLines(t, second))
	require.Len(t, lines, 2)
	require.Equal(t, [4]any{"compute", october, qty("4"), int64(-20)}, [4]any{lines[0].meter, lines[0].period, lines[0].quantity, lines[0].amount},
		"October's late usage is a negative line naming its own period")
	require.Equal(t, [4]any{"storage", november, 5 * catalog.Unit, int64(15)}, [4]any{lines[1].meter, lines[1].period, lines[1].quantity, lines[1].amount})
	require.Equal(t, decCredits(-5), second.Total, "the fall exceeds the rise")
	require.Equal(t, billing.InvoicePaid, second.Status, "nothing is due")
	require.Equal(t, int64(-5), invoicePaidAmount(t, w.alpha, second.ID), "invoice.paid tells the host the credit")
	require.Equal(t, []int64{5}, invoiceLegs(t, w.alpha, customer, walletUnit, second.ID), "the net fall is credited")
	walletBalance(t, w.alpha, customer, 925, 0, 925)
}

func postpaidCollected(t *testing.T, manual bool) {
	a, p, customer := usageBillingWorld(t, manual)
	bill := billDate(a.clock.Now())
	oneUsage(t, a.alpha, usageInput(customer, "work", 2))
	fleet := startFleet(t, a.world)

	// The period ends on the 25th: its invoice is issued with what the usage
	// left owed due.
	nextDay(a.world)
	postDays(t, fleet)
	invoices := periodUsageInvoices(t, a.alpha, customer)
	require.Len(t, invoices, 1)
	invoice := invoices[0]
	require.Equal(t, billing.InvoiceOpen, invoice.Status)
	require.Equal(t, decUSD(20_000_000), invoice.Usage.AmountDue)
	same(t, []meteredLine{{meter: "compute", price: computePrice(t, a.alpha), period: bill.AddDate(0, -1, 0), quantity: 2 * catalog.Unit, amount: 20_000_000}},
		meteredLines(t, invoice))
	require.True(t, invoice.Usage.PeriodEndsAt.Equal(bill), "the period ends on the bill date: %s", invoice.Usage.PeriodEndsAt)
	require.Empty(t, invoiceLegs(t, a.alpha, customer, "USD", invoice.ID), "no dollar credit: the invoice is what is owed")

	runUsageDue(t, fleet)
	if manual {
		require.Equal(t, billing.CollectSendInvoice, invoice.Usage.CollectionMethod)
		require.Nil(t, invoice.Usage.NextCollectionAttemptAt, "never charged")
		p.money(t, 0, 0)
		require.Equal(t, billing.InvoiceOpen, periodUsageInvoices(t, a.alpha, customer)[0].Status, "the customer remits")
		return
	}
	require.Equal(t, billing.CollectChargeAutomatically, invoice.Usage.CollectionMethod)
	eventually(t, func() bool {
		return periodUsageInvoices(t, a.alpha, customer)[0].Status == billing.InvoicePaid
	}, 15*time.Second, 20*time.Millisecond)
	p.money(t, 1, 2000)
	require.Zero(t, owed(t, a.alpha, customer))
}
