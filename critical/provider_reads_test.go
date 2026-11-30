//go:build integration

package critical_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/authkit/authtest"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/ccbillmock"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/stripemock"
)

// A provider read records what the provider's record shows and leaves the
// rest unknown: no read floor, cycle or instant stands in for a date the
// record does not give.

// decline adds a declined attempt NMI's recurring engine made on the
// member's schedule at at.
func (c *claimWorld) decline(m claimed, at time.Time) {
	c.p.core.AddSale(nmimock.Sale{Vault: m.vault, Amount: "10.00", OrderID: "legacy-" + m.vault, ScheduleID: m.schedule, At: at, Declined: "202"})
}

// refutedThrough is the paid-through the provider's payments cover, as the
// subscription's refuted-claim finding records it; nil when it records none.
func (c *claimWorld) refutedThrough(t *testing.T, sub uuid.UUID) *time.Time {
	t.Helper()
	at, ok := c.findingEvidence(t, "life.import.paid_through_refuted", sub)["provider_paid_through"].(string)
	if !ok {
		return nil
	}
	paid, err := time.Parse(time.RFC3339, at)
	require.NoError(t, err)
	return &paid
}

func TestProviderReads(t *testing.T) {
	t.Run("OR-J60-S01/a-claim-whose-read-holds-only-declines-is-paid-by-the-charge-read-back", func(t *testing.T) {
		c := newClaimWorld(t)
		armDestructive(t, c.a, true)
		m := c.schedule(t, c.now.Add(-60*claimDay), c.now.Add(3*claimDay))
		// The member last paid 25 days ago; NMI declined every cycle since.
		paying := c.p.core.AddScheduleSale(m.schedule, c.now.Add(-25*claimDay))
		for _, d := range []time.Duration{-18, -11, -4} {
			c.decline(m, c.now.Add(d*claimDay))
		}
		claim := c.now.Add(200 * claimDay)
		res := c.importBook(t, c.liveBook(m, claim))
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		id := uuid.UUID(onlySubscription(t, c.a.alpha, m.customer).ID)

		quietFleet(t, c.a.world)
		require.Eventually(t, func() bool {
			return c.count(t, "reconciliation_findings", "finding_type = 'life.import.paid_through_refuted' AND subject_key = $2", "subscription:"+id.String()) == 1
		}, 20*time.Second, 20*time.Millisecond, "NMI's payments refute the claim")
		paid := c.refutedThrough(t, id)
		require.NotNil(t, paid, "what the payments cover is read back to the charge that paid it")
		require.WithinDuration(t, paying.At.Add(7*claimDay), *paid, time.Second, "a cycle from the paying charge, never the read's floor")
		require.Equal(t, 1, c.count(t, "subscriptions", "id = $2 AND current_period_starts_at"+near, id, paying.At), "the period starts at the paying charge's own date")
	})

	t.Run("OR-J60-S02/a-schedule-whose-whole-record-holds-no-approved-charge-leaves-the-claim-standing", func(t *testing.T) {
		c := newClaimWorld(t)
		armDestructive(t, c.a, true)
		m := c.schedule(t, c.now.Add(-30*claimDay), c.now.Add(3*claimDay))
		c.decline(m, c.now.Add(-11*claimDay))
		c.decline(m, c.now.Add(-4*claimDay))
		vault := c.p.core.Vault(m.vault)
		claim := c.now.Add(200 * claimDay)
		// The book holds the member and the claim, no charge.
		res := c.importBook(t, billing.DeclaredBilling{AsOf: c.now, DefaultPSP: billing.PSPRef{Key: "nmi"},
			Customers: []billing.DeclaredCustomer{{Customer: m.customer}},
			PaymentMethods: []billing.DeclaredPaymentMethod{{Customer: m.customer, Rail: "nmi", RailCustomerRef: m.vault, RailMethodRef: vault.BillingID, CreatedAt: m.start,
				Card: &billing.CardDetails{Brand: ptr("visa"), Last4: ptr("4242")}}},
			Subscriptions: []billing.DeclaredSubscription{{SourceID: "legacy-" + m.schedule, Customer: m.customer, Price: c.price, Rail: "nmi", RailSubscriptionID: m.schedule,
				StartedAt: m.start, PaidThrough: &claim, PaymentMethod: &billing.PaymentMethodRef{Rail: "nmi", RailCustomerRef: m.vault, RailMethodRef: vault.BillingID},
				AcceptedSchedule: c.weekly(m)}}})
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		sub := onlySubscription(t, c.a.alpha, m.customer)
		id := uuid.UUID(sub.ID)

		quietFleet(t, c.a.world)
		require.Eventually(t, func() bool {
			return c.count(t, "reconciliation_findings", "finding_type = 'life.import.paid_through_refuted' AND subject_key = $2", "subscription:"+id.String()) == 1
		}, 20*time.Second, 20*time.Millisecond, "the merchant is told NMI records no payment of it")
		require.Nil(t, c.refutedThrough(t, id), "no paid-through is made up from the read's floor")
		read := onlySubscription(t, c.a.alpha, m.customer)
		require.Equal(t, billing.SubscriptionUnverified, read.Status)
		require.True(t, read.CurrentPeriodEndsAt.Equal(claim), "the claim stands: %s", read.CurrentPeriodEndsAt)
		require.Equal(t, 1, c.count(t, "subscription_paid_through_claims", "subscription_id = $2", sub.ID.UUID()))
		require.True(t, entitled(t, c.a.alpha, m.customer, "nmi:member"), "unverified keeps access")
	})

	t.Run("OR-J60-S03/a-claimed-end-nmi-charged-after-on-a-deleted-schedule-is-not-revived", func(t *testing.T) {
		c := newClaimWorld(t)
		m := c.schedule(t, c.now.Add(-21*claimDay), c.now.Add(7*claimDay))
		// NMI charged the schedule after the end the source claims, then the
		// schedule was deleted: nothing states a period it is live for.
		c.p.core.AddScheduleSale(m.schedule, m.start.Add(14*claimDay))
		c.p.core.AddScheduleSale(m.schedule, c.now.Add(-claimDay))
		c.p.core.DeleteSchedule(m.schedule)
		c.land(t, "unknown", m)
		sub := c.imported(t, m)

		fleet := quietFleet(t, c.a.world)
		catchUpsSettled(t, fleet)
		require.Eventually(t, func() bool {
			return c.count(t, "reconciliation_findings", "finding_type = 'life.import.end_contradicted' AND subject_key = $2", "subscription:"+sub.ID.UUID().String()) == 1
		}, 20*time.Second, 20*time.Millisecond, "the merchant is told NMI charged it after its end")
		kept := onlySubscription(t, c.a.alpha, m.customer)
		require.Equal(t, billing.SubscriptionCanceled, kept.Status, "a deleted schedule is not made live on a computed period")
		require.NotNil(t, kept.EndedAt)
		require.True(t, kept.EndedAt.Equal(m.end), "its end stands: %s", kept.EndedAt)
		require.Equal(t, false, c.findingEvidence(t, "life.import.end_contradicted", sub.ID.UUID())["live"])
	})

	t.Run("OR-J60-S04/nmis-schedule-start-after-an-earlier-sale-of-its-customer-is-a-bound-not-the-start", func(t *testing.T) {
		c := newClaimWorld(t)
		created := c.now.Add(-10 * claimDay)
		paid := c.now.Add(4 * claimDay)
		renewed := paid.Add(-7 * claimDay)
		m := c.schedule(t, created, paid)
		// The member signed up with a sale on the card two days before NMI's
		// schedule began; the book kept only the latest renewal.
		signup := c.p.core.AddSale(nmimock.Sale{Vault: m.vault, Amount: "10.00", At: created.Add(-2 * claimDay)})
		res := c.importJSONBook(t, c.startlessBook(t, m, "late-schedule", paid, &renewed))
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		id := uuid.UUID(onlySubscription(t, c.a.alpha, m.customer).ID)
		require.Equal(t, 1, c.count(t, "subscriptions", "id = $2 AND started_at IS NULL AND first_seen_at"+near, id, renewed))

		fleet := quietFleet(t, c.a.world)
		wakeJobs(t, fleet, "openrails.import_recovery")
		require.Eventually(t, func() bool {
			_, read := c.findingEvidence(t, "life.import.start_unknown", id)["earlier_sale"]
			return read
		}, 20*time.Second, 20*time.Millisecond, "the recovery read NMI's start and the earlier sale")
		began := created.UTC().Truncate(24 * time.Hour)
		require.Equal(t, 1, c.count(t, "subscriptions", "id = $2 AND started_at IS NULL AND first_seen_at = $3", id, began),
			"the schedule's start is no signup: it bounds the start, which stays unknown")
		evidence := c.findingEvidence(t, "life.import.start_unknown", id)
		require.Equal(t, signup.TransactionID, evidence["earlier_sale"].(map[string]any)["transaction_id"])
		require.Contains(t, evidence, "provider_start")
		require.Equal(t, 1, c.count(t, "reconciliation_findings", "finding_type = 'life.import.start_unknown' AND subject_key = $2 AND resolved_at IS NULL", "subscription:"+id.String()))
		kinds := c.movementKinds(t, m.customer)
		require.Equal(t, []string{"opening"}, kindsOf(kinds), "never new MRR at the schedule's start")
		require.True(t, kinds["opening"].Equal(began), "the opening moves to the earlier bound: %s", kinds["opening"])
	})
}

