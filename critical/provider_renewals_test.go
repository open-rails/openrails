//go:build integration

package critical_test

import (
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/stripemock"
)

// A renewal a provider runs is what the engine records of it: the invoice
// its bill records (keyed by the bill's source, or by the invoice a bill was
// recorded onto), the attempts that tried it, and an NMI miss decided once.
// nextDate is the next day of month, 00:00 UTC, at or after the clock.
func nextDate(c *businessClock, month time.Month, day int) time.Time {
	now := c.Now()
	at := time.Date(now.Year(), month, day, 0, 0, 0, 0, time.UTC)
	if at.Before(now) {
		at = time.Date(now.Year()+1, month, day, 0, 0, 0, 0, time.UTC)
	}
	return at
}

func TestProviderRenewals(t *testing.T) {
	t.Run("OR-J41-S38/a-checkout-buying-two-subscriptions-records-each-once-on-one-invoice", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		monthly := func(amount int64) billing.CreatePriceParams {
			return billing.CreatePriceParams{Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: amount, BillingIntervalHours: ptr(720), AccessDurationHours: ptr(720)}}
		}
		basic, extra := mrrPlan(t, a.alpha, "two-basic", monthly(10_000_000)), mrrPlan(t, a.alpha, "two-extra", monthly(5_000_000))
		input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: basic}, {PriceID: extra}}, ExpectedTotal: ptr(int64(15_000_000)), Reusable: ptr(true),
			Payment: &billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "two-subscriptions"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		invoice := paidCheckoutInvoice(t, a, raw)
		require.Nil(t, invoice.Source, "OpenRails issued it: no provider bill keys it")
		require.Len(t, invoice.Lines, 2)
		subs := map[billing.SubscriptionID]bool{}
		for _, line := range invoice.Lines {
			require.NotNil(t, line.SubscriptionID, "each line bills its own subscription")
			subs[*line.SubscriptionID] = true
		}
		require.Len(t, subs, 2)

		// The same checkout sent again records nothing new.
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "two-subscriptions"})
		require.Less(t, status, 300, string(raw))
		require.Equal(t, invoice.ID, paidCheckoutInvoice(t, a, raw).ID)
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		invoices, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Len(t, invoices.Items, 1, "one invoice holds both subscriptions' first periods")
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Len(t, payments.Items, 1)
		require.EqualValues(t, 15_000_000, payments.Items[0].Amount)
		listed, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), a.alpha, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Len(t, listed.Items, 2)
	})

	t.Run("OR-J15-S127/an-nmi-decline-read-again-after-its-recovery-binds-its-original-invoice", func(t *testing.T) {
		n := newNMIEnds(t)
		fleet := startFleet(t, n.a.world)
		n.declineRenewal(t, fleet, "202")
		subscriptionState(t, n.a, n.sub.ID, "past_due")
		declined := cycleInvoices(t, n.a, n.sub.ID)
		require.Len(t, declined, 1, "the decline's cycle is billed once")
		require.Equal(t, "open", declined[0].status)
		require.True(t, declined[0].start.Equal(n.due))
		attempts, err := invoke[*billing.ListPage[billing.PaymentAttempt]](t.Context(), n.a.alpha, "ListPaymentAttempts", billing.PaymentAttemptListParams{SubscriptionID: n.sub.ID, Source: []string{"provider_schedule"}, Outcome: []billing.AttemptOutcome{billing.AttemptDeclined}})
		require.NoError(t, err)
		require.Len(t, attempts.Items, 1, "NMI's decline")
		decline := attempts.Items[0]
		require.NotNil(t, decline.RenewalDueAt)
		require.True(t, decline.RenewalDueAt.Equal(n.due), "it attempted the renewal due then")

		// OpenRails' own retry collects the period.
		n.card("")
		cur, err := n.a.alpha.Subscriptions().Get(t.Context(), n.sub.ID)
		require.NoError(t, err)
		require.NotNil(t, cur.Dunning)
		require.NotNil(t, cur.Dunning.NextRetryAt)
		if at := cur.Dunning.NextRetryAt.Add(time.Minute); at.After(n.a.clock.Now()) {
			n.a.clock.advanceTo(at)
		}
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		wakeOperations(t, fleet)
		recovered := subscriptionState(t, n.a, n.sub.ID, "active")
		require.True(t, recovered.CurrentPeriodStartsAt.Equal(n.due), "the retry paid the declined period")

		// A read of NMI's transactions meets the decline again: it is the
		// cycle it declined, never the next one.
		require.NoError(t, worldVerifier(n.a.world).ReadTransactionsWindow(t.Context(), n.a.alpha.MerchantID(), n.sub.PSPID.UUID(), n.due.Add(-time.Hour), n.a.clock.Now()))
		again := cycleInvoices(t, n.a, n.sub.ID)
		require.Equal(t, declined[0].id, again[0].id)
		require.Len(t, again, 1, "no invoice is opened for a cycle the decline never tried")
		unresolved, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), n.a.alpha, "ListFindings", billing.FindingListParams{Type: "pull.bill.unresolved"})
		require.NoError(t, err)
		for _, f := range unresolved.Items {
			require.NotContains(t, []string{f.SubjectKey, f.CauseKey}, "receipt:"+decline.TransactionID, "the decline is placed")
		}
		after, err := n.a.alpha.Subscriptions().Get(t.Context(), n.sub.ID)
		require.NoError(t, err)
		same(t, recovered.CurrentPeriodEndsAt, after.CurrentPeriodEndsAt)
	})

	t.Run("OR-J15-S129/an-nmi-decline-after-a-month-end-renewal-holds-its-cycle-for-a-later-charge", func(t *testing.T) {
		var start time.Time
		a, p := newNMIWorld(t, func(w *world) { start = nextDate(w.clock, time.December, 31); w.clock.advanceTo(start) })
		year := start.Year() + 1
		jan31, feb28, mar31 := time.Date(year, time.January, 31, 0, 0, 0, 0, time.UTC), time.Date(year, time.March, 0, 0, 0, 0, 0, time.UTC), time.Date(year, time.March, 31, 0, 0, 0, 0, time.UTC)
		p.core.AddPlan(nmimock.Plan{ID: "monthly", Name: "Monthly", Amount: "10.00", Months: 1})
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "nmi-monthly", DisplayName: "NMI monthly", Entitlements: []string{"nmi:member"}})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "nmi-monthly", PSP: "nmi", PlanID: "monthly", Currency: "USD"})
		require.NoError(t, err)
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		book := billing.DeclaredBilling{AsOf: start, DefaultPSP: billing.PSPRef{Key: "nmi"}}
		schedule, _ := nmiMember(t, p, &book, price.ID, customer, "month-end", func(s *nmimock.Schedule) {
			s.Plan, s.Days, s.Months, s.CalendarAnchor, s.NextBilling = "monthly", 0, 1, jan31, jan31
		})
		imported, err := a.alpha.Merchant().Import(t.Context(), book)
		require.NoError(t, err)
		require.Empty(t, imported.Blocked, "%+v", imported.Reasons)
		settleImport(t, a.world)
		listed, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), a.alpha, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Len(t, listed.Items, 1)
		sub := listed.Items[0]
		sameInstant(t, jan31, *sub.CurrentPeriodEndsAt)

		// NMI renews on the 31st, then declines on the 28th, the 31st's day
		// clamped; one read meets both.
		vault := p.core.Schedule(schedule).Vault
		a.clock.advanceTo(jan31.Add(time.Hour))
		require.NotEmpty(t, p.core.RunDue())
		p.core.EditVault(vault, func(v *nmimock.Vault) { v.Card.Decline = "202" })
		a.clock.advanceTo(feb28.Add(time.Hour))
		require.NotEmpty(t, p.core.RunDue())
		require.NoError(t, p.persist(t.Context()))
		a.clock.Advance(time.Hour)
		read := func() {
			require.NoError(t, worldVerifier(a.world).ReadTransactionsWindow(t.Context(), a.alpha.MerchantID(), sub.PSPID.UUID(), start.Add(-time.Hour), a.clock.Now()))
		}
		read()
		cycles := cycleInvoices(t, a, sub.ID)
		require.Len(t, cycles, 2)
		require.Equal(t, "paid", cycles[0].status)
		require.True(t, cycles[1].start.Equal(feb28))
		require.Equal(t, "open", cycles[1].status)
		declines, err := invoke[*billing.ListPage[billing.PaymentAttempt]](t.Context(), a.alpha, "ListPaymentAttempts", billing.PaymentAttemptListParams{SubscriptionID: sub.ID, Source: []string{"provider_schedule"}, Outcome: []billing.AttemptOutcome{billing.AttemptDeclined}})
		require.NoError(t, err)
		require.Len(t, declines.Items, 1)
		decline := declines.Items[0]
		require.NotNil(t, decline.RenewalDueAt)
		require.True(t, decline.RenewalDueAt.Equal(feb28), "it attempted the clamped cycle, not a month from the 31st's renewal")
		require.NotNil(t, decline.InvoiceID)
		require.Equal(t, cycles[1].id, decline.InvoiceID.UUID(), "it names the cycle invoice it was placed on")

		// NMI's next approved charge pays that cycle: read again, the decline
		// replays to its invoice and the charge is booked on it.
		p.core.EditVault(vault, func(v *nmimock.Vault) { v.Card.Decline = "" })
		later := p.core.AddScheduleSale(schedule, feb28.Add(2*24*time.Hour))
		a.clock.advanceTo(feb28.Add(2*24*time.Hour + time.Hour))
		require.NoError(t, p.persist(t.Context()))
		read()
		again := cycleInvoices(t, a, sub.ID)
		require.Len(t, again, 2)
		require.Equal(t, cycles[1].id, again[1].id)
		require.Equal(t, "paid", again[1].status)
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: customer})
		require.NoError(t, err)
		require.True(t, slices.ContainsFunc(payments.Items, func(pay billing.Payment) bool { return pay.TransactionID == later.TransactionID }), "the later charge is booked")
		unresolved, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), a.alpha, "ListFindings", billing.FindingListParams{Type: "pull.bill.unresolved"})
		require.NoError(t, err)
		for _, f := range unresolved.Items {
			for _, id := range []string{decline.TransactionID, later.TransactionID} {
				require.NotContains(t, []string{f.SubjectKey, f.CauseKey}, "receipt:"+id)
			}
		}
		renewal, err := invoke[*billing.Renewal](t.Context(), a.alpha, "GetRenewal", billing.NewRenewalID(sub.ID, feb28))
		require.NoError(t, err)
		require.Equal(t, "collected", renewal.Outcome)
		require.EqualValues(t, 10_000_000, renewal.Amount)
		after, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		sameInstant(t, mar31, *after.CurrentPeriodEndsAt, "paid through the 31st again")
	})

	t.Run("OR-J15-S138/an-nmi-month-end-schedule-adopted-on-the-28th-bills-the-31st-on-its-price", func(t *testing.T) {
		var start time.Time
		a, p := newNMIWorld(t, func(w *world) { start = nextDate(w.clock, time.February, 1); w.clock.advanceTo(start) })
		year := start.Year()
		jan31, feb28, mar31 := time.Date(year, time.January, 31, 0, 0, 0, 0, time.UTC), time.Date(year, time.March, 0, 0, 0, 0, 0, time.UTC), time.Date(year, time.March, 31, 0, 0, 0, 0, time.UTC)
		p.core.AddPlan(nmimock.Plan{ID: "monthly", Name: "Monthly", Amount: "10.00", Months: 1})
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "nmi-monthly", DisplayName: "NMI monthly", Entitlements: []string{"nmi:member"}})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "nmi-monthly", PSP: "nmi", PlanID: "monthly", Currency: "USD"})
		require.NoError(t, err)
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		book := billing.DeclaredBilling{AsOf: start, DefaultPSP: billing.PSPRef{Key: "nmi"}}
		// A schedule on the 31st, adopted while its next charge is the 28th,
		// the 31st clamped: its terms count months from the 28th.
		nmiMember(t, p, &book, price.ID, customer, "month-end", func(s *nmimock.Schedule) {
			s.Plan, s.Days, s.Months, s.CalendarAnchor, s.NextBilling = "monthly", 0, 1, jan31, feb28
		})
		imported, err := a.alpha.Merchant().Import(t.Context(), book)
		require.NoError(t, err)
		require.Empty(t, imported.Blocked, "%+v", imported.Reasons)
		settleImport(t, a.world)
		listed, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), a.alpha, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Len(t, listed.Items, 1)
		sub := listed.Items[0]

		// NMI charges on the 28th, then on the 31st; each is read after.
		for _, due := range []time.Time{feb28, mar31} {
			a.clock.advanceTo(due.Add(time.Hour))
			require.NotEmpty(t, p.core.RunDue())
			require.NoError(t, p.persist(t.Context()))
			a.clock.Advance(time.Hour)
			require.NoError(t, worldVerifier(a.world).ReadTransactionsWindow(t.Context(), a.alpha.MerchantID(), sub.PSPID.UUID(), start.Add(-time.Hour), a.clock.Now()))
		}
		cycles := cycleInvoices(t, a, sub.ID)
		require.Len(t, cycles, 2, "each charge renews a cycle of its price")
		for _, c := range cycles {
			require.Equal(t, "paid", c.status)
		}
		found, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), a.alpha, "ListFindings", billing.FindingListParams{Type: "life.schedule.off_cadence"})
		require.NoError(t, err)
		require.Empty(t, found.Items, "NMI's next date is no announcement of a cadence")
	})

	t.Run("OR-J15-S128/a-reversed-nmi-cycle-is-decided-once-and-never-collected", func(t *testing.T) {
		a, p, sub := nmiMembership(t)
		fleet := quietFleet(t, a.world)
		settle(t, fleet, "openrails.psp_reads", "openrails.psp_history", "openrails.psp_catch_up")
		due := *sub.CurrentPeriodEndsAt
		sale := p.core.AddScheduleSale(*sub.RailSubscriptionID, due)
		require.NoError(t, p.persist(t.Context()))
		p.core.Void(sale.TransactionID)
		require.NoError(t, p.persist(t.Context()))
		p.core.EditSchedule(*sub.RailSubscriptionID, func(s *nmimock.Schedule) { s.NextBilling = due.Add(7 * 24 * time.Hour) })
		a.clock.advanceTo(due.Add(25 * time.Hour))
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		eventually(t, func() bool { return renewalMiss(t, a, sub.ID) == "provider_reversed" }, 20*time.Second, 20*time.Millisecond)
		reads, _ := verificationRead(t, a, sub.ID)

		// NMI's index no longer shows the voided charge: read again, the cycle
		// would look skipped. It stays decided, and nothing collects it.
		p.core.EditSale(sale.TransactionID, func(s *nmimock.Sale) { s.Hidden = true })
		a.clock.Advance(2 * time.Hour)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		wakeJobs(t, fleet, "openrails.psp_reads")
		eventually(t, func() bool {
			again, _ := verificationRead(t, a, sub.ID)
			return again > reads
		}, 20*time.Second, 20*time.Millisecond, "the verifier read the cycle again")
		require.Equal(t, "provider_reversed", renewalMiss(t, a, sub.ID))
		require.Equal(t, 1, renewalMisses(t, a, sub.ID), "decided once")
		missed, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), a.alpha, "ListFindings", billing.FindingListParams{Type: "life.rebill.missed"})
		require.NoError(t, err)
		require.Len(t, missed.Items, 1)
		require.Empty(t, p.charges(), "a reversed cycle is never charged again")
		p.money(t, 2, 1000)
		current := subscriptionState(t, a, sub.ID, "unverified")
		sameInstant(t, due, *current.CurrentPeriodEndsAt)

		// The miss is no status change: the member is unknown and her MRR
		// unconfirmed, as any unverified member's.
		now := &billing.MetricsRange{From: a.clock.Now().Add(-time.Hour).Format(time.RFC3339), To: a.clock.Now().Add(time.Minute).Format(time.RFC3339)}
		row := only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"unconfirmed_mrr", "mrr"}, Range: now, Filters: map[string][]string{"currency": {"USD"}}}))
		require.Positive(t, whole(t, row["mrr"]))
		require.Equal(t, whole(t, row["mrr"]), whole(t, row["unconfirmed_mrr"]))
		members := split(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"members"}, By: []string{"member_state"}, Range: now}), "member_state", "members")
		require.Equal(t, int64(1), members["unknown"])
	})

	t.Run("OR-J60-S45/a-ccbill-decline-delivered-after-its-paid-retry-is-that-renewals-first-attempt", func(t *testing.T) {
		c := newCCBillRebill(t)
		declinedAt := c.a.clock.Now().UTC().Truncate(time.Second)
		// CCBill's retry is delivered first; its decline arrives after.
		c.a.clock.Advance(72 * time.Hour)
		c.retry(t, "0912233445566779912")
		c.decline(t, "0912233445566779911", declinedAt)
		require.Equal(t, billing.SubscriptionActive, onlySubscription(t, c.a.alpha, c.customer).Status, "the paid retry stands")
		renewal := c.oneRenewal(t, "0912233445566779911", "0912233445566779912")
		require.Equal(t, "declined", renewal.FirstOutcome)
		require.Equal(t, "collected", renewal.Outcome)
	})

	t.Run("OR-J60-S46/a-ccbill-decline-and-its-paid-retry-are-one-renewal", func(t *testing.T) {
		c := newCCBillRebill(t)
		c.decline(t, "0912233445566779921", c.a.clock.Now())
		require.Equal(t, billing.SubscriptionPastDue, onlySubscription(t, c.a.alpha, c.customer).Status)
		c.a.clock.Advance(72 * time.Hour)
		c.retry(t, "0912233445566779922")
		require.Equal(t, billing.SubscriptionActive, onlySubscription(t, c.a.alpha, c.customer).Status)
		renewal := c.oneRenewal(t, "0912233445566779921", "0912233445566779922")
		require.Equal(t, "declined", renewal.FirstOutcome)
		require.Equal(t, "collected", renewal.Outcome)
	})

	t.Run("OR-J60-S44/a-renamed-product-keeps-its-accepted-name-on-the-next-provider-renewal", func(t *testing.T) {
		a, p, sub := nmiMembership(t)
		schedule, due := *sub.RailSubscriptionID, sub.CurrentPeriodEndsAt.UTC()
		mid, psp := a.alpha.MerchantID(), sub.PSPID.UUID()
		verifier := worldVerifier(a.world)

		// The product is renamed; then NMI bills $12.00 a week from its next
		// charge, and a read accepts those terms.
		_, err := invoke[*billing.Product](t.Context(), a.alpha, "UpdateProduct", sub.ProductID, billing.UpdateProductParams{DisplayName: catalog.Value("Renamed membership")})
		require.NoError(t, err)
		p.core.EditSchedule(schedule, func(s *nmimock.Schedule) { s.Amount = "12.00" })
		require.NoError(t, p.persist(t.Context()))
		_, err = invoke[*billing.ProviderReadRequest](t.Context(), a.alpha, "CreateProviderRead", billing.CreateProviderReadParams{PSP: sub.PSPID, Subscriptions: []billing.SubscriptionID{sub.ID}})
		require.NoError(t, err)
		drainReads(t, verifier, mid, psp)
		var versions int
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "subscriptions"}.Sanitize()+
			" WHERE merchant_id = $1 AND id = $2 AND terms_amount = 12000000", mid.UUID(), sub.ID.UUID()).Scan(&versions))
		require.Equal(t, 1, versions, "the new terms are the subscription's")

		// NMI renews the member at $12.00; its history is read after.
		renewal := p.core.AddScheduleSale(schedule, due)
		p.core.EditSchedule(schedule, func(s *nmimock.Schedule) { s.NextBilling = due.Add(7 * 24 * time.Hour) })
		require.NoError(t, p.persist(t.Context()))
		a.clock.advanceTo(due.Add(2 * time.Hour))
		readHistory(t, verifier, mid, psp)
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: sub.CustomerID})
		require.NoError(t, err)
		var invoice *billing.InvoiceID
		for _, payment := range payments.Items {
			if payment.TransactionID == renewal.TransactionID {
				invoice = payment.InvoiceID
			}
		}
		require.NotNil(t, invoice, "the read records the renewal")
		bill, err := a.alpha.Invoices().Get(t.Context(), *invoice)
		require.NoError(t, err)
		require.NotNil(t, bill.Renewal)
		require.True(t, bill.Renewal.PeriodStartsAt.Equal(due))
		require.NotNil(t, bill.Source)
		require.Equal(t, "provider_cycle", bill.Source.Kind)
		require.EqualValues(t, 12_000_000, bill.Total, "the terms in force bill it")
		require.Len(t, bill.Lines, 1)
		require.Equal(t, "NMI membership", bill.Lines[0].Description, "the name the member accepted, not the rename")
	})

	t.Run("OR-J60-S48/a-read-older-than-newer-terms-changes-nothing-and-their-first-charge-is-placed-on-them", func(t *testing.T) {
		a, p, sub := nmiMembership(t)
		schedule, due := *sub.RailSubscriptionID, sub.CurrentPeriodEndsAt.UTC()
		upgraded := due.Add(7 * 24 * time.Hour)
		mid, psp := a.alpha.MerchantID(), sub.PSPID.UUID()
		verifier := worldVerifier(a.world)
		read := func(edit func(*nmimock.Schedule)) {
			t.Helper()
			p.core.EditSchedule(schedule, edit)
			require.NoError(t, p.persist(t.Context()))
			_, err := invoke[*billing.ProviderReadRequest](t.Context(), a.alpha, "CreateProviderRead", billing.CreateProviderReadParams{PSP: sub.PSPID, Subscriptions: []billing.SubscriptionID{sub.ID}})
			require.NoError(t, err)
			drainReads(t, verifier, mid, psp)
		}
		count := func(table, where string, args ...any) int {
			t.Helper()
			var n int
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, table}.Sanitize()+" WHERE merchant_id = $1 AND "+where,
				append([]any{mid.UUID()}, args...)...).Scan(&n))
			return n
		}
		history := func(why string) {
			t.Helper()
			require.Equal(t, 1, count("subscription_changes", "subscription_id = $2 AND kind = 'terms'", sub.ID.UUID()), why)
			require.Equal(t, 1, count("subscription_changes", "subscription_id = $2 AND kind = 'terms' AND from_amount = 10000000 AND from_due_at = $3 AND to_due_at = $4",
				sub.ID.UUID(), due, upgraded), "its first terms govern until the new ones")
			require.Equal(t, 1, count("subscriptions", "id = $2 AND terms_amount = 12000000 AND terms_due_at = $3", sub.ID.UUID(), upgraded), why)
		}

		// NMI renews the member at $10.00; then its terms move to $12.00 a
		// week from the next cycle, as a tier change makes them.
		p.core.AddScheduleSale(schedule, due)
		p.core.EditSchedule(schedule, func(s *nmimock.Schedule) { s.NextBilling = upgraded })
		require.NoError(t, p.persist(t.Context()))
		a.clock.advanceTo(due.Add(2 * time.Hour))
		readHistory(t, verifier, mid, psp)
		read(func(s *nmimock.Schedule) { s.Amount = "12.00" })
		history("the new terms are accepted from the next cycle")

		// A read that fetched NMI's record before all that ($10.00, next
		// charge the renewal it has since made) accepts nothing.
		read(func(s *nmimock.Schedule) { s.Amount, s.NextBilling = "10.00", due })
		history("a record older than the terms changes none of them")

		// NMI charges $12.00 at the new terms' first due; the transactions read
		// records it as that cycle's renewal.
		p.core.EditSchedule(schedule, func(s *nmimock.Schedule) { s.Amount = "12.00" })
		renewal := p.core.AddScheduleSale(schedule, upgraded)
		p.core.EditSchedule(schedule, func(s *nmimock.Schedule) { s.NextBilling = upgraded.Add(7 * 24 * time.Hour) })
		require.NoError(t, p.persist(t.Context()))
		a.clock.advanceTo(upgraded.Add(2 * time.Hour))
		require.NoError(t, verifier.ReadTransactionsWindow(t.Context(), mid, psp, upgraded.Add(-time.Hour), a.clock.Now()))
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: sub.CustomerID})
		require.NoError(t, err)
		var invoice *billing.InvoiceID
		for _, payment := range payments.Items {
			if payment.TransactionID == renewal.TransactionID {
				invoice = payment.InvoiceID
			}
		}
		require.NotNil(t, invoice, "the read records the $12.00 charge")
		bill, err := a.alpha.Invoices().Get(t.Context(), *invoice)
		require.NoError(t, err)
		require.NotNil(t, bill.Renewal)
		require.True(t, bill.Renewal.PeriodStartsAt.Equal(upgraded), "it renews the cycle the new terms begin")
		require.EqualValues(t, 12_000_000, bill.Total)
	})

	t.Run("OR-J38-S127/a-rebill-a-read-lists-before-its-callback-raises-nothing", func(t *testing.T) {
		c := startCallbackEvidence(t, "945280", false, func(now time.Time) time.Time { return now.Add(-3 * time.Hour) })
		const genuine = "0912233445566778801"
		at := c.clock.Now().UTC().Truncate(time.Second).Add(-time.Hour)
		// DataLink lists the rebill before CCBill's callback of it arrives:
		// the read records its payment.
		c.feed.addRebill(genuine, at)
		c.refresh()
		require.EqualValues(t, 10_000_000, ccbillPayments(t, c.world, c.alice)[genuine[1:]], "the read records the rebill it lists")
		c.rebill(t, genuine, at)
		c.later(37 * time.Hour)
		require.Empty(t, c.unconfirmed(t))
		require.EqualValues(t, 10_000_000, ccbillPayments(t, c.world, c.alice)[genuine[1:]], "recorded once")
	})

	t.Run("OR-J38-S130/a-rebill-callback-applied-twice-that-no-read-lists-is-raised", func(t *testing.T) {
		c := startCallbackEvidence(t, "945280", false, func(now time.Time) time.Time { return now.Add(-3 * time.Hour) })
		const forged = "0999999999999999999"
		at := c.clock.Now().UTC().Truncate(time.Second).Add(-time.Hour)
		c.rebill(t, forged, at)
		// The delivery log forgets the callback, as past its retention, and
		// CCBill delivers it again: the handler meets its own payment, which
		// no read recorded.
		_, err := c.pool.Exec(t.Context(), "DELETE FROM "+pgx.Identifier{c.schema, "webhook_events"}.Sanitize()+" WHERE merchant_id = $1 AND event_id = $2", c.alpha.MerchantID().UUID(), forged)
		require.NoError(t, err)
		_, err = c.pool.Exec(t.Context(), "DELETE FROM "+pgx.Identifier{c.schema, "idempotency_keys"}.Sanitize()+" WHERE merchant_id = $1 AND idempotency_key = $2", c.alpha.MerchantID().UUID(), forged[1:])
		require.NoError(t, err)
		c.rebill(t, forged, at)
		c.later(37 * time.Hour)
		found := c.unconfirmed(t)
		require.Len(t, found, 1, "a redelivery is no listing")
		require.Equal(t, forged[1:], found[0].SubjectKey)
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), c.alpha, "ListPayments", billing.PaymentListParams{CustomerID: c.alice, TransactionID: forged[1:]})
		require.NoError(t, err)
		require.Len(t, payments.Items, 1, "recorded once")
	})
}

