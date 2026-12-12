//go:build integration

package critical_test

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/authtest"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/ccbillmock"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/stripemock"
)

// An import lands what ended before it canceled at the provider's own
// dates and for its reason where the provider states them, and nothing is
// canceled at the provider (the world's cleanup proves no write).
func TestPSPImportHistory(t *testing.T) {
	ended := func(t *testing.T, sub billing.Subscription, end, canceled time.Time, kind string) {
		t.Helper()
		require.Equal(t, billing.SubscriptionEnded, sub.Status)
		if end.IsZero() {
			require.Nil(t, sub.EndedAt, "the provider dated no end")
		} else {
			require.NotNil(t, sub.EndedAt)
			require.True(t, end.Equal(*sub.EndedAt), "ended %s, want %s", *sub.EndedAt, end)
		}
		if canceled.IsZero() {
			require.Nil(t, sub.CanceledAt, "the provider dated no cancel")
		} else {
			require.NotNil(t, sub.CanceledAt)
			require.True(t, canceled.Equal(*sub.CanceledAt), "canceled %s, want %s", *sub.CanceledAt, canceled)
		}
		require.NotNil(t, sub.CancelType)
		require.Equal(t, kind, string(*sub.CancelType))
	}
	only := func(t *testing.T, iw *importWorld, who billing.CustomerID) billing.Subscription {
		t.Helper()
		subs := iw.subscriptions(t, who)
		require.Len(t, subs, 1)
		return subs[0]
	}
	t.Run("OR-J38-S14/stripe-ended-subscriptions-land-at-their-own-dates-for-their-reason", func(t *testing.T) {
		iw := bootImportWorldDeclaring(t, true, nil, "stripe")
		iw.api = iw.alpha
		iw.stripe.AddProduct("prod_basic", "Basic")
		iw.stripe.AddPrice(stripemock.Price{ID: "price_basic", Product: "prod_basic", Amount: 999, Interval: "month"})
		iw.stripe.AddPrice(stripemock.Price{ID: "price_plus", Product: "prod_basic", Amount: 1499, Interval: "month"})
		carol := authtest.NewUser(t, iw.auth)
		day := 24 * time.Hour
		t0 := iw.clock.Now().Truncate(time.Second)
		at := func(d time.Duration) { iw.clock.advanceTo(t0.Add(d)) }
		// Alice pays two months, moves to Plus, pays it, then her renewal
		// fails and Stripe ends the subscription for it.
		alice := iw.stripe.AddSubscription(iw.stripe.AddCustomer(iw.alice.Email, "Alice", nil), "pm_alice", "price_basic", 999, t0, t0.Add(30*day))
		// Carol pays two months, then goes unpaid: Stripe keeps cutting draft
		// invoices and never states an end.
		carolSub := iw.stripe.AddSubscription(iw.stripe.AddCustomer(carol.Email, "Carol", nil), "pm_carol", "price_basic", 999, t0, t0.Add(30*day))
		// Bob subscribes, then cancels at once mid-period.
		at(5 * day)
		bob := iw.stripe.AddSubscription(iw.stripe.AddCustomer(iw.bob.Email, "Bob", nil), "pm_bob", "price_basic", 999, t0.Add(5*day), t0.Add(35*day))
		at(15 * day)
		iw.stripe.CancelSubscription(bob)
		at(30 * day)
		iw.stripe.RenewSubscription(alice, true)
		iw.stripe.RenewSubscription(carolSub, true)
		at(40 * day)
		iw.stripe.PortalPriceChangePaid(alice, "price_plus", 1499, 500)
		at(60 * day)
		iw.stripe.RenewSubscription(alice, true)
		iw.stripe.RenewSubscription(carolSub, false)
		at(65 * day)
		iw.stripe.SetSubscriptionStatus(carolSub, "unpaid", false)
		at(90 * day)
		iw.stripe.RenewSubscription(alice, false)
		iw.stripe.DraftRenewal(carolSub)
		at(95 * day)
		iw.stripe.EndSubscription(alice, "payment_failed")
		at(200 * day)
		iw.start(t)

		imp := iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "stripe"}})
		_, err := invoke[*billing.Product](t.Context(), iw.api, "CreateProduct", billing.CreateProductParams{Key: "basic", DisplayName: "Basic", Entitlements: []string{"member:basic"}})
		require.NoError(t, err)
		prices := map[string]*billing.Price{}
		for _, stripePrice := range []string{"price_basic", "price_plus"} {
			prices[stripePrice], err = invoke[*billing.Price](t.Context(), iw.api, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductKey: "basic", Key: "stripe-" + stripePrice, PSP: "stripe", PriceID: stripePrice})
			require.NoError(t, err)
		}
		require.NoError(t, iw.link(t, imp.ID, billing.LinkPSPImportParams{}))
		recs := iw.apply(t, imp.ID)
		for _, ref := range []string{alice, bob, carolSub} {
			requireLanded(t, recs[ref])
		}

		a := only(t, iw, customerOf(iw.alice))
		ended(t, a, t0.Add(95*day), t0.Add(95*day), "expired")
		require.Equal(t, prices["price_plus"].ID, *a.PriceID, "it ended on the price it last billed")
		b := only(t, iw, customerOf(iw.bob))
		ended(t, b, t0.Add(15*day), t0.Add(15*day), "user")
		// Stripe states why Carol's ended, not when.
		c := only(t, iw, customerOf(carol))
		ended(t, c, time.Time{}, time.Time{}, "expired")

		for _, who := range []billing.CustomerID{customerOf(iw.alice), customerOf(iw.bob), customerOf(carol)} {
			payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), iw.alpha, "ListPayments", billing.PaymentListParams{CustomerID: who})
			require.NoError(t, err)
			require.Empty(t, payments.Items, "an import lands no charge")
		}
		for _, who := range []billing.CustomerID{customerOf(iw.alice), customerOf(iw.bob), customerOf(carol)} {
			require.False(t, iw.entitled(t, who, "member:basic"), "an ended subscription grants nothing now")
		}
	})

	t.Run("OR-J38-S15/ccbill-members-who-left-land-from-signup-to-expiry-with-their-rebills", func(t *testing.T) {
		iw := bootImportWorld(t, "ccbill")
		iw.api = iw.alpha
		day := 24 * time.Hour
		now := iw.clock.Now()
		t0 := now.Add(-120 * day).Truncate(day).Add(10 * time.Hour)
		dayEnd := func(d time.Duration) time.Time { return t0.Add(d).Truncate(day).Add(day - time.Second) }
		dayOf := func(d time.Duration) time.Time { return t0.Add(d).Truncate(day) }
		dana, erin, frank, gina := authtest.NewUser(t, iw.auth), authtest.NewUser(t, iw.auth), authtest.NewUser(t, iw.auth), authtest.NewUser(t, iw.auth)
		signup := func(u authtest.User, d time.Duration) string {
			return iw.ccbill.AddSignup(ccbillmock.Signup{Username: u.Username, Email: u.Email, At: t0.Add(d), Initial: "2.95", InitialDays: 2, Recurring: "23.00", RecurringDays: 30})
		}
		// Dana rebills twice, cancels, and her paid time runs out.
		danaSub := signup(dana, 0)
		for _, d := range []time.Duration{30 * day, 60 * day} {
			iw.ccbill.AddRebill(ccbillmock.Rebill{SubscriptionID: danaSub, At: t0.Add(d), Amount: "23.00"})
		}
		iw.ccbill.AddCancellation(ccbillmock.Cancellation{SubscriptionID: danaSub, At: t0.Add(75 * day), Expires: t0.Add(90 * day)})
		iw.ccbill.AddExpiry(ccbillmock.Expiry{SubscriptionID: danaSub, Expires: t0.Add(90 * day), Canceled: ptr(t0.Add(75 * day))})
		// Erin's second rebill fails: she expires without canceling.
		erinSub := signup(erin, 5*day)
		iw.ccbill.AddRebill(ccbillmock.Rebill{SubscriptionID: erinSub, At: t0.Add(35 * day), Amount: "23.00"})
		iw.ccbill.AddExpiry(ccbillmock.Expiry{SubscriptionID: erinSub, Expires: t0.Add(65 * day)})
		// Frank cancels in his first days, never rebilling: his signup's
		// terms price him.
		frankSub := signup(frank, 10*day)
		iw.ccbill.AddCancellation(ccbillmock.Cancellation{SubscriptionID: frankSub, At: t0.Add(11 * day), Expires: t0.Add(12 * day)})
		iw.ccbill.AddExpiry(ccbillmock.Expiry{SubscriptionID: frankSub, Expires: t0.Add(12 * day), Canceled: ptr(t0.Add(11 * day))})
		// Gina is still a member.
		next := now.Add(10 * day)
		ginaSub := iw.ccbill.AddMember(ccbillmock.Member{Username: gina.Username, Email: gina.Email, Signup: t0.Add(20 * day), Rebill: &next})
		iw.ccbill.AddSignup(ccbillmock.Signup{SubscriptionID: ginaSub, Username: gina.Username, Email: gina.Email, At: t0.Add(20 * day), Recurring: "23.00", RecurringDays: 30})
		iw.ccbill.AddRebill(ccbillmock.Rebill{SubscriptionID: ginaSub, At: now.Add(-20 * day), Amount: "23.00"})
		iw.start(t)

		// Members who left are read only as far back as the history.
		since := t0.Add(-time.Hour)
		imp := iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "ccbill"}, HistorySince: &since})
		_, err := invoke[*billing.Product](t.Context(), iw.api, "CreateProduct", billing.CreateProductParams{Key: "premium", DisplayName: "Premium", Entitlements: []string{"member:premium"}})
		require.NoError(t, err)
		premium, err := invoke[*billing.Price](t.Context(), iw.api, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductKey: "premium", Key: "ccbill-23", PSP: "ccbill",
			FlexID: "681cb38f-afb9-4665-931f-2b896072178a", RecurringBillingOptionID: "0000000023", UnitAmount: ptr(decUSD(23_000_000)), Currency: "USD", BillingIntervalHours: ptr(720)})
		require.NoError(t, err)
		require.NoError(t, iw.link(t, imp.ID, billing.LinkPSPImportParams{}))
		recs := iw.apply(t, imp.ID)
		for _, ref := range []string{danaSub, erinSub, frankSub, ginaSub} {
			requireLanded(t, recs[ref])
		}

		d := only(t, iw, customerOf(dana))
		ended(t, d, dayEnd(90*day), dayOf(75*day), "user")
		require.Equal(t, premium.ID, *d.PriceID)
		e := only(t, iw, customerOf(erin))
		ended(t, e, dayEnd(65*day), time.Time{}, "unknown")
		f := only(t, iw, customerOf(frank))
		ended(t, f, dayEnd(12*day), dayOf(11*day), "user")
		require.Equal(t, premium.ID, *f.PriceID, "priced by the terms he signed up for")
		for _, who := range []billing.CustomerID{customerOf(dana), customerOf(erin), customerOf(frank)} {
			require.False(t, iw.entitled(t, who, "member:premium"))
			payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), iw.alpha, "ListPayments", billing.PaymentListParams{CustomerID: who})
			require.NoError(t, err)
			require.Empty(t, payments.Items, "an import lands no rebill")
		}
		require.NotEqual(t, billing.SubscriptionEnded, only(t, iw, customerOf(gina)).Status, "Gina is still a member")

		// One request a day reads every kind of history.
		exports := 0
		for _, r := range iw.ccbill.Requests() {
			if r.Start.IsZero() {
				continue
			}
			exports++
			// The pull's history, or the read dating what it landed, which
			// reads chargebacks (and refunds under psp_history) too.
			require.Contains(t, []string{
				"NEW,REBILL,CANCELLATION,EXPIRE",
				"NEW,REBILL,CANCELLATION,EXPIRE,CHARGEBACK",
				"NEW,REBILL,CANCELLATION,EXPIRE,REFUND,CHARGEBACK",
			}, r.Types)
			require.LessOrEqual(t, r.End.Sub(r.Start), day-time.Second)
		}
		require.Positive(t, exports)
	})

	t.Run("OR-J38-S16/a-paused-nmi-schedule-reconciles-by-settled-paid-through", func(t *testing.T) {
		iw := bootImportWorld(t, "nmi")
		iw.api = iw.alpha
		day := 24 * time.Hour
		now := iw.clock.Now().Truncate(day)
		start := now.Add(-150 * day)
		paidThroughExpired := start.Add(60 * day)
		rollingFuture := now.Add(45 * day)

		recentStart := now.Add(-10 * day)
		paidThroughLive := recentStart.Add(30 * day)
		rollingFarFuture := now.Add(90 * day)

		iw.nmi.AddPlan(nmimock.Plan{ID: "gold", Name: "Gold", Amount: "20.00", Days: 30})
		aliceVault := iw.nmi.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		iw.nmi.EditVault(aliceVault, func(v *nmimock.Vault) { v.Email = iw.alice.Email })
		expiredSched := iw.nmi.AddSchedule(nmimock.Schedule{Vault: aliceVault, Plan: "gold", Amount: "20.00", Days: 30, Created: start, NextBilling: rollingFuture,
			Order: "invoice-gold-" + aliceVault, Paused: true})
		iw.nmi.AddScheduleSale(expiredSched, start)
		iw.nmi.AddScheduleSale(expiredSched, start.Add(30*day))

		bobVault := iw.nmi.AddVault(nmimock.Card{Brand: "visa", Last4: "1881"})
		iw.nmi.EditVault(bobVault, func(v *nmimock.Vault) { v.Email = iw.bob.Email })
		liveSched := iw.nmi.AddSchedule(nmimock.Schedule{Vault: bobVault, Plan: "gold", Amount: "20.00", Days: 30, Created: recentStart, NextBilling: rollingFarFuture,
			Order: "invoice-gold-" + bobVault, Paused: true})
		iw.nmi.AddScheduleSale(liveSched, recentStart)
		iw.start(t)

		imp := iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "nmi"}})
		_, err := invoke[*billing.Product](t.Context(), iw.api, "CreateProduct", billing.CreateProductParams{Key: "gold", DisplayName: "Gold", Entitlements: []string{"member:gold"}})
		require.NoError(t, err)
		_, err = invoke[*billing.Price](t.Context(), iw.api, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductKey: "gold", Key: "nmi-gold", PSP: "nmi", PlanID: "gold"})
		require.NoError(t, err)
		require.NoError(t, iw.link(t, imp.ID, billing.LinkPSPImportParams{}))
		applied := iw.apply(t, imp.ID)
		requireLanded(t, applied[expiredSched])
		requireLanded(t, applied[liveSched])
		iw.settled(t, imp.ID, expiredSched, liveSched)
		// settlePSPRead marks import_records read before applyVerified finishes;
		// wait until the psp_reads batch clears both subscriptions.
		eventually(t, func() bool {
			var openReads int
			err := iw.pool.QueryRow(t.Context(),
				"SELECT count(*) FROM "+pgx.Identifier{iw.schema, "psp_reads"}.Sanitize()+" WHERE merchant_id = $1",
				iw.alpha.MerchantID().UUID()).Scan(&openReads)
			return err == nil && openReads == 0
		}, 30*time.Second, 50*time.Millisecond, "psp_reads settles both paused schedules")

		// Owner decision (2026-12-12): externally paused NMI schedules never
		// trust rolling next_billing_at; paid_through <= now ends as
		// provider_ended at paid_through and queues provider_cancel cleanup.
		expiredSub := only(t, iw, customerOf(iw.alice))
		require.Equal(t, billing.SubscriptionEnded, expiredSub.Status)
		require.NotNil(t, expiredSub.SubStatus)
		require.Equal(t, billing.SubStatusProviderEnded, *expiredSub.SubStatus)
		require.NotNil(t, expiredSub.CancelType)
		require.Equal(t, billing.CancelTypeProvider, *expiredSub.CancelType)
		require.NotNil(t, expiredSub.EndedAt)
		require.True(t, paidThroughExpired.Equal(*expiredSub.EndedAt), "ended_at must equal settled paid_through %s, got %s", paidThroughExpired, *expiredSub.EndedAt)
		require.NotNil(t, expiredSub.StartedAt, "NMI's record states its start")
		require.True(t, start.Equal(*expiredSub.StartedAt))
		require.False(t, iw.entitled(t, customerOf(iw.alice), "member:gold"))

		// paid_through > now stays active with cancel_at_period_end through
		// settled paid_through (never rolling next_billing_at) and keeps access.
		liveSub := only(t, iw, customerOf(iw.bob))
		require.Equal(t, billing.SubscriptionActive, liveSub.Status)
		require.True(t, liveSub.CancelAtPeriodEnd)
		require.NotNil(t, liveSub.CancelType)
		require.Equal(t, billing.CancelTypeProvider, *liveSub.CancelType)
		require.Nil(t, liveSub.EndedAt)
		require.NotNil(t, liveSub.CurrentPeriodStartsAt)
		require.True(t, recentStart.Equal(*liveSub.CurrentPeriodStartsAt))
		require.NotNil(t, liveSub.CurrentPeriodEndsAt)
		require.True(t, paidThroughLive.Equal(*liveSub.CurrentPeriodEndsAt), "current_period_ends_at must equal settled paid_through %s, not rolling %s (got %s)", paidThroughLive, rollingFarFuture, *liveSub.CurrentPeriodEndsAt)
		require.True(t, iw.entitled(t, customerOf(iw.bob), "member:gold"))

		// Both dead paused NMI schedules queue provider_cancel cleanup actions.
		for _, subID := range []billing.SubscriptionID{expiredSub.ID, liveSub.ID} {
			var queued int
			require.NoError(t, iw.pool.QueryRow(t.Context(),
				"SELECT count(*) FROM "+pgx.Identifier{iw.schema, "actions"}.Sanitize()+" WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = 'provider_cancel'",
				iw.alpha.MerchantID().UUID(), subID.UUID()).Scan(&queued))
			require.Equal(t, 1, queued, "paused schedule %s must queue provider_cancel cleanup", subID)
		}
	})
}
