//go:build integration

package critical_test

import (
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/incidents"
)

// A period whose price fell gives back what paid its lines: the credit that
// paid them comes back as credit, the cash that paid them comes off what is
// due or is refunded, never one for the other, however the falls of several
// periods meet in one posting.
func TestCreditFalls(t *testing.T) {
	t.Run("OR-J24-S241/a-fall-credit-paid-comes-back-as-credit-and-a-fall-of-cash-still-due-comes-off-its-own-invoice", func(t *testing.T) { twoPeriodFalls(t, false) })
	t.Run("OR-J24-S242/a-fall-paid-in-cash-is-refunded-never-given-back-as-credit-a-later-period-drew", func(t *testing.T) { twoPeriodFalls(t, true) })
	t.Run("OR-J24-S243/what-a-lapsed-grant-paid-of-a-fall-is-recorded-once-and-the-cash-share-of-each-fall-is-refunded", lapsedCreditFalls)
	t.Run("OR-J24-S244/an-earlier-releases-line-of-units-bought-on-account-is-no-usage-revenue", unitsOnAccountLineEarnsNothing)
	t.Run("OR-J24-S248/a-unit-falls-lapsed-share-never-nets-against-the-same-postings-rises", unitLapsedFallNeverNetsAgainstRises)
}

// fallWorld is alice on dollar usage terms billed on the 25th with a $1,000
// line, invoiced to her, and compute at $10 a unit up to 10, $5 each beyond.
func fallWorld(t *testing.T) (*authorityWorld, billing.CustomerID) {
	t.Helper()
	a, _, customer := usageBillingAccount(t, true, func(w *world) {
		m := cfgMerchant(w.cfg, "alpha")
		terms := *m.UsageBilling
		terms.Currencies = append([]billing.UsageBillingCurrency(nil), terms.Currencies...)
		terms.Currencies[0].CreditLimit = money("1000 USD")
		m.UsageBilling = &terms
		setCfgMerchant(&w.cfg, "alpha", m)
	})
	pricedMeter(t, a.alpha, tiersIn("USD", catalog.TierModeVolume, 10_000_000, 5_000_000, 10))
	return a, customer
}

