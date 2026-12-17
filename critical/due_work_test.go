//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/ccbillmock"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventlog"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/reconcile/converge"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// customerConvergeJobs counts the customer's queued convergence jobs.
func customerConvergeJobs(t *testing.T, w *world, customer billing.CustomerID) int {
	t.Helper()
	var n int
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema + "_river", "river_job"}.Sanitize()+
		" WHERE kind = 'openrails.customer_converge' AND args->>'customer_id' = $1", customer.UUID().String()).Scan(&n))
	return n
}

// accessEndedNotices counts the customer's access-ended notices.
func accessEndedNotices(t *testing.T, w *world, customer billing.CustomerID) int {
	t.Helper()
	var n int
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema, "eventlog_events"}.Sanitize()+
		" WHERE source = 'notification' AND subject_id = $1 AND event_type = 'subscription_ended'", customer.UUID().String()).Scan(&n))
	return n
}

// stripePastDueMembership imports a Stripe subscription whose provider is
// still dunning it: past_due, as Stripe's read states it, Stripe's own
// retries unknown to OpenRails.
func stripePastDueMembership(t *testing.T, configure ...func(*world)) (*authorityWorld, *stripeAccounts, *billing.Subscription) {
	t.Helper()
	var accounts *stripeAccounts
	a := newAuthorityWorld(t, func(w *world) {
		accounts = newStripeAccounts(t, w, "sk_test_old")
		w.posture = "full"
		m := cfgMerchant(w.cfg, "alpha")
		m.PSPs = billing.PSPs{"old": stripePSP("acct_old", "sk_test_old", false)}
		setCfgMerchant(&w.cfg, "alpha", m)
		for _, change := range configure {
			change(w)
		}
	})
	old := accounts.accounts["sk_test_old"].core
	old.AddProduct("prod_legacy", "Legacy membership")
	old.AddPrice(stripemock.Price{ID: "price_legacy_monthly", Product: "prod_legacy", Amount: 1000, Interval: "month"})
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "stripe-membership", DisplayName: "Stripe membership", Entitlements: []string{"stripe:member"}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "stripe-monthly", PSP: "old", PriceID: "price_legacy_monthly"})
	require.NoError(t, err)
	end := a.clock.Now().Truncate(time.Second)
	start := end.Add(-30 * 24 * time.Hour)
	customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
	stripeCustomer := old.AddCustomer(a.alice.Email, "Dunned member", nil)
	remote := old.AddSubscription(stripeCustomer, "pm_dunned", "price_legacy_monthly", 1000, start, end)
	// Stripe failed the renewal and is still retrying it.
	old.SetSubscriptionStatus(remote, "past_due", true)
	imported := importStripeMember(t, a, "old", price.ID, customer, stripeCustomer, "pm_dunned", remote)
	sub := subscriptionState(t, a, imported.ID, "past_due")
	return a, accounts, sub
}

