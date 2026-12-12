//go:build integration

package critical_test

import (
	"context"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/stripemock"
)

// A provider read records what the provider's record shows and leaves the
// rest unknown: no read floor, cycle or instant stands in for a date the
// record does not give.

func TestProviderReads(t *testing.T) {
	t.Run("OR-J60-S03/a-claimed-end-nmi-charged-after-on-a-deleted-schedule-is-not-revived", func(t *testing.T) {
		c := newClaimWorld(t)
		m := c.schedule(t, c.now.Add(-21*claimDay), c.now.Add(7*claimDay))
		// NMI charged the schedule after the end the book records, then the
		// schedule was deleted: nothing states a period it is live for.
		c.p.core.AddScheduleSale(m.schedule, m.start)
		c.p.core.AddScheduleSale(m.schedule, m.start.Add(14*claimDay))
		c.p.core.AddScheduleSale(m.schedule, c.now.Add(-claimDay))
		c.p.core.DeleteSchedule(m.schedule)
		res := c.post(t, billing.DeclaredBilling{Customers: []billing.DeclaredCustomer{{Customer: m.customer}},
			Subscriptions: []billing.DeclaredSubscription{c.subscription(m, "legacy-"+m.schedule, &billing.DeclaredEnd{At: m.end})}})
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		c.readAll(t, m)

		kept := c.stored(t, m)
		require.Equal(t, "ended", kept.Status, "a deleted schedule is not made live on a computed period")
		require.NotNil(t, kept.Ended)
		require.WithinDuration(t, m.end, *kept.Ended, time.Second, "its end stands")
		require.False(t, entitled(t, c.a.alpha, m.customer, "nmi:member"))
	})

	t.Run("OR-J60-S11/a-ccbill-decline-states-no-amount-and-its-attempt-records-none", func(t *testing.T) {
		// One in the morning, UTC.
		a := ccbillWebhookWorld(t, func(w *world) { w.clock.advanceTo(w.clock.nextLocalMidnight(time.UTC).Add(time.Hour)) })
		price := ccbillMemberPrice(t, a.alpha)
		alice := customerOf(a.alice)
		now := a.clock.Now().UTC().Truncate(time.Second)
		paid := now.Add(24 * time.Hour)
		importLegacyCCBill(t, a, now)(legacyCCBillMember(alice, price, ccbillStored, "0812233445566778801", paid))
		require.Equal(t, billing.SubscriptionActive, onlySubscription(t, a.alpha, alice).Status)

		// CCBill declines the rebill: its RenewalFailure names no amount or
		// currency.
		a.clock.advanceTo(ccbillPaidThrough(paid).Add(time.Hour))
		const declined = "0912233445566779911"
		status, body := ccbillNotice(t, a, "RenewalFailure", map[string]any{"subscriptionId": ccbillStored, "transactionId": declined,
			"failureReason": "Insufficient funds", "failureCode": "BE-140", "renewalDate": paid.Format(time.DateOnly), "nextRetryDate": paid.Add(72 * time.Hour).Format(time.DateOnly)})
		require.Equal(t, http.StatusOK, status, body)
		require.Equal(t, billing.SubscriptionPastDue, onlySubscription(t, a.alpha, alice).Status)
		var currency *string
		var amount int64
		var due *time.Time
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT currency, amount, renewal_due_at FROM "+pgx.Identifier{a.schema, "payment_attempts"}.Sanitize()+
			" WHERE merchant_id = $1 AND transaction_id = $2", a.alpha.MerchantID().UUID(), declined[1:]).Scan(&currency, &amount, &due))
		require.Nil(t, currency, "CCBill states no currency for the decline, so the attempt records none")
		require.Zero(t, amount, "nor the price's amount")
		require.NotNil(t, due, "the decline attempted a renewal")
		// The import's sale was CCBill's rebill of the period before: the
		// decline's renewal is the one due since.
		renewals, err := invoke[*billing.ListPage[billing.Renewal]](t.Context(), a.alpha, "ListRenewals", billing.RenewalListParams{SubscriptionID: onlySubscription(t, a.alpha, alice).ID, DueFrom: now})
		require.NoError(t, err)
		require.Len(t, renewals.Items, 1)
		require.True(t, renewals.Items[0].DueAt.Equal(*due))
		require.EqualValues(t, "USD", renewals.Items[0].Currency)
		require.Equal(t, decUSD(10_000_000), renewals.Items[0].Amount, "the renewal it tried to collect bills the price")
	})

	t.Run("OR-J60-S53/a-stripe-renewal-a-read-accepts-after-a-full-refund-is-raised-for-review", func(t *testing.T) {
		for _, refund := range []string{refundedBeforeRenewal, notRefunded, refundedAfterRenewal} {
			t.Run(refund, func(t *testing.T) {
				a, accounts, sub := stripeMembership(t)
				armDestructive(t, a, true)
				first := onlyCharge(t, a, sub)
				due := *sub.CurrentPeriodEndsAt
				if refund == refundedBeforeRenewal {
					a.clock.Advance(time.Hour)
					refundInFull(t, a, first)
				}
				a.clock.advanceTo(due)
				accounts.accounts["sk_test_old"].core.RenewSubscription(*sub.RailSubscriptionID, true)
				a.clock.advanceTo(due.Add(49 * time.Hour))
				if refund == refundedAfterRenewal {
					refundInFull(t, a, first)
				}
				runRegistered(t, startFleet(t, a.world), "openrails.billing_pass", 1)
				eventually(t, func() bool {
					current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
					return err == nil && current.CurrentPeriodStartsAt.Equal(due)
				}, 20*time.Second, 20*time.Millisecond, "the read accepts Stripe's renewal")
				requireRenewalAfterRefund(t, a, sub, first, refund == refundedBeforeRenewal)
			})
		}
	})
}