// January's 8 units bill $80 in cash, on its invoice. $100 of free credit
// pays February's 8 units, $80. Four more units of each month arrive late,
// in March: each month's 12 units cost $60, $20 less than billed, and both
// falls post together at March's end. February's $20 comes back as credit.
// January's $20 was cash: unpaid, it comes off January's own invoice; paid,
// it is refunded (a remittance: an item for staff), never given back as the
// credit February drew. Free credit given back earns nothing and holds no
// money, and the receivable's history reconciles.
func twoPeriodFalls(t *testing.T, paid bool) {
	a, customer := fallWorld(t)
	w := a.world
	start := w.clock.Now()
	fleet := quietFleet(t, w)
	bill := func() {
		t.Helper()
		toBillDate(w)
		runUsageDue(t, fleet)
	}
	january := w.clock.Now()
	settleUsage(t, a.alpha, streamMintedAt(w.clock.Now()), usageInput(customer, "january", 8))
	bill()
	first := oneUsageInvoice(t, a, customer)
	require.Equal(t, money("80 USD"), first.Usage.AmountDue, "no credit paid January")
	if paid {
		remit(t, a, first.ID, amount("80 USD"), "january-paid")
	}

	_, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: "USD", Amount: money("100 USD"), Source: "critical", SourceID: "falls-credit"}})
	require.NoError(t, err)
	w.clock.Advance(time.Hour)
	february := w.clock.Now()
	settleUsage(t, a.alpha, streamMintedAt(w.clock.Now()), usageInput(customer, "february", 8))
	bill()
	balance(t, a.alpha, customer, amount("20 USD"), 0, amount("20 USD"))

	for _, late := range []struct {
		id string
		at time.Time
	}{{"january-late", january}, {"february-late", february}} {
		e := usageInput(customer, late.id, 4)
		e.Timestamp = late.at
		settleUsage(t, a.alpha, streamMintedAt(w.clock.Now()), e)
	}
	bill()

	balance(t, a.alpha, customer, amount("40 USD"), 0, amount("40 USD"))
	kept := grants(t, a.alpha, customer, "USD")
	require.Len(t, kept, 2)
	require.Equal(t, [2]catalog.Decimal{"100", "20"}, [2]catalog.Decimal{kept[0].Amount, kept[1].Amount}, "February's $20 came back as credit")
	after, err := a.alpha.Invoices().Get(t.Context(), first.ID)
	require.NoError(t, err)
	if paid {
		require.Equal(t, money("80 USD"), after.Total, "a paid invoice keeps its total: its cash is refunded")
		owedIsReceivable(t, a, customer, 0)
		require.EqualValues(t, amount("20 USD"), refundsForStaff(t, a), "January's $20 is refunded the way it was paid")
	} else {
		require.Equal(t, [2]catalog.Decimal{"60", "60"}, [2]catalog.Decimal{after.Total, after.Usage.AmountDue}, "January's fall comes off January's cash due, February's does not")
		owedIsReceivable(t, a, customer, amount("60 USD"))
		require.Zero(t, refundsForStaff(t, a))
	}
	require.Zero(t, held(t, a.alpha, "usage_receivable", "USD", instants(start.Add(-2*time.Hour), start.Add(-time.Hour))), "the receivable's history reconciles to nothing before any usage")
	require.EqualValues(t, amount("60 USD"), netRevenueIn(t, a.alpha, window(w), "USD"), "January's $60 in cash; February's free credit earns nothing, nor its fall")
	require.Zero(t, held(t, a.alpha, "deferred_revenue_credit", "USD", window(w)), "free credit given back holds no money")
	booksAudited(t, w)
}

// January's 8 units bill $80: $50 of credit lapsing in February pays the
// first, $30 is owed and remitted. The credit lapses. Late January usage
// brings 12 units to $60 ($20 less), then 21 units to $42 ($18 less), each
// billed at once. Each fall splits as January was paid, 5/8 credit: the
// credit share comes back not at all, recorded once against the lapsed
// grant so the next fall cannot take it again; the cash share, $7.50 then
// $6.75, is refunded (a remittance: an item for staff).
func lapsedCreditFalls(t *testing.T) {
	a, _, customer := usageBillingAccount(t, true, func(w *world) {
		m := cfgMerchant(w.cfg, "alpha")
		terms := *m.UsageBilling
		terms.Currencies = append([]billing.UsageBillingCurrency(nil), terms.Currencies...)
		terms.Currencies[0].CreditLimit = money("1000 USD")
		m.UsageBilling = &terms
		setCfgMerchant(&w.cfg, "alpha", m)
	})
	w := a.world
	ten, twenty := decQty(10*catalog.Unit), decQty(20*catalog.Unit)
	pricedMeter(t, a.alpha, catalog.RatePrice{Model: catalog.ModelTiered, Tiered: &catalog.TieredPrice{Mode: catalog.TierModeVolume,
		Tiers: []catalog.RateTier{{UpTo: &ten, UnitAmount: decUSD(10_000_000)}, {UpTo: &twenty, UnitAmount: decUSD(5_000_000)}, {UnitAmount: decUSD(2_000_000)}}}})
	january := w.clock.Now()
	lapse := billDate(january).Add(48 * time.Hour)
	_, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: "USD", Amount: money("50 USD"),
		Source: "critical", SourceID: "lapsing-credit", ExpiresAt: &lapse}})
	require.NoError(t, err)
	settleUsage(t, a.alpha, streamMintedAt(w.clock.Now()), usageInput(customer, "january", 8))
	fleet := quietFleet(t, w)
	toBillDate(w)
	runUsageDue(t, fleet)
	first := oneUsageInvoice(t, a, customer)
	require.Equal(t, money("80 USD"), first.Total)
	require.Equal(t, money("30 USD"), first.Usage.AmountDue, "the credit paid $50")
	remit(t, a, first.ID, amount("30 USD"), "january-cash")

	w.clock.advanceTo(lapse.Add(time.Hour))
	for i, units := range []int64{4, 9} {
		e := usageInput(customer, fmt.Sprintf("late-%d", i), units)
		e.Timestamp = january
		settleUsage(t, a.alpha, streamMintedAt(w.clock.Now()), e)
		billNow(t, w, customer, "USD")
		w.clock.Advance(time.Hour)
	}

	back := givenBackTo(t, w, customer)
	require.Len(t, back, 2, "one record per fall")
	for i, want := range []int64{amount("12.5 USD"), amount("11.25 USD")} {
		require.Equal(t, [2]int64{want, 0}, [2]int64{back[i].amount, back[i].remaining}, "the credit share, lapsed")
		require.NotNil(t, back[i].expiresAt)
		require.True(t, back[i].expiresAt.Equal(lapse), "lapsed with its grant: %s", back[i].expiresAt)
	}
	balance(t, a.alpha, customer, 0, 0, 0)
	require.EqualValues(t, amount("14.25 USD"), refundsForStaff(t, a), "$7.50 and $6.75: the cash share of each fall")
	owedIsReceivable(t, a, customer, 0)
	booksAudited(t, w)
}

