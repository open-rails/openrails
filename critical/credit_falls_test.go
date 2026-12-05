//go:build integration

package critical_test

import (
	"fmt"
	"strconv"
	"testing"
	"time"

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
}

// fallWorld is alice on dollar usage terms billed on the 25th with a $1,000
// line, invoiced to her, and compute at $10 a unit up to 10, $5 each beyond.
func fallWorld(t *testing.T) (*authorityWorld, billing.CustomerID) {
	t.Helper()
	a, _, customer := usageBillingAccount(t, true, func(w *world) {
		m := cfgMerchant(w.cfg, "alpha")
		terms := *m.UsageBilling
		terms.Currencies = append([]billing.UsageBillingCurrency(nil), terms.Currencies...)
		terms.Currencies[0].CreditLimit = amount("1000 USD")
		m.UsageBilling = &terms
		setCfgMerchant(&w.cfg, "alpha", m)
	})
	pricedMeter(t, a.alpha, tiers(catalog.TierModeVolume, 10_000_000, 5_000_000, 10))
	return a, customer
}

// January's 8 units bill $80 in cash, on its invoice. $100 of free credit
// pays February's 8 units, $80. Four more units of each month arrive late,
// in March: each month's 12 units cost $60, $20 less than billed, and both
// falls post together at March's end. February's $20 comes back as credit.
// January's $20 was cash: unpaid, it comes off January's own invoice; paid,
// it is refunded (a remittance: an item for staff), never given back as the
// credit February drew. The receivable's history reconciles.
func twoPeriodFalls(t *testing.T, paid bool) {
	a, customer := fallWorld(t)
	w := a.world
	start := w.clock.Now()
	fleet := quietFleet(t, w)
	bill := func() {
		t.Helper()
		w.clock.advanceTo(billDate(w.clock.Now()).Add(10 * time.Second))
		runUsageDue(t, fleet)
	}
	january := w.clock.Now()
	settleUsage(t, a.alpha, newStream(), usageInput(customer, "january", 8))
	bill()
	first := oneUsageInvoice(t, a, customer)
	require.EqualValues(t, amount("80 USD"), first.Usage.AmountDue, "no credit paid January")
	if paid {
		remit(t, a, first.ID, amount("80 USD"), "january-paid")
	}

	_, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{{CustomerID: customer, Currency: "USD", Amount: amount("100 USD"), Source: "critical", SourceID: "falls-credit"}})
	require.NoError(t, err)
	w.clock.Advance(time.Hour)
	february := w.clock.Now()
	settleUsage(t, a.alpha, newStream(), usageInput(customer, "february", 8))
	bill()
	balance(t, a.alpha, customer, amount("20 USD"), 0, amount("20 USD"))

	for _, late := range []struct {
		id string
		at time.Time
	}{{"january-late", january}, {"february-late", february}} {
		e := usageInput(customer, late.id, 4)
		e.Timestamp = late.at
		settleUsage(t, a.alpha, newStream(), e)
	}
	bill()

	balance(t, a.alpha, customer, amount("40 USD"), 0, amount("40 USD"))
	kept := grants(t, a.alpha, customer, "USD")
	require.Len(t, kept, 2)
	require.Equal(t, [2]int64{amount("100 USD"), amount("20 USD")}, [2]int64{kept[0].Amount, kept[1].Amount}, "February's $20 came back as credit")
	after, err := a.alpha.Invoices().Get(t.Context(), first.ID)
	require.NoError(t, err)
	if paid {
		require.EqualValues(t, amount("80 USD"), after.Total, "a paid invoice keeps its total: its cash is refunded")
		owedIsReceivable(t, a, customer, 0)
		require.EqualValues(t, amount("20 USD"), refundsForStaff(t, a), "January's $20 is refunded the way it was paid")
	} else {
		require.Equal(t, [2]int64{amount("60 USD"), amount("60 USD")}, [2]int64{after.Total, after.Usage.AmountDue}, "January's fall comes off January's cash due, February's does not")
		owedIsReceivable(t, a, customer, amount("60 USD"))
		require.Zero(t, refundsForStaff(t, a))
	}
	require.Zero(t, held(t, a.alpha, "usage_receivable", "USD", instants(start.Add(-2*time.Hour), start.Add(-time.Hour))), "the receivable's history reconciles to nothing before any usage")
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
		terms.Currencies[0].CreditLimit = amount("1000 USD")
		m.UsageBilling = &terms
		setCfgMerchant(&w.cfg, "alpha", m)
	})
	w := a.world
	ten, twenty := 10*catalog.Unit, 20*catalog.Unit
	pricedMeter(t, a.alpha, catalog.RatePrice{Model: catalog.ModelTiered, Tiered: &catalog.TieredPrice{Mode: catalog.TierModeVolume,
		Tiers: []catalog.RateTier{{UpTo: &ten, UnitAmount: 10_000_000}, {UpTo: &twenty, UnitAmount: 5_000_000}, {UnitAmount: 2_000_000}}}})
	january := w.clock.Now()
	lapse := billDate(january).Add(48 * time.Hour)
	_, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{{CustomerID: customer, Currency: "USD", Amount: amount("50 USD"),
		Source: "critical", SourceID: "lapsing-credit", ExpiresAt: &lapse}})
	require.NoError(t, err)
	settleUsage(t, a.alpha, newStream(), usageInput(customer, "january", 8))
	fleet := quietFleet(t, w)
	toBillDate(w)
	runUsageDue(t, fleet)
	first := oneUsageInvoice(t, a, customer)
	require.EqualValues(t, amount("80 USD"), first.Total)
	require.EqualValues(t, amount("30 USD"), first.Usage.AmountDue, "the credit paid $50")
	remit(t, a, first.ID, amount("30 USD"), "january-cash")

	w.clock.advanceTo(lapse.Add(time.Hour))
	for i, units := range []int64{4, 9} {
		e := usageInput(customer, fmt.Sprintf("late-%d", i), units)
		e.Timestamp = january
		settleUsage(t, a.alpha, newStream(), e)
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