const (
	refundedBeforeRenewal = "refunded-before-the-renewal"
	notRefunded           = "not-refunded"
	refundedAfterRenewal  = "refunded-after-the-renewal-charge"
)

// onlyCharge is sub's one charge.
func onlyCharge(t *testing.T, a *authorityWorld, sub *billing.Subscription) billing.PaymentID {
	t.Helper()
	charges, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID, Kind: billing.PaymentCharge})
	require.NoError(t, err)
	require.Len(t, charges.Items, 1)
	return charges.Items[0].ID
}

func refundInFull(t *testing.T, a *authorityWorld, payment billing.PaymentID) {
	t.Helper()
	refund, err := a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Full: true, Reason: "Refund, not a cancel"}, openrails.WithIdempotencyKey("refund-"+payment.String()))
	require.NoError(t, err)
	require.Equal(t, billing.PaymentSucceeded, refund.Status)
}

// requireRenewalAfterRefund checks sub's renewal after its charge refunded
// raised one renewal.after_refund item keyed by the renewal, or, unless
// raised, none.
func requireRenewalAfterRefund(t *testing.T, a *authorityWorld, sub *billing.Subscription, refunded billing.PaymentID, raised bool) {
	t.Helper()
	charges, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID, Kind: billing.PaymentCharge})
	require.NoError(t, err)
	require.Len(t, charges.Items, 2, "the charge and its renewal")
	renewal := charges.Items[0]
	require.NotEqual(t, refunded, renewal.ID)
	found := incidentsOf(t, a.alpha, incidents.RenewalAfterRefund, "", "")
	if !raised {
		require.Empty(t, found, "no full refund at or before the renewal")
		return
	}
	require.Len(t, found, 1)
	items, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), a.alpha, "ListIncidentItems", found[0].ID, billing.IncidentItemListParams{})
	require.NoError(t, err)
	require.Len(t, items.Items, 1)
	require.Equal(t, renewal.ID.String(), items.Items[0].Key)
	require.Equal(t, sub.ID.String(), items.Items[0].Body["subscription_id"])
	require.Equal(t, refunded.String(), items.Items[0].Body["refunded_payment_id"])
}