// v0.290.0 billed a merchant's units a customer bought on account as a
// units:<unit> line of a dollar usage invoice; the grant those units are
// earns as it is spent. Such a line, still on an invoice, is no usage
// revenue at face: $30 of usage is $30, not $40.
func unitsOnAccountLineEarnsNothing(t *testing.T) {
	a, customer := fallWorld(t)
	w := a.world
	settleUsage(t, a.alpha, streamMintedAt(w.clock.Now()), usageInput(customer, "work", 3))
	fleet := quietFleet(t, w)
	toBillDate(w)
	runUsageDue(t, fleet)
	invoice := oneUsageInvoice(t, a, customer)
	require.Equal(t, money("30 USD"), invoice.Total)

	ctx, merchantID, bought := t.Context(), w.alpha.MerchantID().UUID(), amount("10 USD")
	var line uuid.UUID
	require.NoError(t, w.pool.QueryRow(ctx, "INSERT INTO "+booksTable(w, "invoice_lines")+
		" (merchant_id, invoice_id, customer_id, position, description, unit_amount, amount, source, created_at)"+
		" SELECT $1, $2, $3, max(position) + 1, 'units:CREDITS', $4, $4, 'units:CREDITS', $5 FROM "+booksTable(w, "invoice_lines")+
		" WHERE merchant_id = $1 AND invoice_id = $2 RETURNING id", merchantID, invoice.ID.UUID(), customer.UUID(), bought, w.clock.Now()).Scan(&line))
	// Simulate a finalized usage invoice from an earlier release that included a
	// units-bought-on-account line before finalized invoice totals became immutable.
	tx, err := w.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	invoicesTable := booksTable(w, "invoices")
	_, err = tx.Exec(ctx, "ALTER TABLE "+invoicesTable+" DISABLE TRIGGER guard_finalized_invoice_facts")
	require.NoError(t, err)
	for _, statement := range []struct {
		sql  string
		args []any
	}{
		{"INSERT INTO " + booksTable(w, "usage_line_postings") + " (merchant_id, line_id, amount, posted_at) VALUES ($1, $2, $3, $4)", []any{merchantID, line, bought, w.clock.Now()}},
		{"UPDATE " + invoicesTable + " SET subtotal = subtotal + $3, total = total + $3 WHERE merchant_id = $1 AND id = $2", []any{merchantID, invoice.ID.UUID(), bought}},
		{"UPDATE " + booksTable(w, "receivables") + " SET amount_due = amount_due + $3 WHERE merchant_id = $1 AND customer_id = $2 AND currency = 'USD'", []any{merchantID, customer.UUID(), bought}},
	} {
		_, err := tx.Exec(ctx, statement.sql, statement.args...)
		require.NoError(t, err)
	}
	_, err = tx.Exec(ctx, "ALTER TABLE "+invoicesTable+" ENABLE TRIGGER guard_finalized_invoice_facts")
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))

	owedIsReceivable(t, a, customer, amount("40 USD"))
	require.EqualValues(t, amount("30 USD"), revenueIn(t, a.alpha, window(w), "USD")["usage_revenue"], "the units' line is the grant they are, not usage")
	booksAudited(t, w)
}