// ccbillRebill is alice's CCBill membership, imported paid through a day
// past its start, ten days ago, an hour into the day after its paid-through:
// its rebill is due.
type ccbillRebill struct {
	a        *authorityWorld
	customer billing.CustomerID
	sub      billing.SubscriptionID
	start    time.Time
	paid     time.Time
}

func newCCBillRebill(t *testing.T) *ccbillRebill {
	t.Helper()
	// It starts at 01:00 UTC.
	a := ccbillWebhookWorld(t, func(w *world) { w.clock.advanceTo(w.clock.nextLocalMidnight(time.UTC).Add(time.Hour)) })
	price := ccbillMemberPrice(t, a.alpha)
	c := &ccbillRebill{a: a, customer: customerOf(a.alice)}
	c.start = a.clock.Now().UTC().Truncate(time.Second)
	c.paid = c.start.Add(24 * time.Hour)
	importLegacyCCBill(t, a, c.start)(legacyCCBillMember(c.customer, price, ccbillStored, "0812233445566778801", c.paid))
	c.sub = onlySubscription(t, a.alpha, c.customer).ID
	a.clock.advanceTo(ccbillPaidThrough(c.paid).Add(time.Hour))
	return c
}

// decline delivers CCBill's RenewalFailure of the rebill, declined at at.
func (c *ccbillRebill) decline(t *testing.T, transaction string, at time.Time) {
	t.Helper()
	status, body := ccbillNotice(t, c.a, "RenewalFailure", map[string]any{"subscriptionId": ccbillStored, "transactionId": transaction, "timestamp": at.UTC().Format(time.DateTime),
		"failureReason": "Insufficient funds", "failureCode": "BE-113", "renewalDate": c.paid.Format(time.DateOnly), "nextRetryDate": c.paid.Add(72 * time.Hour).Format(time.DateOnly)})
	require.Equal(t, http.StatusOK, status, body)
}

