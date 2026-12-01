//go:build integration

package critical_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/nmimock"
)

// endedLater imports m live, then a later book (an hour on) ending it with
// end; it returns the later book's as_of.
func (c *claimWorld) endedLater(t *testing.T, m claimed, end billing.DeclaredEnd) time.Time {
	t.Helper()
	armDestructive(t, c.a, true)
	res := c.importBook(t, c.liveBook(m, c.now.Add(30*claimDay)))
	require.Empty(t, res.Blocked, "%v", res.Reasons)
	c.a.clock.Advance(time.Hour)
	book := c.liveBook(m, c.now.Add(30*claimDay))
	book.AsOf = c.a.clock.Now()
	book.Subscriptions[0].AcceptedSchedule = nil
	book.Subscriptions[0].End = &end
	res = c.importBook(t, book)
	require.Empty(t, res.Blocked, "%v", res.Reasons)
	return book.AsOf
}

// historyBook is an ended member's book: its receipts and its end.
func (c *claimWorld) historyBook(m claimed, price billing.PriceID, started time.Time, end time.Time, canceled time.Time, sales ...nmimock.Sale) billing.DeclaredBilling {
	sub := billing.DeclaredSubscription{SourceID: "legacy-" + m.schedule, Customer: m.customer, Price: price, Rail: "nmi", RailSubscriptionID: m.schedule,
		StartedAt: started, PaidThrough: &end, End: &billing.DeclaredEnd{At: end, Reason: billing.EndUserCanceled, CanceledAt: &canceled}}
	book := billing.DeclaredBilling{AsOf: c.now, DefaultPSP: billing.PSPRef{Key: "nmi"}, Customers: []billing.DeclaredCustomer{{Customer: m.customer}},
		Subscriptions: []billing.DeclaredSubscription{sub}}
	for _, s := range sales {
		amount := int64(10_000_000)
		if s.Amount == "20.00" {
			amount = 20_000_000
		}
		book.Transactions = append(book.Transactions, billing.DeclaredTransaction{RailSubscriptionID: m.schedule, TransactionID: s.TransactionID, Type: "sale",
			Success: true, Amount: amount, Currency: "USD", OccurredAt: s.At})
	}
	return book
}

// earlierUndated adds to book customer's earlier subscription: unpriced, on
// a schedule NMI no longer holds, begun at start and ended at a date no
// source recorded, with the checkout its source logged at its start (none
// when checkout is empty). It answers the schedule.
func (c *claimWorld) earlierUndated(t *testing.T, book *billing.DeclaredBilling, customer billing.CustomerID, key string, start time.Time, checkout billing.AttemptOutcome) string {
	t.Helper()
	price, err := c.a.alpha.GetPrice(t.Context(), c.price)
	require.NoError(t, err)
	schedule := "legacy-earlier-" + key
	book.Subscriptions = append(book.Subscriptions, billing.DeclaredSubscription{SourceID: "legacy-" + schedule, Customer: customer, Product: price.ProductID,
		Rail: "nmi", RailSubscriptionID: schedule, StartedAt: start, End: &billing.DeclaredEnd{Reason: billing.EndUserCanceled}})
	if checkout != "" {
		book.ReportedAttempts = append(book.ReportedAttempts, billing.DeclaredReportedAttempt{SourceID: "log-checkout-" + key, Customer: customer,
			Kind: billing.ReportedCheckout, Outcome: checkout, At: start})
	}
	return schedule
}

