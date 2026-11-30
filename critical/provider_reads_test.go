//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/authtest"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/ccbillmock"
	embedded "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/reconcile"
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

	t.Run("OR-J60-S10/a-resume-leaves-a-period-start-no-source-recorded-unknown", func(t *testing.T) {
		a, p := newNMIWorld(t)
		p.core.AddPlan(nmimock.Plan{ID: "weekly", Name: "Weekly", Amount: "10.00", Days: 7})
		product, err := a.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: "nmi-membership", DisplayName: "NMI membership", Entitlements: []string{"nmi:member"}})
		require.NoError(t, err)
		price, err := a.alpha.CreateProviderPrice(t.Context(), billing.CreateProviderPriceParams{ProductID: product.ID, Key: "nmi-weekly", PSP: "nmi", PlanID: "weekly", Currency: "USD",
			AccessDurationHours: catalog.Value(168)})
		require.NoError(t, err)
		paidAt, due := a.clock.Now(), a.clock.Now().Add(7*24*time.Hour)
		vaultID := p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		vault := p.core.Vault(vaultID)
		schedule := p.core.AddSchedule(nmimock.Schedule{Vault: vaultID, Plan: "weekly", Amount: "10.00", Days: 7, Created: paidAt, NextBilling: due, Order: "legacy-nmi-membership"})
		sale := p.core.AddScheduleSale(schedule, paidAt)
		require.NoError(t, p.persist(t.Context()))
		customer := customerOf(a.alice)
		// The book recorded the membership's latest charge, not when it began.
		res, err := a.alpha.ImportBilling(t.Context(), billing.DeclaredBilling{AsOf: paidAt, DefaultPSP: billing.PSPRef{Key: "nmi"},
			Customers: []billing.DeclaredCustomer{{Customer: customer}},
			PaymentMethods: []billing.DeclaredPaymentMethod{{Customer: customer, Rail: "nmi", RailCustomerRef: vaultID, RailMethodRef: vault.BillingID, CreatedAt: paidAt,
				Card: &billing.CardDetails{Brand: ptr("visa"), Last4: ptr("4242")}}},
			Subscriptions: []billing.DeclaredSubscription{{SourceID: "startless-nmi-membership", Customer: customer, Price: price.ID, Rail: "nmi", RailSubscriptionID: schedule, PaidThrough: &due,
				PaymentMethod:    &billing.PaymentMethodRef{Rail: "nmi", RailCustomerRef: vaultID, RailMethodRef: vault.BillingID},
				AcceptedSchedule: &billing.DeclaredProviderSchedule{SourceReference: schedule, Amount: 10_000_000, Currency: "USD", IntervalHours: 168, FirstDueAt: due}}},
			Transactions: []billing.DeclaredTransaction{{RailSubscriptionID: schedule, TransactionID: sale.TransactionID, Type: "sale", Success: true, Amount: 10_000_000, Currency: "USD",
				OccurredAt: paidAt, NextBillingAt: &due}}})
		require.NoError(t, err)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		sub := onlySubscription(t, a.alpha, customer)
		enableLifecycleMaintenance(t, a)
		require.Equal(t, billing.SubscriptionActive, sub.Status)
		require.Nil(t, sub.CurrentPeriodStartsAt, "no source dates its period's start")
		require.True(t, due.Equal(*sub.CurrentPeriodEndsAt))
		path := "/v1/me/subscriptions/" + sub.ID.String()
		a.clock.Advance(24 * time.Hour)
		status, raw := a.request(t, http.MethodPost, path+"/cancel", a.aliceToken, map[string]any{"reason": "Pause renewal"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var canceled billing.Subscription
		require.NoError(t, json.Unmarshal(raw, &canceled))
		require.True(t, canceled.Resumable, "the NMI delete is deferred inside the paid period")
		a.clock.Advance(time.Hour)
		status, raw = a.request(t, http.MethodPost, path+"/resume", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		resumed, err := a.alpha.GetSubscription(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, resumed.Status)
		require.True(t, due.Equal(*resumed.CurrentPeriodEndsAt))
		require.Nil(t, resumed.CurrentPeriodStartsAt, "a resume buys no period and dates none: never the instant of the resume")
		require.True(t, entitled(t, a.alpha, sub.CustomerID, "nmi:member"))
	})

	t.Run("OR-J60-S11/a-ccbill-decline-states-no-amount-and-its-attempt-records-none", func(t *testing.T) {
		a := ccbillWebhookWorld(t, func(w *world) {
			now := w.clock.Now().UTC()
			at := now.Truncate(24 * time.Hour).Add(time.Hour)
			if at.After(now) {
				at = at.Add(-24 * time.Hour)
			}
			w.clock.Advance(at.Sub(now))
		})
		price := ccbillMemberPrice(t, a.alpha)
		alice := customerOf(a.alice)
		now := a.clock.Now().UTC().Truncate(time.Second)
		paid := now.Add(24 * time.Hour)
		importLegacyCCBill(t, a.alpha, now)(legacyCCBillMember(alice, price, ccbillStored, "0812233445566778801", paid))
		require.Equal(t, billing.SubscriptionActive, onlySubscription(t, a.alpha, alice).Status)

		// CCBill declines the rebill: its RenewalFailure names no amount or
		// currency.
		a.clock.Advance(paid.Add(time.Hour).Sub(a.clock.Now()))
		const declined = "0912233445566779911"
		status, body := ccbillNotice(t, a, "RenewalFailure", map[string]any{"subscriptionId": ccbillStored, "transactionId": declined,
			"failureReason": "Insufficient funds", "failureCode": "BE-140", "renewalDate": paid.Format(time.DateOnly), "nextRetryDate": paid.Add(72 * time.Hour).Format(time.DateOnly)})
		require.Equal(t, http.StatusOK, status, body)
		require.Equal(t, billing.SubscriptionPastDue, onlySubscription(t, a.alpha, alice).Status)
		var currency, cycleCurrency *string
		var amount int64
		var cycleAmount *int64
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT a.currency, a.amount, c.currency, c.amount FROM "+pgx.Identifier{a.schema, "payment_attempts"}.Sanitize()+" a JOIN "+
			pgx.Identifier{a.schema, "rebill_cycles"}.Sanitize()+" c ON c.merchant_id = a.merchant_id AND c.id = a.cycle_id WHERE a.merchant_id = $1 AND a.transaction_id = $2",
			a.alpha.MerchantID().UUID(), declined).Scan(&currency, &amount, &cycleCurrency, &cycleAmount))
		require.Nil(t, currency, "CCBill states no currency for the decline, so the attempt records none")
		require.Zero(t, amount, "nor the price's amount")
		require.NotNil(t, cycleCurrency)
		require.Equal(t, "USD", *cycleCurrency)
		require.NotNil(t, cycleAmount)
		require.EqualValues(t, 10_000_000, *cycleAmount, "the cycle it tried to collect bills the price")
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
		_, err := iw.api.CreateProduct(t.Context(), billing.CreateProductParams{Key: "gold", DisplayName: "Gold", Entitlements: []string{"member:gold"}})
		require.NoError(t, err)
		_, err = iw.api.CreateProviderPrice(t.Context(), billing.CreateProviderPriceParams{ProductKey: "gold", Key: "stripe-gold", PSP: "stripe", PriceID: "price_gold"})
		require.NoError(t, err)
		alice := customerOf(iw.alice)
		res, err := iw.alpha.ImportBilling(t.Context(), billing.DeclaredBilling{AsOf: iw.clock.Now(), DefaultPSP: billing.PSPRef{Key: "stripe"},
			Customers: []billing.DeclaredCustomer{{Customer: alice}},
			PaymentMethods: []billing.DeclaredPaymentMethod{{Customer: alice, Rail: "stripe", RailCustomerRef: customer, RailMethodRef: "pm_alice", CreatedAt: start,
				Card: &billing.CardDetails{Brand: ptr("visa"), Last4: ptr("4242")}}}})
		require.NoError(t, err)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		require.Empty(t, iw.subscriptions(t, alice))

		// An enforce pass creates the subscription Stripe bills her for.
		rt := embedded.Graph(iw.engine).Runtime
		database, err := producerDB(iw.pool, iw.schema)
		require.NoError(t, err)
		psps, err := iw.alpha.ListPSPs(t.Context(), billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		builder := reconcile.MerchantFetcherBuilder{StripeClients: rt.StripeClients, Config: rt.Config, Endpoints: rt.ProviderEndpoints, Merchants: rt.Merchants, DB: rt.DB,
			NMIClients: rt.NMIClients, Log: slog.Default()}
		ctx := merchant.WithID(t.Context(), iw.alpha.MerchantID())
		armed, provider, arming := builder.ArmPSP(ctx, iw.alpha.MerchantID(), psps.Items[0].ID.UUID())
		require.Equal(t, reconcile.PSPArmed, arming)
		require.Equal(t, reconcile.ProviderStripe, provider)
		engine := reconcile.NewEngine(database, embedded.Graph(iw.engine).Config, nil, map[reconcile.Provider]reconcile.RailFetcher{reconcile.ProviderStripe: armed.Fetchers[reconcile.ProviderStripe]}, nil)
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
		iw := bootImportWorldDeclaring(t, true, func(w *world) { w.clock.Advance(-60 * 24 * time.Hour) }, "stripe")
		iw.api = iw.alpha
		iw.stripe.AddProduct("prod_basic", "Basic")
		iw.stripe.AddPrice(stripemock.Price{ID: "price_basic", Product: "prod_basic", Amount: 999, Interval: "month"})
		day := 24 * time.Hour
		t0 := iw.clock.Now().Truncate(time.Second)
		at := func(d time.Duration) { iw.clock.Advance(t0.Add(d).Sub(iw.clock.Now())) }
		// Stripe paused Alice's subscription: a payment method resumes it.
		paused := iw.stripe.AddSubscription(iw.stripe.AddCustomer(iw.alice.Email, "Alice", nil), "pm_alice", "price_basic", 999, t0, t0.Add(30*day))
		at(30 * day)
		iw.stripe.SetSubscriptionStatus(paused, "paused", false)
		at(40 * day)
		iw.start(t)

		imp := iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "stripe"}})
		_, err := iw.api.CreateProduct(t.Context(), billing.CreateProductParams{Key: "basic", DisplayName: "Basic", Entitlements: []string{"member:basic"}})
		require.NoError(t, err)
		_, err = iw.api.CreateProviderPrice(t.Context(), billing.CreateProviderPriceParams{ProductKey: "basic", Key: "stripe-basic", PSP: "stripe", PriceID: "price_basic"})
		require.NoError(t, err)
		require.NoError(t, iw.link(t, imp.ID, billing.LinkPSPImportParams{}))
		recs := iw.apply(t, imp.ID)
		require.Equal(t, billing.PSPImportImported, recs[paused].State, "%v", deref(recs[paused].Reason))

		sub := only(t, iw, customerOf(iw.alice))
		require.NotEqual(t, billing.SubscriptionCanceled, sub.Status, "a pause is not a cancel")
		require.Nil(t, sub.EndedAt, "Stripe states no end")
		require.Nil(t, sub.CancelType)
		require.True(t, t0.Equal(*sub.StartedAt))
		for _, m := range mrrMoves(t, iw.world, iw.alpha, customerOf(iw.alice)) {
			require.NotEqual(t, "churn", m.Kind, "no churn for a subscription Stripe holds")
		}
	})
}