func TestPSPImportReads(t *testing.T) {
	only := func(t *testing.T, iw *importWorld, who billing.CustomerID) billing.Subscription {
		t.Helper()
		subs := iw.subscriptions(t, who)
		require.Len(t, subs, 1)
		return subs[0]
	}

	t.Run("OR-J60-S06/a-stripe-subscription-that-ended-before-the-history-read-ends-undated-not-at-its-start", func(t *testing.T) {
		iw := bootImportWorldDeclaring(t, true, nil, "stripe")
		iw.api = iw.alpha
		iw.stripe.AddProduct("prod_basic", "Basic")
		iw.stripe.AddPrice(stripemock.Price{ID: "price_basic", Product: "prod_basic", Amount: 999, Interval: "month"})
		day := 24 * time.Hour
		t0 := iw.clock.Now().Truncate(time.Second)
		at := func(d time.Duration) { iw.clock.advanceTo(t0.Add(d)) }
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
		_, err := invoke[*billing.Product](t.Context(), iw.api, "CreateProduct", billing.CreateProductParams{Key: "basic", DisplayName: "Basic", Entitlements: []string{"member:basic"}})
		require.NoError(t, err)
		_, err = invoke[*billing.Price](t.Context(), iw.api, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductKey: "basic", Key: "stripe-basic", PSP: "stripe", PriceID: "price_basic"})
		require.NoError(t, err)
		require.NoError(t, iw.link(t, imp.ID, billing.LinkPSPImportParams{}))
		requireLanded(t, iw.apply(t, imp.ID)[carol])

		sub := only(t, iw, customerOf(iw.alice))
		require.Equal(t, billing.SubscriptionEnded, sub.Status)
		require.Nil(t, sub.EndedAt, "Stripe states no end: none is dated, least of all its start")
		require.NotNil(t, sub.EndReason)
		require.Equal(t, "dunning_exhausted", string(*sub.EndReason), "Stripe states why: its payment failed")
		require.False(t, iw.entitled(t, customerOf(iw.alice), "member:basic"))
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
		require.Equal(t, "customer.unlinked", tw.orphan(t, sub).Kind)

		tw.send(t, "checkout.session.completed", stripemock.Object{"id": "cs_link_bob", "object": "checkout.session", "mode": "setup", "status": "complete",
			"customer": customer, "metadata": map[string]string{"user_id": tw.bob.ID}})
		completedOnce(t, tw.fleet, kindPlace, kindConverge)
		subs := tw.subscriptions(t, customerOf(tw.bob))
		require.Len(t, subs, 1)
		require.NotNil(t, subs[0].StartedAt)
		require.True(t, start.Equal(*subs[0].StartedAt), "Stripe's start, not its current period's: %s", subs[0].StartedAt)
		require.True(t, tw.entitled(t, customerOf(tw.bob), "member:gold"))
		var started int
		require.NoError(t, tw.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+tw.table("eventlog_events")+" WHERE merchant_id = $1 AND source = 'notification' AND subject_id = $2 AND event_type = 'subscription_started'",
			tw.alpha.MerchantID().UUID(), customerOf(tw.bob).UUID().String()).Scan(&started))
		require.Zero(t, started, "a membership that began months ago is not announced as started")
	})

	t.Run("OR-J60-S09/a-create-subscription-takes-stripes-start-not-its-current-periods", func(t *testing.T) {
		iw := bootImportWorld(t, "stripe")
		iw.api = iw.alpha
		day := 24 * time.Hour
		iw.stripe.AddProduct("prod_gold", "Gold")
		iw.stripe.AddPrice(stripemock.Price{ID: "price_gold", Product: "prod_gold", Amount: 1500, Interval: "month"})
		// Alice has paid Stripe for three months; OpenRails holds her card,
		// not the subscription.
		start := iw.clock.Now().Add(-61 * day).Truncate(time.Second)
		customer := iw.stripe.AddCustomer(iw.alice.Email, "Alice", nil)
		sub := iw.stripe.AddSubscription(customer, "pm_alice", "price_gold", 1500, start, start.Add(720*time.Hour))
		iw.stripe.RenewSubscription(sub, true)
		iw.stripe.RenewSubscription(sub, true)
		iw.start(t)
		_, err := invoke[*billing.Product](t.Context(), iw.api, "CreateProduct", billing.CreateProductParams{Key: "gold", DisplayName: "Gold", Entitlements: []string{"member:gold"}})
		require.NoError(t, err)
		_, err = invoke[*billing.Price](t.Context(), iw.api, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductKey: "gold", Key: "stripe-gold", PSP: "stripe", PriceID: "price_gold"})
		require.NoError(t, err)
		alice := customerOf(iw.alice)
		res, err := iw.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{AsOf: iw.clock.Now(), DefaultPSP: billing.PSPRef{Key: "stripe"},
			Customers:      []billing.DeclaredCustomer{{Customer: alice}},
			PaymentMethods: []billing.DeclaredPaymentMethod{{SourceID: "card", Customer: alice, Rail: "stripe", RailCustomerRef: customer, RailMethodRef: "pm_alice"}}})
		require.NoError(t, err)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		require.Empty(t, iw.subscriptions(t, alice))

		// An enforce pass creates the subscription Stripe bills her for.
		rt := internalengine.Graph(iw.engine).Runtime
		database, err := producerDB(iw.pool, iw.schema)
		require.NoError(t, err)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), iw.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		builder := reconcile.MerchantFetcherBuilder{Rails: rt.Rails, Config: rt.Config, Merchants: rt.Merchants, DB: rt.DB, Log: slog.Default()}
		ctx := merchant.WithID(t.Context(), iw.alpha.MerchantID())
		armed, provider, arming := builder.ArmPSP(ctx, iw.alpha.MerchantID(), psps.Items[0].ID.UUID())
		require.Equal(t, reconcile.PSPArmed, arming)
		require.Equal(t, reconcile.ProviderStripe, provider)
		engine := reconcile.NewEngine(database, internalengine.Graph(iw.engine).Config, nil, map[reconcile.Provider]reconcile.RailFetcher{reconcile.ProviderStripe: armed.Fetchers[reconcile.ProviderStripe]}, nil)
		engine.Now = iw.clock.Now
		require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
			_, err := engine.Run(ctx, reconcile.RunParams{Mode: reconcile.ModeEnforce, Mutations: &reconcile.LocalMutationPolicy{Insert: true}, Providers: []reconcile.Provider{reconcile.ProviderStripe},
				PSPs: map[reconcile.Provider]reconcile.PSPBinding{reconcile.ProviderStripe: armed.Coverage[reconcile.ProviderStripe].Binding}, Since: start.Add(-day), Until: iw.clock.Now()})
			return err
		}))
		subs := iw.subscriptions(t, alice)
		require.Len(t, subs, 1, "the pass creates the subscription")
		require.Equal(t, sub, *subs[0].RailSubscriptionID)
		require.NotNil(t, subs[0].StartedAt)
		require.True(t, start.Equal(*subs[0].StartedAt), "Stripe's start, never its current period's: %s", subs[0].StartedAt)
		require.True(t, iw.entitled(t, alice, "member:gold"))
	})

	t.Run("OR-J60-S12/a-paused-stripe-subscription-lands-live-until-stripe-says-otherwise", func(t *testing.T) {
		iw := bootImportWorldDeclaring(t, true, nil, "stripe")
		iw.api = iw.alpha
		iw.stripe.AddProduct("prod_basic", "Basic")
		iw.stripe.AddPrice(stripemock.Price{ID: "price_basic", Product: "prod_basic", Amount: 999, Interval: "month"})
		day := 24 * time.Hour
		t0 := iw.clock.Now().Truncate(time.Second)
		at := func(d time.Duration) { iw.clock.advanceTo(t0.Add(d)) }
		// Stripe paused Alice's subscription: a payment method resumes it.
		paused := iw.stripe.AddSubscription(iw.stripe.AddCustomer(iw.alice.Email, "Alice", nil), "pm_alice", "price_basic", 999, t0, t0.Add(30*day))
		at(30 * day)
		iw.stripe.SetSubscriptionStatus(paused, "paused", false)
		at(40 * day)
		iw.start(t)

		imp := iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "stripe"}})
		_, err := invoke[*billing.Product](t.Context(), iw.api, "CreateProduct", billing.CreateProductParams{Key: "basic", DisplayName: "Basic", Entitlements: []string{"member:basic"}})
		require.NoError(t, err)
		_, err = invoke[*billing.Price](t.Context(), iw.api, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductKey: "basic", Key: "stripe-basic", PSP: "stripe", PriceID: "price_basic"})
		require.NoError(t, err)
		require.NoError(t, iw.link(t, imp.ID, billing.LinkPSPImportParams{}))
		requireLanded(t, iw.apply(t, imp.ID)[paused])

		sub := only(t, iw, customerOf(iw.alice))
		require.NotEqual(t, billing.SubscriptionEnded, sub.Status, "a pause is not a cancel")
		require.Nil(t, sub.EndedAt, "Stripe states no end")
		require.Nil(t, sub.EndReason)
		for _, m := range mrrMoves(t, iw.world, iw.alpha, customerOf(iw.alice)) {
			require.NotEqual(t, "churn", m.Kind, "no churn for a subscription Stripe holds")
		}
	})
}