// subscribeLive writes customer an active subscription to the world's one
// price outside any import, as a live writer does: its MRR settles at commit.
func (c *claimWorld) subscribeLive(t *testing.T, customer billing.CustomerID, schedule string, start time.Time) {
	t.Helper()
	database, err := producerDB(c.a.pool, c.a.schema)
	require.NoError(t, err)
	require.NoError(t, database.MerchantTx(merchant.WithID(t.Context(), c.a.alpha.MerchantID()), func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "INSERT INTO billing.subscriptions (merchant_id, customer_id, product_id, price_id, status, rail, collection_policy, rail_subscription_id, psp_id,"+
			" started_at, current_period_starts_at, current_period_ends_at)"+
			" SELECT $1, $2, p.product_id, p.id, 'active', 'nmi', 'nmi_schedule', $3, k.id, $4, $4, $5"+
			" FROM billing.prices p JOIN billing.psps k ON k.merchant_id = p.merchant_id AND k.rail = 'nmi' WHERE p.merchant_id = $1",
			c.a.alpha.MerchantID().UUID(), customer.UUID(), schedule, start, start.Add(7*claimDay))
		return err
	}))
}

// undatedEarlier is the customer's earlier subscription on schedule: its
// end still unknown, and no MRR line of it.
func (c *claimWorld) undatedEarlier(t *testing.T, customer billing.CustomerID, schedule string) {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, c.a.pool.QueryRow(t.Context(), "SELECT id FROM "+pgx.Identifier{c.a.schema, "subscriptions"}.Sanitize()+
		" WHERE merchant_id = $1 AND customer_id = $2 AND rail_subscription_id = $3 AND ended_at IS NULL AND last_seen_at IS NOT NULL",
		c.a.alpha.MerchantID().UUID(), customer.UUID(), schedule).Scan(&id), "its end stays unknown: nothing dates it from the return")
	require.Zero(t, c.count(t, "mrr_movement_lines", "subscription_id = $2", id), "it moves no MRR: no churn is made up for it")
}