func TestDueWork(t *testing.T) {
	t.Run("OR-J14-S70/an-engine-renewal-nothing-attempted-reads-as-missed", func(t *testing.T) {
		a, _, sub := purchasedMembership(t)
		due := *sub.CurrentPeriodEndsAt
		renewals := func() []billing.Renewal {
			list, err := invoke[*billing.ListPage[billing.Renewal]](t.Context(), a.alpha, "ListRenewals", billing.RenewalListParams{SubscriptionID: sub.ID})
			require.NoError(t, err)
			return list.Items
		}
		missed := func() int64 {
			result, err := invoke[*billing.MetricsResult](t.Context(), a.alpha, "QueryMetrics", billing.QueryMetricsParams{Measures: []string{"rebills"},
				Filters: map[string][]string{"first_outcome": {"missed"}},
				Range:   &billing.MetricsRange{From: due.Add(-time.Hour).Format(time.RFC3339), To: a.clock.Now().Add(time.Second).Format(time.RFC3339)}})
			require.NoError(t, err)
			var total int64
			for _, row := range result.Rows {
				var n int64
				_, err := fmt.Sscan(fmt.Sprint(row[len(row)-1]), &n)
				require.NoError(t, err)
				total += n
			}
			return total
		}
		a.clock.advanceTo(due.Add(59 * time.Minute))
		require.Empty(t, renewals(), "inside its deadline a renewal is neither attempted nor missed")
		require.Zero(t, missed())
		a.clock.Advance(2 * time.Minute)
		// No job runs: the miss is read from the subscription.
		list := renewals()
		require.Len(t, list, 1)
		sameInstant(t, due, list[0].DueAt)
		require.Equal(t, "missed", list[0].FirstOutcome)
		require.Equal(t, "not_attempted", list[0].MissReason)
		sameInstant(t, due.Add(time.Hour), *list[0].MissedAt)
		require.Equal(t, "open", list[0].Outcome)
		require.Equal(t, decUSD(10_000_000), list[0].Amount)
		read, err := invoke[*billing.Renewal](t.Context(), a.alpha, "GetRenewal", list[0].ID)
		require.NoError(t, err)
		same(t, list[0].ID, read.ID)
		require.Empty(t, read.Attempts)
		require.EqualValues(t, 1, missed())
	})
	t.Run("OR-J16-S70/a-provider-billed-grace-that-ends-unanswered-is-read-by-the-due-pass", func(t *testing.T) {
		a, accounts, sub := stripePastDueMembership(t)
		// OpenRails stores no schedule it does not run: the provider's grace is
		// 48 hours past the period's end or the last read.
		var grace *time.Time
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT GREATEST(current_period_ends_at, COALESCE(provider_read_at, current_period_ends_at)) + interval '48 hours' FROM "+pgx.Identifier{a.schema, "subscriptions"}.Sanitize()+" WHERE id = $1",
			sub.ID.UUID()).Scan(&grace))
		require.NotNil(t, grace, "a dunned provider subscription waits out its grace")
		var scheduled int
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "invoices"}.Sanitize()+" WHERE subscription_id = $1 AND next_collection_attempt_at IS NOT NULL",
			sub.ID.UUID()).Scan(&scheduled))
		require.Zero(t, scheduled, "the provider runs its own retries")
		a.clock.advanceTo(grace.Add(time.Minute))
		asked := accounts.count("sk_test_old", "/v1/subscriptions/"+*sub.RailSubscriptionID)
		fleet := quietFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		remote := *sub.RailSubscriptionID
		eventually(t, func() bool { return accounts.count("sk_test_old", "/v1/subscriptions/"+remote) > asked }, 20*time.Second, 20*time.Millisecond,
			"a grace that ended with no word from the provider is a question to it, by id")
		eventually(t, func() bool {
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && current.Status != billing.SubscriptionStatus("past_due")
		}, 20*time.Second, 20*time.Millisecond, "the due pass moved it out of dunning")
		access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"stripe:member"}})
		require.NoError(t, err)
		require.True(t, access.Entitlements["stripe:member"], "an unanswered grace keeps access")
	})
	t.Run("OR-J15-S305/a-provider-billed-renewal-late-under-suspend-keeps-access", func(t *testing.T) {
		// Suspending held renewals stops what OpenRails would send; a provider
		// that bills its own renewal and is late to say so holds nothing of ours.
		a, _, sub := stripeMembership(t, suspendHeld)
		a.clock.advanceTo(sub.CurrentPeriodEndsAt.Add(25 * time.Hour))
		require.True(t, entitled(t, a.alpha, sub.CustomerID, "stripe:member"), "a late provider renewal keeps access under suspend")
	})
	t.Run("OR-J15-S70/an-nmi-renewal-unpaid-a-day-past-its-period-is-unverified-access-kept", func(t *testing.T) {
		a, p, sub := nmiMembership(t)
		// NMI answers no read: its PSP is stale, and the due pass holds the
		// renewal until a catch-up reads the gap.
		var down atomic.Bool
		down.Store(true)
		p.core.FailRequests(func(r *http.Request) bool { return down.Load() && strings.HasSuffix(r.URL.Path, "/query.php") }, http.StatusServiceUnavailable, 1_000_000)
		due := *sub.CurrentPeriodEndsAt
		a.clock.advanceTo(due.Add(24*time.Hour - time.Minute))
		fleet := quietFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, current.Status, "NMI's charge may still be indexed inside its day")
		require.Equal(t, "verified", subscriptionReadState(t, a.world, current.ID), "NMI's charge may still be indexed inside its day")
		nmiStale(t, a, fleet)
		a.clock.Advance(2 * time.Minute)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		held, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, held.Status, "a stale PSP's renewal keeps its last known state")
		require.Equal(t, "verified", subscriptionReadState(t, a.world, held.ID), "a stale PSP's renewal keeps its last known state")
		sameInstant(t, due, *held.CurrentPeriodEndsAt)
		require.True(t, entitled(t, a.alpha, sub.CustomerID, "nmi:member"), "a stale PSP keeps access")
		// NMI answers again: once the catch-up has read the gap, the due pass
		// resumes and the renewal, a day past its period and unpaid, is read.
		down.Store(false)
		nmiCaughtUp(t, a, fleet)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		subscriptionSyncState(t, a, sub.ID, "unconfirmed")
		require.True(t, entitled(t, a.alpha, sub.CustomerID, "nmi:member"), "unverified keeps access")
	})
	t.Run("OR-J16-S71/an-overdue-nmi-renewal-is-unverified-before-nmi-is-read", func(t *testing.T) {
		a, p, sub := nmiMembership(t)
		// NMI's Query API holds the first read naming this schedule or its order.
		schedule := *sub.RailSubscriptionID
		hold := p.core.Hold(func(r *http.Request) bool {
			if !strings.HasSuffix(r.URL.Path, "/query.php") {
				return false
			}
			_ = r.ParseForm()
			return r.Form.Get("order_id") == sub.ID.UUID().String() || slices.Contains(strings.Split(r.Form.Get("subscription_id"), ","), schedule)
		}, nmimock.HoldRequest)
		defer hold.Release()
		a.clock.advanceTo(sub.CurrentPeriodEndsAt.Add(25 * time.Hour))
		fleet := quietFleet(t, a.world)
		_, err := fleet.Insert(t.Context(), billingPass{}, nil)
		require.NoError(t, err)
		select {
		case <-hold.Arrived():
		case <-time.After(20 * time.Second):
			t.Fatal("NMI was never read about the overdue renewal")
		}
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, "unverified", subscriptionReadState(t, a.world, current.ID), "the due pass unverified the overdue renewal before NMI was read")
		hold.Release()
		require.True(t, entitled(t, a.alpha, sub.CustomerID, "nmi:member"), "unverified keeps access")
	})
	t.Run("OR-J16-S72", func(t *testing.T) {
		// A provider that retries on its own keeps its renewal active two days.
		t.Run("stripe", func(t *testing.T) {
			a, accounts, sub := stripeMembership(t)
			end, remote := *sub.CurrentPeriodEndsAt, "/v1/subscriptions/"+*sub.RailSubscriptionID
			a.clock.advanceTo(end.Add(47 * time.Hour))
			fleet := quietFleet(t, a.world)
			asked := accounts.count("sk_test_old", remote)
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			require.NoError(t, err)
			require.Equal(t, billing.SubscriptionActive, current.Status)
			require.Equal(t, "verified", subscriptionReadState(t, a.world, current.ID))
			require.Equal(t, asked, accounts.count("sk_test_old", remote), "nothing asks Stripe before its deadline")
			a.clock.Advance(2 * time.Hour)
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			eventually(t, func() bool {
				return subscriptionReadState(t, a.world, sub.ID) != "verified"
			}, 20*time.Second, 20*time.Millisecond, "subscription must leave verified state")
			eventually(t, func() bool { return accounts.count("sk_test_old", remote) > asked }, 20*time.Second, 20*time.Millisecond, "the verifier reads it by id")
			require.True(t, entitled(t, a.alpha, sub.CustomerID, "stripe:member"), "unverified keeps access")
		})
		t.Run("ccbill", func(t *testing.T) {
			// A CCBill PSP OpenRails can read: one with only webhooks is
			// stale, and its renewals are not overdue.
			dataLink := ccbillmock.New()
			t.Cleanup(dataLink.Close)
			w := newWorld(t, func(w *world) {
				declareCCBillAccount(w, fmt.Sprintf("%06d", 100000+rand.IntN(900000)), dataLink.URL())
				w.posture = "full"
			})
			dataLink.SetClock(w.clock.Now)
			customer := billing.CustomerID(uuid.New())
			book := billing.DeclaredBilling{AsOf: w.clock.Now(), DefaultPSP: billing.PSPRef{Key: "ccbill"}}
			next := w.clock.Now().Truncate(time.Second).Add(24 * time.Hour)
			ccbillMemberOn(&book, dataLink, ccbillMemberPrice(t, w.alpha), customer, "0223344556600000779", next.Add(-720*time.Hour), next)
			landBook(t, w.alpha, book)
			settleImport(t, w)
			settled := onlySubscription(t, w.alpha, customer)
			require.Equal(t, billing.SubscriptionActive, settled.Status, "CCBill's read settles the member")
			require.Equal(t, "verified", subscriptionReadState(t, w, settled.ID), "CCBill's read settles the member")
			require.NotNil(t, settled.CurrentPeriodEndsAt)
			paid := *settled.CurrentPeriodEndsAt
			w.clock.advanceTo(paid.Add(47 * time.Hour))
			fleet := quietFleet(t, w)
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			before := onlySubscription(t, w.alpha, customer)
			require.Equal(t, billing.SubscriptionActive, before.Status)
			require.Equal(t, "verified", subscriptionReadState(t, w, before.ID))
			w.clock.Advance(2 * time.Hour)
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			require.Contains(t, []string{"unverified", "unconfirmed"}, subscriptionReadState(t, w, onlySubscription(t, w.alpha, customer).ID))
			require.True(t, entitledTo(t, w.alpha, customer, "ccbill:member"), "unverified keeps access")
		})
	})
	t.Run("OR-J16-S75/a-verified-stripe-row-records-every-invoice-stripe-collected-while-unanswered", func(t *testing.T) {
		var accounts *stripeAccounts
		a := newAuthorityWorld(t, func(w *world) {
			accounts = newStripeAccounts(t, w, "sk_test_old")
			w.posture = "full"
			m := cfgMerchant(w.cfg, "alpha")
			m.PSPs = billing.PSPs{"old": stripePSP("acct_old", "sk_test_old", false)}
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		stripe := accounts.accounts["sk_test_old"].core
		stripe.AddProduct("prod_member", "Membership")
		stripe.AddPrice(stripemock.Price{ID: "price_member_monthly", Product: "prod_member", Amount: 1000, Interval: "month"})
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "stripe-member", DisplayName: "Stripe membership", Entitlements: []string{"stripe:member"}})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "stripe-monthly", PSP: "old", PriceID: "price_member_monthly"})
		require.NoError(t, err)
		// Its first month began 70 days ago; Stripe has renewed it twice
		// since, and OpenRails heard neither.
		now := a.clock.Now().Truncate(time.Second)
		start := now.Add(-70 * 24 * time.Hour)
		end := start.Add(30 * 24 * time.Hour)
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		stripeCustomer := stripe.AddCustomer(a.alice.Email, "Member", nil)
		remote := stripe.AddSubscription(stripeCustomer, "pm_member", "price_member_monthly", 1000, start, end)
		stripe.RenewSubscription(remote, true)
		stripe.RenewSubscription(remote, true)
		// The book names it and its card; its provider's read states the rest.
		res, err := a.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{AsOf: now, DefaultPSP: billing.PSPRef{Key: "old"},
			Customers:      []billing.DeclaredCustomer{{Customer: customer}},
			PaymentMethods: []billing.DeclaredPaymentMethod{{SourceID: "card-member", Customer: customer, Rail: "stripe", RailCustomerRef: stripeCustomer, RailMethodRef: "pm_member"}},
			Subscriptions:  []billing.DeclaredSubscription{{SourceID: "stripe-member", Customer: customer, Price: price.ID, Rail: "stripe", RailSubscriptionID: remote}}})
		require.NoError(t, err)
		require.Empty(t, res.Blocked, "%+v", res.Reasons)
		sub := onlySubscription(t, a.alpha, customer)
		paid := func() int {
			var n int
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "payments"}.Sanitize()+
				" WHERE merchant_id = $1 AND subscription_id = $2 AND reversal_kind IS NULL", a.alpha.MerchantID().UUID(), sub.ID.UUID()).Scan(&n))
			return n
		}
		fleet := quietFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		// Stripe's record names only its latest invoice; the verifier reads
		// the subscription's history with it.
		eventually(t, func() bool { return paid() == 3 }, 30*time.Second, 50*time.Millisecond,
			"each invoice Stripe collected is recorded, the older ones too")
		// Its receipts land before its decision commits.
		eventually(t, func() bool {
			cur := onlySubscription(t, a.alpha, customer)
			return cur.Status == billing.SubscriptionActive && subscriptionReadState(t, a.world, cur.ID) == "verified"
		}, 30*time.Second, 50*time.Millisecond,
			"Stripe's latest period makes it active")
		require.True(t, entitled(t, a.alpha, customer, "stripe:member"))
	})
	t.Run("OR-J15-S72/a-complete-provider-refresh-queues-no-due-work", func(t *testing.T) {
		a, _ := newNMIWorld(t)
		fleet := quietFleet(t, a.world)
		refreshMerchant(t, fleet, a.alpha.MerchantID().UUID())
		var queued int
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema + "_river", "river_job"}.Sanitize()+
			" WHERE kind IN ('openrails.dunning', 'openrails.usage_invoices', 'openrails.billing_pass')").Scan(&queued))
		require.Zero(t, queued, "what falls due waits for the hourly billing pass; a refresh queues none of it")
	})
	t.Run("OR-J29-S70/a-grant-commits-with-its-customers-convergence", func(t *testing.T) {
		w := newWorld(t)
		customer := billing.CustomerID(uuid.New())
		product, err := invoke[*billing.Product](t.Context(), w.alpha, "CreateProduct", billing.CreateProductParams{Key: "comp", DisplayName: "Comp", Entitlements: []string{"comp:reader"}})
		require.NoError(t, err)
		grant := func(key string) error {
			_, err := w.alpha.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{CustomerID: customer, ProductID: product.ID, Hours: ptr(24), Reason: billing.GrantReasonComp}}, openrails.WithIdempotencyKey(key))
			return err
		}
		restore := storageFault(t, w, w.schema+"_river", "river_job", "NEW.kind = 'openrails.customer_converge'")
		require.Error(t, grant("refused"), "a grant whose convergence cannot be queued is not made")
		access, err := w.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{"comp:reader"}})
		require.NoError(t, err)
		require.False(t, access.Entitlements["comp:reader"])
		restore()
		require.NoError(t, grant("granted"))
		require.Equal(t, 1, customerConvergeJobs(t, w, customer), "the grant queued its customer's convergence with its commit")
	})
	t.Run("OR-J29-S71/a-revoked-last-window-tells-the-customer-without-a-sweep", func(t *testing.T) {
		w := newWorld(t, func(w *world) { w.posture = "full" })
		customer := billing.CustomerID(uuid.New())
		product, err := invoke[*billing.Product](t.Context(), w.alpha, "CreateProduct", billing.CreateProductParams{Key: "comp", DisplayName: "Comp", Entitlements: []string{"comp:reader"}})
		require.NoError(t, err)
		granted, err := w.alpha.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{CustomerID: customer, ProductID: product.ID, Hours: ptr(24 * 30), Reason: billing.GrantReasonComp}}, openrails.WithIdempotencyKey("comp"))
		require.NoError(t, err)
		quietFleet(t, w)
		{
			_, err := w.alpha.Entitlements().Revoke(t.Context(), granted[0].ID, billing.RevokeEntitlementGrantParams{Reason: "comp withdrawn"})
			require.NoError(t, err)
		}
		eventually(t, func() bool { return accessEndedNotices(t, w, customer) == 1 }, 20*time.Second, 20*time.Millisecond,
			"the revoke's own convergence tells the customer their access ended")
	})
	t.Run("OR-J29-S72/a-timed-window-that-lapses-is-told-by-the-health-pass", func(t *testing.T) {
		w := newWorld(t, func(w *world) { w.posture = "full" })
		customer := billing.CustomerID(uuid.New())
		product, err := invoke[*billing.Product](t.Context(), w.alpha, "CreateProduct", billing.CreateProductParams{Key: "pass", DisplayName: "Day pass", Entitlements: []string{"pass:day"}})
		require.NoError(t, err)
		_, err = w.alpha.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{CustomerID: customer, ProductID: product.ID, Hours: ptr(1), Reason: billing.GrantReasonComp}}, openrails.WithIdempotencyKey("pass"))
		require.NoError(t, err)
		fleet := quietFleet(t, w)
		runRegistered(t, fleet, "openrails.merchant_health", 1)
		require.Zero(t, accessEndedNotices(t, w, customer), "a live window has not lapsed")
		w.clock.Advance(2 * time.Hour)
		runRegistered(t, fleet, "openrails.merchant_health", 1)
		require.Equal(t, 1, accessEndedNotices(t, w, customer), "a window whose time ran out is told by the hourly pass")
		runRegistered(t, fleet, "openrails.merchant_health", 1)
		require.Equal(t, 1, accessEndedNotices(t, w, customer), "once")
	})
	t.Run("OR-J29-S75/a-staff-revoke-tells-the-customer-once", func(t *testing.T) {
		w := newWorld(t, func(w *world) {
			w.posture = "full"
			atMicrosecond(w)
		})
		customer := billing.CustomerID(uuid.New())
		product, err := invoke[*billing.Product](t.Context(), w.alpha, "CreateProduct", billing.CreateProductParams{Key: "comp", DisplayName: "Comp", Entitlements: []string{"comp:reader"}})
		require.NoError(t, err)
		granted, err := w.alpha.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{CustomerID: customer, ProductID: product.ID, Hours: ptr(24), Reason: billing.GrantReasonComp}}, openrails.WithIdempotencyKey("comp"))
		require.NoError(t, err)
		require.Len(t, granted, 1)
		{
			_, err := w.alpha.Entitlements().Revoke(t.Context(), granted[0].ID, billing.RevokeEntitlementGrantParams{Reason: "Comp withdrawn"})
			require.NoError(t, err)
		}
		require.Equal(t, 1, accessEndedNotices(t, w, customer), "the revoke records its notice before any job runs")
		database, err := producerDB(w.pool, w.schema)
		require.NoError(t, err)
		ctx := merchant.WithID(t.Context(), w.alpha.MerchantID())
		id := customer.UUID()
		_, err = converge.NewConvergeEngine(database, w.clock).Converge(ctx, converge.Scope{Merchant: w.alpha.MerchantID(), Customer: &id})
		require.NoError(t, err)
		fleet := quietFleet(t, w)
		runRegistered(t, fleet, "openrails.merchant_health", 1)
		require.Equal(t, 1, accessEndedNotices(t, w, customer), "the revoke told the customer itself")
	})
	t.Run("OR-J29-S76/a-timed-grant-lapse-sends-once", func(t *testing.T) {
		w := newWorld(t, func(w *world) {
			w.posture = "full"
			atMicrosecond(w)
		})
		customer := billing.CustomerID(uuid.New())
		product, err := invoke[*billing.Product](t.Context(), w.alpha, "CreateProduct", billing.CreateProductParams{Key: "comp", DisplayName: "Comp", Entitlements: []string{"comp:reader"}})
		require.NoError(t, err)
		_, err = w.alpha.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{CustomerID: customer, ProductID: product.ID, Hours: ptr(1), Reason: billing.GrantReasonComp}}, openrails.WithIdempotencyKey("comp"))
		require.NoError(t, err)
		fleet := quietFleet(t, w, 1)
		runRegistered(t, fleet, "openrails.merchant_health", 1)
		require.Zero(t, accessEndedNotices(t, w, customer), "a live grant has not lapsed")
		w.clock.Advance(2 * time.Hour)
		for range 2 {
			runRegistered(t, fleet, "openrails.merchant_health", 1)
			require.Equal(t, 1, accessEndedNotices(t, w, customer), "a lapse is the pass's normal send, once")
		}
	})
	t.Run("OR-J29-S77/a-subscription-end-with-a-missing-notice-is-found-and-told-once", func(t *testing.T) {
		a, _, sub := purchasedMembership(t)
		w := a.world
		customer := sub.CustomerID
		database, err := producerDB(w.pool, w.schema)
		require.NoError(t, err)
		ctx := merchant.WithID(t.Context(), w.alpha.MerchantID())
		now := a.clock.Now().UTC()
		_, err = w.pool.Exec(ctx, "UPDATE "+pgx.Identifier{w.schema, "subscriptions"}.Sanitize()+" SET status='ended', end_reason='merchant', canceled_at=$1, ended_at=$1, row_version=row_version+1 WHERE merchant_id=$2 AND id=$3", now, w.alpha.MerchantID().UUID(), sub.ID.UUID())
		require.NoError(t, err)
		_, err = w.pool.Exec(ctx, "UPDATE "+pgx.Identifier{w.schema, "invoice_lines"}.Sanitize()+" l SET service_ended_at = GREATEST($1, l.service_starts_at) FROM "+pgx.Identifier{w.schema, "invoices"}.Sanitize()+" o WHERE o.merchant_id=$2 AND l.merchant_id=o.merchant_id AND l.invoice_id=o.id AND COALESCE(l.subscription_id, o.subscription_id)=$3 AND l.service_starts_at IS NOT NULL", now, w.alpha.MerchantID().UUID(), sub.ID.UUID())
		require.NoError(t, err)
		require.Zero(t, accessEndedNotices(t, w, customer))
		id := customer.UUID()
		repair := converge.NewConvergeEngine(database, w.clock)
		for range 2 {
			_, err = repair.Converge(ctx, converge.Scope{Merchant: w.alpha.MerchantID(), Customer: &id})
			require.NoError(t, err)
			require.Equal(t, 1, accessEndedNotices(t, w, customer), "the missed notice is found once and repaired")
		}
	})
	t.Run("OR-J29-S303/an-erased-customers-ended-access-is-not-recorded-again", func(t *testing.T) {
		a, _, sub := purchasedMembership(t)
		w := a.world
		customer := sub.CustomerID
		// The account deletion ends the membership's access and records its
		// end, then erases the customer's facts, that one included.
		{
			_, err := a.alpha.Customers().Delete(t.Context(), customer)
			require.NoError(t, err)
		}
		var erased int
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema, "eventlog_events"}.Sanitize()+
			" WHERE merchant_id = $1 AND source = 'notification' AND event_type = 'subscription_ended' AND erased_at IS NOT NULL", w.alpha.MerchantID().UUID()).Scan(&erased))
		require.NotZero(t, erased, "the deletion told the end, and the erasure erased it")
		database, err := producerDB(w.pool, w.schema)
		require.NoError(t, err)
		ctx := merchant.WithID(t.Context(), w.alpha.MerchantID())
		id := customer.UUID()
		repair := converge.NewConvergeEngine(database, w.clock)
		for range 2 {
			_, err = repair.Converge(ctx, converge.Scope{Merchant: w.alpha.MerchantID(), Customer: &id})
			require.NoError(t, err)
			require.Zero(t, accessEndedNotices(t, w, customer), "the access-ended pass records no end of an erased customer's")
		}

		erasure := loggedFacts(t, w, erasedEvent)
		require.Len(t, erasure, 1)
		w.clock.advanceTo(time.UnixMicro(erasure[0].Sequence).Add(91 * 24 * time.Hour))
		_, err = eventlog.Prune(t.Context(), database, w.clock.Now(), 1000)
		require.NoError(t, err)
		require.Empty(t, loggedFacts(t, w, erasedEvent))

		product, err := invoke[*billing.Product](t.Context(), w.alpha, "CreateProduct", billing.CreateProductParams{Key: "comp", DisplayName: "Comp", Entitlements: []string{"comp:reader"}})
		require.NoError(t, err)
		grant := func(key string) billing.EntitlementGrantID {
			t.Helper()
			granted, err := w.alpha.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{CustomerID: customer, ProductID: product.ID, Hours: ptr(1), Reason: billing.GrantReasonComp}}, openrails.WithIdempotencyKey(key))
			require.NoError(t, err)
			require.Len(t, granted, 1)
			return granted[0].ID
		}
		revoked := grant("grant-to-revoke")
		w.clock.Advance(time.Minute)
		_, err = w.alpha.Entitlements().Revoke(t.Context(), revoked, billing.RevokeEntitlementGrantParams{Reason: "Comp withdrawn"})
		require.NoError(t, err)
		beforeLapse := accessEndedNotices(t, w, customer)
		assert.Zero(t, beforeLapse, "revocation records no access end for the erased customer after cleanup")

		grant("grant-to-lapse")
		w.clock.Advance(2 * time.Hour)
		_, err = repair.Converge(ctx, converge.Scope{Merchant: w.alpha.MerchantID(), Customer: &id})
		require.NoError(t, err)
		require.Equal(t, beforeLapse, accessEndedNotices(t, w, customer), "a lapse records no access end for the erased customer after cleanup")
	})
	t.Run("OR-J29-S78/dated-staff-revokes-tell-on-time-and-never-stale", func(t *testing.T) {
		a := newAuthorityWorld(t, func(w *world) {
			w.posture = "full"
			atMicrosecond(w)
		})
		w := a.world
		database, err := producerDB(w.pool, w.schema)
		require.NoError(t, err)
		ctx := merchant.WithID(t.Context(), w.alpha.MerchantID())
		approve := func(accessID billing.EntitlementGrantID, asOf time.Time) {
			t.Helper()
			offers := recommend.RevokeAccessOffer(accessID.UUID().String(), asOf.UTC().Format(time.RFC3339))
			evidence, err := json.Marshal(offers.Map())
			require.NoError(t, err)
			var incident gen.BillingIncident
			require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
				incident, err = incidents.Raise(ctx, database.Gen(ctx), incidents.Incident{Merchant: w.alpha.MerchantID().UUID(), Type: incidents.AccessUnjustified,
					Subject: "product_access:" + accessID.UUID().String(), Evidence: evidence})
				return err
			}))
			_, err = invoke[*billing.IncidentActionResult](t.Context(), ownerRemote(t, a), "ActOnIncident", billing.IncidentID(incident.ID), incidents.ActionRevokeAccess, billing.IncidentActionParams{Reason: "dated revoke"})
			require.NoError(t, err)
		}
		customer := billing.CustomerID(uuid.New())
		product, err := invoke[*billing.Product](t.Context(), w.alpha, "CreateProduct", billing.CreateProductParams{Key: "comp", DisplayName: "Comp", Entitlements: []string{"comp:reader"}})
		require.NoError(t, err)
		granted, err := w.alpha.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{CustomerID: customer, ProductID: product.ID, Hours: ptr(48), Reason: billing.GrantReasonComp}}, openrails.WithIdempotencyKey("comp"))
		require.NoError(t, err)
		require.Len(t, granted, 1)
		approve(granted[0].ID, w.clock.Now().Add(2*time.Hour))
		require.Zero(t, accessEndedNotices(t, w, customer))
		w.clock.Advance(3 * time.Hour)
		fleet := quietFleet(t, w, 1)
		for range 2 {
			runRegistered(t, fleet, "openrails.merchant_health", 1)
			require.Equal(t, 1, accessEndedNotices(t, w, customer), "a deferred staff revoke is the pass's normal send")
		}

		oldCustomer := billing.CustomerID(uuid.New())
		oldProduct, err := invoke[*billing.Product](t.Context(), w.alpha, "CreateProduct", billing.CreateProductParams{Key: "old-comp", DisplayName: "Old comp", Entitlements: []string{"old-comp:reader"}})
		require.NoError(t, err)
		oldGrant, err := w.alpha.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{CustomerID: oldCustomer, ProductID: oldProduct.ID, Hours: ptr(60 * 24), Reason: billing.GrantReasonComp}}, openrails.WithIdempotencyKey("old-comp"))
		require.NoError(t, err)
		require.Len(t, oldGrant, 1)
		w.clock.Advance(40 * 24 * time.Hour)
		approve(oldGrant[0].ID, w.clock.Now().Add(-35*24*time.Hour))
		require.Zero(t, accessEndedNotices(t, w, oldCustomer))
		id := oldCustomer.UUID()
		_, err = converge.NewConvergeEngine(database, w.clock).Converge(ctx, converge.Scope{Merchant: w.alpha.MerchantID(), Customer: &id})
		require.NoError(t, err)
		runRegistered(t, fleet, "openrails.merchant_health", 1)
		require.Zero(t, accessEndedNotices(t, w, oldCustomer), "a stale close tells nothing")
	})
	t.Run("OR-J29-S73/only-an-explicit-decline-excuses-an-abandoned-operation", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		fleet := quietFleet(t, a.world)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		psp := psps.Items[0].ID.UUID()
		intents := pgx.Identifier{a.schema, "actions"}.Sanitize()
		// What a terminal outcome leaves: Terminal(...) records no decline.
		terminal := map[string]*string{"no-evidence": nil, "other-evidence": ptr(`{"reason":"gone"}`), "not-declined": ptr(`{"declined":false}`), "declined": ptr(`{"declined":true}`)}
		seed := func(key, status string, expires *time.Time, evidence *string) string {
			var id uuid.UUID
			require.NoError(t, a.pool.QueryRow(t.Context(), "INSERT INTO "+intents+" (merchant_id, rail, intent_type, idempotency_key, status, next_attempt_at, origin, psp_id, expires_at, result_evidence) VALUES ($1, 'stripe', 'critical_operation', $2, $3, $4, 'system', $5, $6, $7::jsonb) RETURNING id",
				a.alpha.MerchantID().UUID(), key, status, a.clock.Now().Add(24*time.Hour), psp, expires, evidence).Scan(&id))
			return "provider_intent:" + id.String()
		}
		// The PSP's abandoned operations are one incident; each is an item.
		records := func() map[string]bool {
			return typeItems(t, a.alpha, incidents.OperationUnsettled, incidents.OperationAbandoned)
		}
		cleared := func() int {
			n := 0
			for _, open := range records() {
				if !open {
					n++
				}
			}
			return n
		}
		requireOpen := func(subjects map[string]string, names ...string) {
			t.Helper()
			open := records()
			for _, name := range names {
				require.True(t, open[subjects[name]], "%s is no decline: its operation stays abandoned", name)
			}
		}
		undeclined := []string{"no-evidence", "other-evidence", "not-declined"}

		// An operation that ended this way is reported, unless it was declined.
		ended := map[string]string{}
		for name, evidence := range terminal {
			ended[name] = seed("ended-"+name, "failed_terminal", nil, evidence)
		}
		runRegistered(t, fleet, "openrails.merchant_health", 1)
		requireOpen(ended, undeclined...)
		require.NotContains(t, records(), ended["declined"], "a decline is no abandoned operation")

		// An open item outlives its operation ending, unless it was declined.
		past := a.clock.Now().Add(-time.Hour)
		overdue := map[string]string{}
		for name := range terminal {
			overdue[name] = seed("overdue-"+name, "pending", &past, nil)
		}
		runRegistered(t, fleet, "openrails.merchant_health", 1)
		requireOpen(overdue, "no-evidence", "other-evidence", "not-declined", "declined")
		for name, evidence := range terminal {
			_, err := a.pool.Exec(t.Context(), "UPDATE "+intents+" SET status = 'failed_terminal', result_evidence = $1::jsonb WHERE idempotency_key = $2", evidence, "overdue-"+name)
			require.NoError(t, err)
		}
		runRegistered(t, fleet, "openrails.merchant_health", 1)
		requireOpen(overdue, undeclined...)
		require.Contains(t, records(), overdue["declined"])
		require.False(t, records()[overdue["declined"]], "a declined operation is no longer abandoned: its item clears")
		require.Equal(t, 1, cleared())

		// Past the lookback the list no longer re-raises them: closing is the
		// resolve query's call alone.
		a.clock.Advance(26 * time.Hour)
		runRegistered(t, fleet, "openrails.merchant_health", 1)
		requireOpen(ended, undeclined...)
		requireOpen(overdue, undeclined...)
		require.Equal(t, 1, cleared())
	})
	t.Run("OR-J29-S37/an-operation-scheduled-ahead-is-not-stuck", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		fleet := quietFleet(t, a.world)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		psp := psps.Items[0].ID.UUID()
		intents := pgx.Identifier{a.schema, "actions"}.Sanitize()
		now := a.clock.Now()
		// Each was queued two days ago, and nothing runs it.
		seed := func(key, status string, attempts int, next time.Time, failure *string) string {
			var id uuid.UUID
			require.NoError(t, a.pool.QueryRow(t.Context(), "INSERT INTO "+intents+" (merchant_id, rail, intent_type, idempotency_key, status, attempts, next_attempt_at, last_failure_reason, origin, psp_id, created_at) VALUES ($1, 'stripe', 'critical_operation', $2, $3, $4, $5, $6, 'system', $7, $8) RETURNING id",
				a.alpha.MerchantID().UUID(), key, status, attempts, next, failure, psp, now.Add(-48*time.Hour)).Scan(&id))
			return id.String()
		}
		// The PSP's stuck operations are one incident; each is an item.
		stuck := func() map[string]bool {
			return typeItems(t, a.alpha, incidents.OperationUnsettled, incidents.OperationStuck)
		}
		scheduled := seed("scheduled-a-week-ahead", "pending", 0, now.Add(7*24*time.Hour), nil)
		recent := seed("due-an-hour-ago", "pending", 0, now.Add(-time.Hour), nil)
		lost := seed("due-a-day-ago", "pending", 0, now.Add(-25*time.Hour), nil)
		failing := seed("failing-for-two-days", "failed_retryable", 12, now.Add(time.Hour), ptr("provider unavailable"))
		// Each re-park moves its next attempt five minutes on.
		parked := seed("parked-for-two-days", "pending", 0, now.Add(5*time.Minute), ptr("no handler registered for intent type critical_operation"))
		runRegistered(t, fleet, "openrails.merchant_health", 1)
		open := stuck()
		require.False(t, open[scheduled], "an operation scheduled ahead waits for its instant")
		require.False(t, open[recent], "an hour past its attempt is not stuck")
		require.True(t, open[lost], "a day past its attempt with nothing running it is stuck")
		require.True(t, open[failing], "an operation failing for a day is stuck")
		require.True(t, open[parked], "an operation parked for a day is stuck")

		// A day past its instant, the scheduled one is stuck too.
		a.clock.Advance(8 * 24 * time.Hour)
		runRegistered(t, fleet, "openrails.merchant_health", 1)
		require.True(t, stuck()[scheduled])
	})
	t.Run("OR-J29-S304/an-abandoned-operation-is-not-also-stuck", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		fleet := quietFleet(t, a.world)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		psp := psps.Items[0].ID.UUID()
		intents := pgx.Identifier{a.schema, "actions"}.Sanitize()
		now := a.clock.Now()
		var rawID uuid.UUID
		require.NoError(t, a.pool.QueryRow(t.Context(), "INSERT INTO "+intents+" (merchant_id, rail, intent_type, idempotency_key, status, attempts, next_attempt_at, last_failure_reason, origin, psp_id, created_at, expires_at) VALUES ($1, 'stripe', 'critical_operation', 'abandoned-and-overdue', 'pending', 0, $2, NULL, 'system', $3, $4, $5) RETURNING id",
			a.alpha.MerchantID().UUID(), now.Add(-25*time.Hour), psp, now.Add(-48*time.Hour), now.Add(-time.Hour)).Scan(&rawID))
		id := rawID.String()
		runRegistered(t, fleet, "openrails.merchant_health", 1)
		runRegistered(t, fleet, "openrails.merchant_health", 1)
		abandoned := typeItems(t, a.alpha, incidents.OperationUnsettled, incidents.OperationAbandoned)
		require.True(t, abandoned["provider_intent:"+id], "an expired overdue operation is abandoned")
		stuck := typeItems(t, a.alpha, incidents.OperationUnsettled, incidents.OperationStuck)
		require.False(t, stuck[id], "an abandoned operation is not also stuck")
	})
	t.Run("OR-J04-S70/the-hourly-health-pass-raises-held-renewals", func(t *testing.T) {
		a, _, sub := purchasedMembership(t)
		a.clock.advanceTo(sub.CurrentPeriodEndsAt.Add(3 * time.Hour))
		fleet := quietFleet(t, a.world)
		held := func() []billing.Incident {
			return incidentsOf(t, a.alpha, incidents.RenewalStalled, incidents.RenewalHeld, "")
		}
		require.Empty(t, held())
		runRegistered(t, fleet, "openrails.merchant_health", 1)
		open := held()
		require.Len(t, open, 1, "an engine renewal past its allowance with no outcome is held")
		require.Empty(t, open[0].Actions)
		items, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), a.alpha, "ListIncidentItems", open[0].ID, billing.IncidentItemListParams{})
		require.NoError(t, err)
		require.Len(t, items.Items, 1)
		require.Empty(t, items.Items[0].Actions)
		staff := consoleStaff(t, a, "renewal-recovery", billing.MerchantConfigManage, billing.MerchantCustomerManage)
		params := billing.IncidentActionParams{Reason: "resume billing from today", Expect: ptr(1)}
		status, raw := actOn(t, a, staff, open[0].ID, incidents.ActionChargeFromNow, params)
		require.Equal(t, http.StatusUnprocessableEntity, status, string(raw))
		require.Contains(t, string(raw), `"code":"incident_not_actionable"`)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		eventually(t, func() bool {
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && current.CurrentPeriodStartsAt.Equal(*sub.CurrentPeriodEndsAt)
		}, 20*time.Second, 20*time.Millisecond)
		runRegistered(t, fleet, "openrails.merchant_health", 1)
		require.Empty(t, held(), "the incident resolves once the renewal is attempted")
	})
	t.Run("OR-J04-S143/an-unstaged-past-due-retry-raises-held-renewals-a-day-overdue", func(t *testing.T) {
		a, p, sub := nmiEngineMembership(t)
		p.core.SetDecline("4242", "202")
		row := executeEngineRenewal(t, a, sub)
		require.Equal(t, intents.StatusFailedTerminal, row.Status)
		current := subscriptionState(t, a, sub.ID, "past_due")
		require.NotNil(t, current.Dunning)
		require.NotNil(t, current.Dunning.NextRetryAt)
		nextRetry := *current.Dunning.NextRetryAt
		fleet := quietFleet(t, a.world)

		held := func() []billing.Incident {
			return incidentsOf(t, a.alpha, incidents.RenewalStalled, incidents.RenewalHeld, "")
		}
		a.clock.advanceTo(nextRetry.Add(24 * time.Hour))
		runRegistered(t, fleet, "openrails.merchant_health", 1)
		require.Empty(t, held(), "a retry exactly a day overdue is below the alert threshold")
		subscriptionState(t, a, sub.ID, "past_due")

		a.clock.advanceTo(nextRetry.Add(24*time.Hour + time.Second))
		runRegistered(t, fleet, "openrails.merchant_health", 1)
		open := held()
		require.Len(t, open, 1, "a past-due retry over a day overdue with nothing live is held")
		require.Empty(t, open[0].Actions)
		require.Equal(t, 1, subscriptionCollections(t, a, sub.ID), "health reports the overdue retry without staging it")
		subscriptionState(t, a, sub.ID, "past_due")
	})
}

// typeItems are the items of a type's incidents about subject, open or
// resolved, each with whether it is open.
func typeItems(t *testing.T, client *openrails.Client, typ, subject string) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	for _, state := range []billing.IncidentStatus{billing.IncidentResolved, billing.IncidentOpen} {
		for _, f := range incidentsOf(t, client, typ, subject, state) {
			if f.Subject != subject {
				continue
			}
			items, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), client, "ListIncidentItems", f.ID, billing.IncidentItemListParams{IncludeCleared: true, PageRequest: billing.PageRequest{Limit: 100}})
			require.NoError(t, err)
			for _, item := range items.Items {
				out[item.Key] = out[item.Key] || item.ClearedAt == nil
			}
		}
	}
	return out
}