// retry delivers CCBill's RenewalSuccess of its retry, approved now.
func (c *ccbillRebill) retry(t *testing.T, transaction string) {
	t.Helper()
	status, body := ccbillNotice(t, c.a, "RenewalSuccess", map[string]any{"subscriptionId": ccbillStored, "transactionId": transaction,
		"billedAmount": "10.00", "billedCurrencyCode": "840", "nextRenewalDate": c.paid.Add(720 * time.Hour).Format(time.DateOnly), "cardType": "VISA", "last4": "1111"})
	require.Equal(t, http.StatusOK, status, body)
}

// oneRenewal is the membership's one renewal since its import, attempted by
// exactly these transactions.
func (c *ccbillRebill) oneRenewal(t *testing.T, transactions ...string) billing.Renewal {
	t.Helper()
	renewals, err := invoke[*billing.ListPage[billing.Renewal]](t.Context(), c.a.alpha, "ListRenewals", billing.RenewalListParams{SubscriptionID: c.sub, DueSince: c.start})
	require.NoError(t, err)
	require.Len(t, renewals.Items, 1, "%+v", renewals.Items)
	renewal := renewals.Items[0]
	tried, err := invoke[*billing.ListPage[billing.PaymentAttempt]](t.Context(), c.a.alpha, "ListPaymentAttempts", billing.PaymentAttemptListParams{SubscriptionID: c.sub, RenewalDueAt: renewal.DueAt})
	require.NoError(t, err)
	var want, got []string
	for _, id := range transactions {
		want = append(want, ccbill.TransactionID(id))
	}
	for _, attempt := range tried.Items {
		got = append(got, attempt.TransactionID)
	}
	require.ElementsMatch(t, want, got)
	return renewal
}