func TestImportInventsNothing(t *testing.T) {
	t.Run("OR-J59-S01/a-later-books-dated-end-churns-at-that-end-of-its-reason-decided-when-the-book-says", func(t *testing.T) {
		c := newClaimWorld(t)
		m := c.schedule(t, c.now.Add(-20*claimDay), c.now.Add(claimDay))
		ended, decided := c.now.Add(-5*claimDay), c.now.Add(-8*claimDay)
		asOf := c.endedLater(t, m, billing.DeclaredEnd{At: ended, Reason: billing.EndUserCanceled, CanceledAt: &decided})
		id := uuid.UUID(onlySubscription(t, c.a.alpha, m.customer).ID)

		kinds := c.movementKinds(t, m.customer)
		require.Contains(t, kinds, "churn")
		require.WithinDuration(t, ended, kinds["churn"], time.Second, "the churn lands at the end the book records, not at its as_of %s", asOf)
		require.Equal(t, 1, c.count(t, "mrr_movements", "customer_id = $2 AND kind = 'churn' AND cause = 'canceled' AND voluntary", m.customer.UUID()),
			"of the member's cancel the book records")
		require.Equal(t, 1, c.count(t, "subscription_cancellations", "subscription_id = $2 AND decided_at = $3 AND first_seen_at IS NULL", id, decided),
			"decided when the book says")
		require.Zero(t, c.count(t, "subscription_cancellations", "subscription_id = $2 AND decided_at = $3", id, asOf), "nothing is decided at the book's horizon")
	})

	t.Run("OR-J59-S02/a-later-books-undated-end-adds-no-churn-and-its-decision-stays-undated", func(t *testing.T) {
		c := newClaimWorld(t)
		m := c.schedule(t, c.now.Add(-20*claimDay), c.now.Add(claimDay))
		asOf := c.endedLater(t, m, billing.DeclaredEnd{Reason: billing.EndUserCanceled})
		sub := onlySubscription(t, c.a.alpha, m.customer)
		id := uuid.UUID(sub.ID)
		require.Equal(t, billing.SubscriptionCanceled, sub.Status)
		require.Nil(t, wire(t, sub, "ended_at"), "no end is invented")
		require.Equal(t, 1, c.count(t, "subscriptions", "id = $2 AND ended_at IS NULL AND last_seen_at IS NOT NULL", id))
		require.Zero(t, c.count(t, "mrr_movements", "customer_id = $2 AND kind = 'churn'", m.customer.UUID()), "an undated end adds no churn")
		require.Zero(t, c.count(t, "mrr_movements", "customer_id = $2", m.customer.UUID()),
			"its history is a first import's of an undated end: it adds no MRR until the end is dated")
		require.Equal(t, 1, c.count(t, "subscription_cancellations", "subscription_id = $2 AND decided_at IS NULL AND first_seen_at = $3", id, asOf),
			"its decision is undated, known by the book's as_of")
		require.False(t, entitled(t, c.a.alpha, m.customer, "nmi:member"))
	})

	t.Run("OR-J59-S03/an-imported-cancel-of-no-recorded-date-is-undated-and-counts-in-no-range", func(t *testing.T) {
		c := newClaimWorld(t)
		m := c.schedule(t, c.now.Add(-20*claimDay), c.now.Add(10*claimDay))
		runway := c.now.Add(10 * claimDay)
		res := c.importBook(t, billing.DeclaredBilling{AsOf: c.now, DefaultPSP: billing.PSPRef{Key: "nmi"}, Customers: []billing.DeclaredCustomer{{Customer: m.customer}},
			Subscriptions: []billing.DeclaredSubscription{{SourceID: "legacy-" + m.schedule, Customer: m.customer, Price: c.price, Rail: "nmi", RailSubscriptionID: m.schedule,
				StartedAt: m.start, PaidThrough: &runway, End: &billing.DeclaredEnd{At: runway, Reason: billing.EndUserCanceled}}}})
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		id := uuid.UUID(onlySubscription(t, c.a.alpha, m.customer).ID)
		require.Equal(t, 1, c.count(t, "subscription_cancellations", "subscription_id = $2 AND decided_at IS NULL AND first_seen_at = $3", id, c.now),
			"the source recorded no decision date: undated, known by the book's as_of")
		rows := metricTable(t, c.a.alpha, billing.QueryMetricsParams{Measures: []string{"cancellations"},
			Range: &billing.MetricsRange{From: c.now.Add(-30 * claimDay).Format(time.RFC3339), To: c.now.Add(claimDay).Format(time.RFC3339)}})
		total := int64(0)
		for _, row := range rows {
			total += whole(t, row["cancellations"])
		}
		require.Zero(t, total, "no cancellation is counted on the import's day")
	})

	t.Run("OR-J59-S04/a-derived-schedule-anchors-only-on-a-charge-on-its-billing-day", func(t *testing.T) {
		c := newClaimWorld(t)
		paid := c.now.Add(3 * claimDay)
		cycle := paid.Add(-7 * claimDay)
		off := c.schedule(t, c.now.Add(-30*claimDay), paid)
		on := c.schedule(t, c.now.Add(-30*claimDay), paid)
		midCycle := c.p.core.AddScheduleSale(off.schedule, cycle.Add(2*claimDay))
		onDay := c.p.core.AddScheduleSale(on.schedule, cycle)
		book := billing.DeclaredBilling{AsOf: c.now, DefaultPSP: billing.PSPRef{Key: "nmi"}, Customers: []billing.DeclaredCustomer{{Customer: off.customer}, {Customer: on.customer}}}
		for _, x := range []struct {
			m    claimed
			sale nmimock.Sale
		}{{off, midCycle}, {on, onDay}} {
			book.Subscriptions = append(book.Subscriptions, billing.DeclaredSubscription{SourceID: "legacy-" + x.m.schedule, Customer: x.m.customer, Price: c.price,
				Rail: "nmi", RailSubscriptionID: x.m.schedule, StartedAt: x.m.start, PaidThrough: &paid})
			book.Transactions = append(book.Transactions, billing.DeclaredTransaction{RailSubscriptionID: x.m.schedule, TransactionID: x.sale.TransactionID, Type: "sale",
				Success: true, Amount: 10_000_000, Currency: "USD", OccurredAt: x.sale.At})
		}
		res := c.importBook(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		offID := uuid.UUID(onlySubscription(t, c.a.alpha, off.customer).ID)
		onID := uuid.UUID(onlySubscription(t, c.a.alpha, on.customer).ID)
		require.Zero(t, c.count(t, "provider_schedules", "subscription_id = $2", offID), "a charge mid-cycle anchors no schedule: its billing day is unknown")
		require.Contains(t, c.findingEvidence(t, "life.import.schedule_unresolved", offID)["reason"], "no billing day")
		require.Equal(t, 1, c.count(t, "provider_schedules", "subscription_id = $2 AND first_due_at = $3", onID, cycle), "a charge on the billing day anchors it")
	})

	t.Run("OR-J59-S05/a-first-sale-off-the-recorded-starts-day-is-cited-only-once-nmi-confirms-it", func(t *testing.T) {
		c := newClaimWorld(t)
		start := c.now.Add(-10 * claimDay)
		renewed := c.schedule(t, start, c.now.Add(4*claimDay))
		signed := c.schedule(t, start, c.now.Add(4*claimDay))
		rebill := c.p.core.AddScheduleSale(renewed.schedule, start.Add(7*claimDay))
		signup := c.p.core.AddScheduleSale(signed.schedule, start)
		paid := c.now.Add(4 * claimDay)
		book := billing.DeclaredBilling{AsOf: c.now, DefaultPSP: billing.PSPRef{Key: "nmi"}}
		for _, x := range []struct {
			m    claimed
			sale nmimock.Sale
		}{{renewed, rebill}, {signed, signup}} {
			vault := c.p.core.Vault(x.m.vault)
			method := billing.PaymentMethodRef{Rail: "nmi", RailCustomerRef: x.m.vault, RailMethodRef: vault.BillingID}
			book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: x.m.customer})
			book.PaymentMethods = append(book.PaymentMethods, billing.DeclaredPaymentMethod{Customer: x.m.customer, Rail: "nmi", RailCustomerRef: x.m.vault, RailMethodRef: vault.BillingID,
				CreatedAt: x.m.start})
			book.Subscriptions = append(book.Subscriptions, billing.DeclaredSubscription{SourceID: "legacy-" + x.m.schedule, Customer: x.m.customer, Price: c.price, Rail: "nmi",
				RailSubscriptionID: x.m.schedule, StartedAt: x.m.start, PaidThrough: &paid, PaymentMethod: &method, AcceptedSchedule: c.weekly(x.m)})
			book.Transactions = append(book.Transactions, billing.DeclaredTransaction{RailSubscriptionID: x.m.schedule, TransactionID: x.sale.TransactionID, Type: "sale",
				Success: true, Amount: 10_000_000, Currency: "USD", OccurredAt: x.sale.At})
		}
		res := c.importBook(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		require.Nil(t, c.agreement(t, renewed), "the book's earliest sale is a week after the recorded start: it may be a renewal")
		cited := c.agreement(t, signed)
		require.NotNil(t, cited)
		require.Equal(t, signup.TransactionID, *cited, "a sale on the recorded start's day is the signup")

		fleet := quietFleet(t, c.a.world)
		wakeJobs(t, fleet, "openrails.charge_attributions")
		require.Eventually(t, func() bool { return len(c.findings(t, "life.import.anchor_unconfirmed")) == 1 }, 20*time.Second, 20*time.Millisecond,
			"NMI's record shows its recurring engine made it")
		require.Nil(t, c.agreement(t, renewed), "a renewal is never cited as the signup")
	})

	t.Run("OR-J59-S06/an-imported-mandate-records-no-consent-date", func(t *testing.T) {
		c := newClaimWorld(t)
		m := c.schedule(t, c.now.Add(-20*claimDay), c.now.Add(claimDay))
		res := c.importBook(t, c.liveBook(m, c.now.Add(claimDay)))
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		id := uuid.UUID(onlySubscription(t, c.a.alpha, m.customer).ID)
		require.Equal(t, 1, c.count(t, "mandates", "subscription_id = $2", id), "the schedule has its recurring mandate")
		require.Equal(t, 1, c.count(t, "mandates", "subscription_id = $2 AND accepted_at IS NULL", id), "no source recorded when the customer consented")
	})

	t.Run("OR-J59-S07/a-transaction-of-no-type-refuses-the-book", func(t *testing.T) {
		c := newClaimWorld(t)
		m := c.schedule(t, c.now.Add(-20*claimDay), c.now.Add(claimDay))
		book := c.liveBook(m, c.now.Add(claimDay))
		book.Transactions[0].Type = ""
		require.NoError(t, c.p.persist(t.Context()))
		_, err := c.a.alpha.ImportBilling(t.Context(), book)
		require.Error(t, err, "a charge's kind is the source's to state, never assumed a sale")
		require.Contains(t, err.Error(), "names no type")
		require.Zero(t, c.count(t, "subscriptions", "true"), "nothing of the book lands")
	})

	t.Run("OR-J59-S08/a-receipts-mrr-is-what-it-paid-not-its-price-today", func(t *testing.T) {
		c := newClaimWorld(t)
		c.p.core.AddPlan(nmimock.Plan{ID: "weekly20", Name: "Weekly 20", Amount: "20.00", Days: 7})
		price, err := c.a.alpha.GetPrice(t.Context(), c.price)
		require.NoError(t, err)
		twenty, err := c.a.alpha.CreateProviderPrice(t.Context(), billing.CreateProviderPriceParams{ProductID: price.ProductID, Key: "nmi-weekly-20", PSP: "nmi", PlanID: "weekly20", Currency: "USD"})
		require.NoError(t, err)
		start := c.now.Add(-60 * claimDay)
		m := c.schedule(t, start, start.Add(7*claimDay))
		var sales []nmimock.Sale
		for week := range 3 {
			sales = append(sales, c.p.core.AddSale(nmimock.Sale{Vault: m.vault, Amount: "10.00", ScheduleID: m.schedule, At: start.Add(time.Duration(7*week) * claimDay)}))
		}
		raised := start.Add(21 * claimDay)
		sales = append(sales, c.p.core.AddSale(nmimock.Sale{Vault: m.vault, Amount: "20.00", ScheduleID: m.schedule, At: raised}))
		end := start.Add(28 * claimDay)
		// The member paid 10.00 a week, then 20.00; the book names the price
		// it bills now.
		res := c.importBook(t, c.historyBook(m, twenty.ID, start, end, end.Add(-2*claimDay), sales...))
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		kinds := c.movementKinds(t, m.customer)
		require.WithinDuration(t, start, kinds["new"], time.Second)
		require.Equal(t, 1, c.count(t, "mrr_movements", "customer_id = $2 AND kind = 'new' AND delta = $3", m.customer.UUID(), int64(weeklyTenMRR)),
			"it began at what it paid")
		require.Contains(t, kinds, "expansion", "the price it paid rose")
		require.WithinDuration(t, raised, kinds["expansion"], time.Second, "when it first paid the higher price")
		require.Equal(t, 1, c.count(t, "mrr_movements", "customer_id = $2 AND kind = 'churn' AND delta = $3", m.customer.UUID(), int64(-2*weeklyTenMRR-1)),
			"it left at what it paid last")
	})

	t.Run("OR-J59-S09/a-receipt-that-may-be-an-unknown-starts-first-is-of-unknown-kind", func(t *testing.T) {
		c := newClaimWorld(t)
		first := c.now.Add(-40 * claimDay)
		m := c.schedule(t, first, first.Add(7*claimDay))
		earliest := c.p.core.AddScheduleSale(m.schedule, first)
		next := c.p.core.AddScheduleSale(m.schedule, first.Add(7*claimDay))
		end := first.Add(14 * claimDay)
		res := c.importBook(t, c.historyBook(m, c.price, time.Time{}, end, end.Add(-claimDay), earliest, next))
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		require.Equal(t, 1, c.count(t, "payments", "transaction_id = $2 AND attempt_kind IS NULL", earliest.TransactionID),
			"its start is unknown: its earliest receipt may be the signup")
		require.Equal(t, 1, c.count(t, "payments", "transaction_id = $2 AND attempt_kind = 'renewal'", next.TransactionID), "a later one is a renewal")
		require.Equal(t, 1, c.count(t, "invoices", "subscription_id = $2 AND subscription_bill_kind IS NULL", uuid.UUID(onlySubscription(t, c.a.alpha, m.customer).ID)))
	})

	t.Run("OR-J59-S10/retention-loses-at-most-what-the-base-held-when-an-opening-came-in-the-period", func(t *testing.T) {
		c := newClaimWorld(t)
		// A member since long before the period, and a second subscription of
		// theirs whose start legacy did not keep: its record opens in the
		// period. Both end in it.
		long := c.schedule(t, c.now.Add(-100*claimDay), c.now.Add(-93*claimDay))
		opened := c.schedule(t, c.now.Add(-40*claimDay), c.now.Add(-33*claimDay))
		opened.customer = long.customer
		longEnd, openedEnd := c.now.Add(-5*claimDay), c.now.Add(-10*claimDay)
		longCancel, openedCancel := c.now.Add(-8*claimDay), c.now.Add(-20*claimDay)
		book := c.historyBook(long, c.price, long.start, longEnd, longCancel)
		other := c.historyBook(opened, c.price, time.Time{}, openedEnd, openedCancel)
		book.Subscriptions = append(book.Subscriptions, other.Subscriptions...)
		res := c.importBook(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		require.Equal(t, 1, c.count(t, "mrr_movements", "customer_id = $2 AND kind = 'opening'", long.customer.UUID()), "the second opens in the period")
		cells := c.metricCells(t, &billing.MetricsRange{From: c.now.Add(-30 * claimDay).Format(time.RFC3339), To: c.now.Format(time.RFC3339)}, "nrr", "grr")
		require.InDelta(t, 0, fraction(t, cells["grr"]), 1e-9, "the base customer lost what it held, no more")
		require.InDelta(t, 0, fraction(t, cells["nrr"]), 1e-9)
	})

	t.Run("OR-J59-S11/a-card-expiring-before-a-claimed-renewal-puts-nothing-at-risk", func(t *testing.T) {
		c := newClaimWorld(t)
		m := c.schedule(t, c.now.Add(-20*claimDay), c.now.Add(claimDay))
		// Legacy claims it is paid two months ahead; its card runs out first.
		book := c.liveBook(m, c.now.Add(60*claimDay))
		expiry := c.now.Add(20 * claimDay)
		book.PaymentMethods[0].Card.ExpMonth, book.PaymentMethods[0].Card.ExpYear = ptr(int(expiry.Month())), ptr(expiry.Year())
		res := c.importBook(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		sub := onlySubscription(t, c.a.alpha, m.customer)
		require.Equal(t, billing.SubscriptionUnverified, sub.Status, "its paid-through is the source's claim")
		require.Equal(t, 1, c.count(t, "subscription_paid_through_claims", "subscription_id = $2", uuid.UUID(sub.ID)))
		require.Nil(t, mrrRiskOf(t, c.a.alpha, sub.ID), "no renewal is dated before which the card expires")
		states := split(t, metricTable(t, c.a.alpha, billing.QueryMetricsParams{Measures: []string{"members"}, By: []string{"member_state"},
			Range: &billing.MetricsRange{From: c.now.Add(-claimDay).Format(time.RFC3339), To: c.a.clock.Now().Format(time.RFC3339)}}), "member_state", "members")
		require.Equal(t, map[string]int64{"unknown": 1}, states, "unconfirmed, not at risk")
	})
	t.Run("OR-J59-S12/a-return-after-a-paid-subscription-of-unknown-end-is-a-reactivation-and-that-end-stays-unknown", func(t *testing.T) {
		c := newClaimWorld(t)
		// Whole seconds: the checkout and the start its source recorded are one instant.
		before := c.now.Add(-200 * claimDay).Truncate(time.Second)
		paid := c.now.Add(4 * claimDay)
		// Each subscribes now (an NMI schedule begun ten days ago); some
		// subscribed before, the end of that no source recorded.
		returning := func(t *testing.T, key string, checkout billing.AttemptOutcome) (claimed, billing.DeclaredBilling, string) {
			m := c.schedule(t, c.now.Add(-10*claimDay), paid)
			book := c.liveBook(m, paid)
			schedule := ""
			if key != "" {
				schedule = c.earlierUndated(t, &book, m.customer, key, before, checkout)
			}
			return m, book, schedule
		}
		// Ann paid at the checkout her source logged when her earlier
		// subscription began; Dee's earlier subscription renewed, approved,
		// a month on; Cal's checkout was declined and nothing of his earlier
		// subscription paid; Bea never subscribed before.
		ann, annBook, annEarlier := returning(t, "ann", billing.AttemptApproved)
		dee, deeBook, deeEarlier := returning(t, "dee", "")
		deeBook.ReportedAttempts = append(deeBook.ReportedAttempts, billing.DeclaredReportedAttempt{SourceID: "log-renewal-dee", Customer: dee.customer,
			Kind: billing.ReportedRenewal, RailSubscriptionID: deeEarlier, Outcome: billing.AttemptApproved, At: before.Add(30 * claimDay), Currency: "USD"})
		cal, calBook, calEarlier := returning(t, "cal", billing.AttemptDeclined)
		bea, beaBook, _ := returning(t, "", "")
		for _, book := range []billing.DeclaredBilling{annBook, deeBook, calBook, beaBook} {
			res := c.importBook(t, book)
			require.Empty(t, res.Blocked, "%v", res.Reasons)
		}

		for name, want := range map[string]struct {
			m    claimed
			kind string
		}{"ann": {ann, "reactivation"}, "dee": {dee, "reactivation"}, "cal": {cal, "new"}, "bea": {bea, "new"}} {
			kinds := c.movementKinds(t, want.m.customer)
			require.Contains(t, kinds, want.kind, "%s: %v", name, kinds)
			require.WithinDuration(t, want.m.start, kinds[want.kind], time.Second, name)
			require.Len(t, kinds, 1, "%s: one movement, no churn of the earlier subscription: %v", name, kinds)
		}
		c.undatedEarlier(t, ann.customer, annEarlier)
		c.undatedEarlier(t, dee.customer, deeEarlier)
		c.undatedEarlier(t, cal.customer, calEarlier)

		// A live subscription after one that paid is a reactivation too.
		eve := billing.CustomerID(uuid.New())
		book := billing.DeclaredBilling{AsOf: c.now, DefaultPSP: billing.PSPRef{Key: "nmi"}, Customers: []billing.DeclaredCustomer{{Customer: eve}}}
		eveEarlier := c.earlierUndated(t, &book, eve, "eve", before, billing.AttemptApproved)
		res := c.importBook(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		require.Zero(t, c.count(t, "mrr_movements", "customer_id = $2", eve.UUID()))
		c.subscribeLive(t, eve, "live-eve", c.now)
		kinds := c.movementKinds(t, eve)
		require.Contains(t, kinds, "reactivation", "%v", kinds)
		require.NotContains(t, kinds, "new")
		c.undatedEarlier(t, eve, eveEarlier)
	})
}