func TestPSPImportReads(t *testing.T) {
	only := func(t *testing.T, iw *importWorld, who billing.CustomerID) billing.Subscription {
		t.Helper()
		subs := iw.subscriptions(t, who)
		require.Len(t, subs, 1)
		return subs[0]
	}

	t.Run("OR-J60-S05/an-inferred-schedule-spans-its-declined-months-and-a-vault-nmi-lists-infers-none", func(t *testing.T) {
		iw := bootImportWorld(t, "nmi")
		iw.api = iw.alpha
		day := 24 * time.Hour
		start := iw.clock.Now().Add(-200 * day).Truncate(day)
		iw.nmi.AddPlan(nmimock.Plan{ID: "gold", Name: "Gold", Amount: "20.00", Days: 30})
		iw.nmi.AddPlan(nmimock.Plan{ID: "silver", Name: "Silver", Amount: "10.00", Days: 30})
		// Alice's deleted schedule billed three months, declined the fourth
		// and billed the fifth: one schedule failing to collect once.
		vault := iw.nmi.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		iw.nmi.EditVault(vault, func(v *nmimock.Vault) { v.Email = iw.alice.Email })
		gone := iw.nmi.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "gold", Amount: "20.00", Days: 30, Created: start, NextBilling: start.Add(150 * day), Order: "invoice-gone"})
		var sales []nmimock.Sale
		for _, d := range []time.Duration{0, 30, 60, 120} {
			sales = append(sales, iw.nmi.AddScheduleSale(gone, start.Add(d*day)))
		}
		iw.nmi.AddSale(nmimock.Sale{Vault: vault, Amount: "20.00", OrderID: "invoice-gone", ScheduleID: gone, At: start.Add(90 * day), Declined: "202"})
		iw.nmi.DeleteSchedule(gone)
		// Bob's card bills two live schedules whose sales name neither
		// schedule nor order: nothing tells whose a sale is.
		shared := iw.nmi.AddVault(nmimock.Card{Brand: "visa", Last4: "1111"})
		iw.nmi.EditVault(shared, func(v *nmimock.Vault) { v.Email = iw.bob.Email })
		recent := iw.clock.Now().Add(-20 * day).Truncate(day)
		goldLive := iw.nmi.AddSchedule(nmimock.Schedule{Vault: shared, Plan: "gold", Amount: "20.00", Days: 30, Created: recent.Add(-30 * day), NextBilling: recent.Add(30 * day)})
		silverLive := iw.nmi.AddSchedule(nmimock.Schedule{Vault: shared, Plan: "silver", Amount: "10.00", Days: 30, Created: recent.Add(-30 * day), NextBilling: recent.Add(30 * day)})
		for _, id := range []string{goldLive, silverLive} {
			iw.nmi.AddScheduleSale(id, recent.Add(-30*day))
			iw.nmi.AddScheduleSale(id, recent)
		}
		iw.start(t)

		since := start.Add(-day)
		imp := iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "nmi"}, HistorySince: &since})
		for _, key := range []string{"gold", "silver"} {
			_, err := iw.api.CreateProduct(t.Context(), billing.CreateProductParams{Key: key, DisplayName: key, Entitlements: []string{"member:" + key}})
			require.NoError(t, err)
			_, err = iw.api.CreateProviderPrice(t.Context(), billing.CreateProviderPriceParams{ProductKey: key, Key: "nmi-" + key, PSP: "nmi", PlanID: key})
			require.NoError(t, err)
		}
		require.NoError(t, iw.link(t, imp.ID, billing.LinkPSPImportParams{}))
		recs := iw.apply(t, imp.ID)
		ref := "inferred:" + sales[0].TransactionID
		require.Equal(t, billing.PSPImportImported, recs[ref].State, "%v", deref(recs[ref].Reason))

		sub := only(t, iw, customerOf(iw.alice))
		require.Equal(t, ref, *sub.RailSubscriptionID, "a declined month splits no schedule into a churn and a reactivation")
		require.NotNil(t, sub.CancelType)
		require.Equal(t, "unknown", *sub.CancelType, "NMI records no reason a deleted schedule ended: it stays unknown, never the provider's")
		page, err := iw.alpha.ListPayments(t.Context(), billing.PaymentListParams{CustomerID: customerOf(iw.alice), PageRequest: billing.PageRequest{Limit: 100}})
		require.NoError(t, err)
		require.Len(t, page.Items, 4, "every sale of the run is its payment")

		bobs := iw.subscriptions(t, customerOf(iw.bob))
		require.Len(t, bobs, 2, "the listed schedules, and no inferred twin of either")
		for _, s := range bobs {
			require.NotNil(t, s.RailSubscriptionID)
			require.Contains(t, []string{goldLive, silverLive}, *s.RailSubscriptionID)
		}
	})

	t.Run("OR-J60-S06/a-stripe-subscription-that-ended-before-the-history-read-ends-undated-not-at-its-start", func(t *testing.T) {
		iw := bootImportWorldDeclaring(t, true, func(w *world) { w.clock.Advance(-200 * 24 * time.Hour) }, "stripe")
		iw.api = iw.alpha
		iw.stripe.AddProduct("prod_basic", "Basic")
		iw.stripe.AddPrice(stripemock.Price{ID: "price_basic", Product: "prod_basic", Amount: 999, Interval: "month"})
		day := 24 * time.Hour
		t0 := iw.clock.Now().Truncate(time.Second)
		at := func(d time.Duration) { iw.clock.Advance(t0.Add(d).Sub(iw.clock.Now())) }
		// Carol paid two months, then went unpaid: Stripe states no end.
		carol := iw.stripe.AddSubscription(iw.stripe.AddCustomer(iw.alice.Email, "Alice", nil), "pm_alice", "price_basic", 999, t0, t0.Add(30*day))
		at(30 * day)
		iw.stripe.RenewSubscription(carol, true)
		at(60 * day)
		iw.stripe.RenewSubscription(carol, false)
		at(65 * day)
		iw.stripe.SetSubscriptionStatus(carol, "unpaid", false)
		at(150 * day)
		iw.start(t)

		// The history read begins long after her last charge.
		since := t0.Add(100 * day)
		imp := iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "stripe"}, HistorySince: &since})
		_, err := iw.api.CreateProduct(t.Context(), billing.CreateProductParams{Key: "basic", DisplayName: "Basic", Entitlements: []string{"member:basic"}})
		require.NoError(t, err)
		_, err = iw.api.CreateProviderPrice(t.Context(), billing.CreateProviderPriceParams{ProductKey: "basic", Key: "stripe-basic", PSP: "stripe", PriceID: "price_basic"})
		require.NoError(t, err)
		require.NoError(t, iw.link(t, imp.ID, billing.LinkPSPImportParams{}))
		recs := iw.apply(t, imp.ID)
		require.Equal(t, billing.PSPImportImported, recs[carol].State, "%v", deref(recs[carol].Reason))

		sub := only(t, iw, customerOf(iw.alice))
		require.Equal(t, billing.SubscriptionCanceled, sub.Status)
		require.True(t, t0.Equal(*sub.StartedAt))
		require.Nil(t, sub.EndedAt, "a read that holds none of its charges dates no end, least of all its start")
		var undated int
		require.NoError(t, iw.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+iw.table("subscriptions")+" WHERE merchant_id = $1 AND id = $2 AND ended_at IS NULL AND last_seen_at IS NOT NULL",
			iw.alpha.MerchantID().UUID(), sub.ID.UUID()).Scan(&undated))
		require.Equal(t, 1, undated, "bounded by the latest evidence it was live")
		require.False(t, iw.entitled(t, customerOf(iw.alice), "member:basic"))
	})

	t.Run("OR-J60-S07/a-ccbill-members-accepted-schedule-bills-every-day-count-ccbill-states", func(t *testing.T) {
		iw := bootImportWorld(t, "ccbill")
		iw.api = iw.alpha
		day := 24 * time.Hour
		now := iw.clock.Now()
		signup := now.Add(-10 * day).Truncate(day).Add(10 * time.Hour)
		gina := authtest.NewUser(t, iw.auth)
		// CCBill states a 28-day rebill; the merchant's price is monthly.
		next := signup.Add(28 * day)
		sub := iw.ccbill.AddMember(ccbillmock.Member{Username: gina.Username, Email: gina.Email, Signup: signup, Rebill: &next})
		iw.ccbill.AddSignup(ccbillmock.Signup{SubscriptionID: sub, Username: gina.Username, Email: gina.Email, At: signup, Recurring: "23.00", RecurringDays: 28})
		iw.start(t)

		since := signup.Add(-time.Hour)
		imp := iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "ccbill"}, HistorySince: &since})
		_, err := iw.api.CreateProduct(t.Context(), billing.CreateProductParams{Key: "premium", DisplayName: "Premium", Entitlements: []string{"member:premium"}})
		require.NoError(t, err)
		_, err = iw.api.CreateProviderPrice(t.Context(), billing.CreateProviderPriceParams{ProductKey: "premium", Key: "ccbill-23", PSP: "ccbill",
			FlexID: "681cb38f-afb9-4665-931f-2b896072178a", RecurringBillingOptionID: "0000000023", UnitAmount: ptr(int64(23_000_000)), Currency: "USD", BillingIntervalHours: ptr(720)})
		require.NoError(t, err)
		require.NoError(t, iw.link(t, imp.ID, billing.LinkPSPImportParams{}))
		recs := iw.apply(t, imp.ID)
		require.Equal(t, billing.PSPImportImported, recs[sub].State, "%v", deref(recs[sub].Reason))

		member := only(t, iw, customerOf(gina))
		var hours, months int
		require.NoError(t, iw.pool.QueryRow(t.Context(), "SELECT cadence_hours, cadence_months FROM "+iw.table("provider_schedules")+" WHERE merchant_id = $1 AND subscription_id = $2",
			iw.alpha.MerchantID().UUID(), member.ID.UUID()).Scan(&hours, &months))
		require.Equal(t, 28*24, hours, "CCBill's stated days, not the price's interval")
		require.Zero(t, months)
	})

	t.Run("OR-J60-S08/a-stripe-subscription-recorded-late-keeps-stripes-start-and-announces-nothing", func(t *testing.T) {
		tw := newTrailWorld(t, "stripe")
		tw.stripe.AddProduct("prod_gold", "Gold")
		tw.stripe.AddPrice(stripemock.Price{ID: "price_gold", Product: "prod_gold", Amount: 1500, Interval: "month"})
		product := tw.stripeProduct(t, "gold", "member:gold")
		tw.mapStripe(t, product, "stripe-gold", "price_gold")
		// Bob has paid Stripe for three months; OpenRails first records him
		// once his customer is linked.
		start := tw.clock.Now().Add(-61 * 24 * time.Hour).Truncate(time.Second)
		customer := tw.stripe.AddCustomer(tw.bob.Email, "Bob", nil)
		sub := tw.stripe.AddSubscription(customer, "pm_bob", "price_gold", 1500, start, start.Add(720*time.Hour))
		tw.stripe.RenewSubscription(sub, true)
		tw.stripe.RenewSubscription(sub, true)
		tw.invoicePaid(t, sub)
		completedOnce(t, tw.fleet, kindConverge)
		require.Equal(t, billing.ParkCustomerUnlinked, openPark(t, tw.parks(t, billing.ParkedSubscriptionListParams{}), sub).Reason)

		tw.send(t, "checkout.session.completed", stripemock.Object{"id": "cs_link_bob", "object": "checkout.session", "mode": "setup", "status": "complete",
			"customer": customer, "metadata": map[string]string{"user_id": tw.bob.ID}})
		completedOnce(t, tw.fleet, kindConverge)
		subs := tw.subscriptions(t, customerOf(tw.bob))
		require.Len(t, subs, 1)
		require.NotNil(t, subs[0].StartedAt)
		require.True(t, start.Equal(*subs[0].StartedAt), "Stripe's start, not its current period's: %s", subs[0].StartedAt)
		require.True(t, tw.entitled(t, customerOf(tw.bob), "member:gold"))
		var started int
		require.NoError(t, tw.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+tw.table("notification_events")+" WHERE merchant_id = $1 AND customer_id = $2 AND event_type = 'premium_started'",
			tw.alpha.MerchantID().UUID(), customerOf(tw.bob).UUID()).Scan(&started))
		require.Zero(t, started, "a membership that began months ago is not announced as started")
	})
}