type cycleInvoice struct {
	id     uuid.UUID
	status string
	start  time.Time
}

// cycleInvoices are the invoices of sub's provider schedule cycles, oldest
// first.
func cycleInvoices(t *testing.T, a *authorityWorld, sub billing.SubscriptionID) []cycleInvoice {
	t.Helper()
	rows, err := a.pool.Query(t.Context(), "SELECT id, status, period_starts_at FROM "+pgx.Identifier{a.schema, "invoices"}.Sanitize()+
		" WHERE merchant_id = $1 AND subscription_id = $2 AND source_kind = 'provider_cycle' ORDER BY created_at, id", a.alpha.MerchantID().UUID(), sub.UUID())
	require.NoError(t, err)
	defer rows.Close()
	var out []cycleInvoice
	for rows.Next() {
		var c cycleInvoice
		require.NoError(t, rows.Scan(&c.id, &c.status, &c.start))
		out = append(out, c)
	}
	require.NoError(t, rows.Err())
	return out
}

// renewalMisses counts the misses recorded of sub's renewals.
func renewalMisses(t *testing.T, a *authorityWorld, sub billing.SubscriptionID) int {
	t.Helper()
	var n int
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "subscription_changes"}.Sanitize()+
		" WHERE merchant_id = $1 AND subscription_id = $2 AND kind = 'renewal_missed'", a.alpha.MerchantID().UUID(), sub.UUID()).Scan(&n))
	return n
}