// In a merchant's unit, a price fall plans what paid the fallen period before
// netting against the same posting's rises: only live credit (and the fallen
// period's own unpaid overdraft share) nets or reduces overdraft; what a
// lapsed grant paid never revives against new rises or overdraft and is
// recorded lapsed once.
func unitLapsedFallNeverNetsAgainstRises(t *testing.T) {
	const threeTier = `schema_version: 1
meters:
  compute: {event_type: compute, value_property: units, aggregation: sum}
products:
  compute:
    display_name: Compute
    prices:
      units: {kind: metered, currency: CREDITS, metered: {meter: compute, pricing: {model: tiered, tiered: {mode: volume, tiers: [{up_to: '10', unit_amount: '10 CREDITS'}, {up_to: '20', unit_amount: '5 CREDITS'}, {unit_amount: '2 CREDITS'}]}}}}
`
	w, _ := creditsWorld(t, threeTier)
	fleet := quietFleet(t, w)
	first := w.clock.Now()
	monthEnd := time.Date(first.Year(), first.Month()+1, 1, 0, 0, 0, 0, time.UTC)
	lapse := monthEnd.Add(48 * time.Hour)
	promo := func(c billing.CustomerID, id string, amount int64) {
		t.Helper()
		_, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: c, Currency: walletUnit, Amount: decCredits(amount),
			Source: "critical", SourceID: id, ExpiresAt: &lapse}})
		require.NoError(t, err)
	}

	lapsed, smallerRise, mixed, overdrawn, otherOverdraft := creditCustomer(), creditCustomer(), creditCustomer(), creditCustomer(), creditCustomer()
	promo(lapsed, "s248-lapsed", 100*credit)
	promo(smallerRise, "s248-smaller", 100*credit)
	promo(mixed, "s248-mixed-lapsed", 50*credit)
	paidPack(t, w, mixed, "s248-mixed-live")
	promo(overdrawn, "s248-overdrawn", 50*credit)
	promo(otherOverdraft, "s248-other-overdraft", 100*credit)

	for _, c := range []billing.CustomerID{lapsed, smallerRise, mixed, overdrawn, otherOverdraft} {
		settleUsage(t, w.alpha, streamMintedAt(w.clock.Now()), computeUse(c, "s248-m1", 8))
	}
	// Close Month 1 at its end so its issued invoice ends at monthEnd; Month 2's
	// posting then takes late Month 1 falls and Month 2 rises in one posting.
	nextMonth(w)
	postDays(t, fleet)
	require.Equal(t, decCredits(30*credit), overdraftIn(t, w.alpha, overdrawn, walletUnit), "50 paid by the lapsing grant, 30 overdrawn")

	w.clock.advanceTo(lapse.Add(time.Hour))
	require.False(t, runPass(t, fleet))
	fund(t, w.alpha, lapsed, "s248-lapsed-m2", 100*credit)
	fund(t, w.alpha, smallerRise, "s248-smaller-m2", 100*credit)

	late := func(c billing.CustomerID, id string, units int64) {
		t.Helper()
		e := computeUse(c, id, units)
		e.Timestamp = first.Add(time.Hour)
		settleUsage(t, w.alpha, streamMintedAt(w.clock.Now()), e)
	}

	// Rise (30) > fall (20), 100% lapsed: full 30 draws from the live grant;
	// 20 is recorded lapsed.
	late(lapsed, "s248-lapsed-late", 4)
	settleUsage(t, w.alpha, streamMintedAt(w.clock.Now()), computeUse(lapsed, "s248-lapsed-rise", 3))
	billNow(t, w, lapsed, walletUnit)
	walletBalance(t, w.alpha, lapsed, 70*credit, 0, 70*credit)
	lapsedBack(t, w, lapsed, 20*credit, lapse)

	// Rise (10) < fall (20), 100% lapsed: full 10 draws from the live grant;
	// all 20 is recorded lapsed.
	late(smallerRise, "s248-smaller-late", 4)
	settleUsage(t, w.alpha, streamMintedAt(w.clock.Now()), computeUse(smallerRise, "s248-smaller-rise", 1))
	billNow(t, w, smallerRise, walletUnit)
	walletBalance(t, w.alpha, smallerRise, 90*credit, 0, 90*credit)
	lapsedBack(t, w, smallerRise, 20*credit, lapse)

	// Mixed live (30) + lapsed (8) fall of 38 with a 40 rise: only the 30 live
	// share nets against the rise (10 drawn from the pack's remaining 20), and
	// the 8 lapsed share is recorded lapsed.
	late(mixed, "s248-mixed-late", 13)
	settleUsage(t, w.alpha, streamMintedAt(w.clock.Now()), computeUse(mixed, "s248-mixed-rise", 4))
	billNow(t, w, mixed, walletUnit)
	walletBalance(t, w.alpha, mixed, 10*credit, 0, 10*credit)
	lapsedBack(t, w, mixed, 8*credit, lapse)

	// Period 1 was 5/8 lapsed credit (50) and 3/8 unpaid overdraft (30); a 20
	// fall and 10 rise in one posting leaves 30 - 7.50 + 10 = 32.50 overdrawn
	// and records the 12.50 lapsed share.
	late(overdrawn, "s248-overdrawn-late", 4)
	settleUsage(t, w.alpha, streamMintedAt(w.clock.Now()), computeUse(overdrawn, "s248-overdrawn-rise", 1))
	billNow(t, w, overdrawn, walletUnit)
	require.Equal(t, decCredits(3250), overdraftIn(t, w.alpha, overdrawn, walletUnit))
	lapsedBack(t, w, overdrawn, 1250, lapse)

	// Period 1 was 100% lapsed credit; Period 2 overdraws 30 first, then Period
	// 1 falls by 20. The lapsed credit never reduces Period 2's overdraft.
	settleUsage(t, w.alpha, streamMintedAt(w.clock.Now()), computeUse(otherOverdraft, "s248-other-m2", 3))
	billNow(t, w, otherOverdraft, walletUnit)
	require.Equal(t, decCredits(30*credit), overdraftIn(t, w.alpha, otherOverdraft, walletUnit))
	late(otherOverdraft, "s248-other-late", 4)
	billNow(t, w, otherOverdraft, walletUnit)
	require.Equal(t, decCredits(30*credit), overdraftIn(t, w.alpha, otherOverdraft, walletUnit))
	lapsedBack(t, w, otherOverdraft, 20*credit, lapse)

	booksAudited(t, w)
}

// refundsForStaff is what alpha's overpaid incident asks staff to refund, in
// all: a remittance no rail refunds.
func refundsForStaff(t *testing.T, a *authorityWorld) int64 {
	t.Helper()
	var total int64
	for _, incident := range incidentsOf(t, a.alpha, incidents.ChargeUnexpected, incidents.ChargeOverpaid, "") {
		page, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), a.alpha, "ListIncidentItems", incident.ID, billing.IncidentItemListParams{PageRequest: billing.PageRequest{Limit: 100}})
		require.NoError(t, err)
		for _, item := range page.Items {
			raw, ok := item.Body["refund_amount"]
			require.True(t, ok, "item %s names its refund", item.Key)
			n, err := strconv.ParseInt(fmt.Sprint(raw), 10, 64)
			require.NoError(t, err)
			total += n
		}
	}
	return total
}
