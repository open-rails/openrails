//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/modules/dashboard"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/stripemock"
)

// TestDisputes is journey J46: chargebacks, inquiries and fraud reports.
func TestDisputes(t *testing.T) {
	t.Run("OR-J46-S01/a-chargeback-is-recorded-reversed-and-ends-its-charge", disputeChargeback)
	t.Run("OR-J46-S02/an-inquiry-books-and-cancels-nothing", disputeInquiry)
	t.Run("OR-J46-S03/a-prevented-dispute-is-no-chargeback", disputePrevented)
	t.Run("OR-J46-S04/a-won-dispute-stays-won", disputeWon)
	t.Run("OR-J46-S05/an-nmi-batch-records-every-entry", disputeNMIBatch)
	t.Run("OR-J46-S06/a-ccbill-chargeback-is-recorded", disputeCCBill)
	t.Run("OR-J46-S07/an-early-fraud-warning-refunds-its-charge", disputeFraudWarning)
	t.Run("OR-J46-S08/the-monitor-raises-and-escalates-told-incidents", disputeMonitor)
	t.Run("OR-J46-S09/mastercard-divides-by-the-previous-months-sales", disputeMastercardLag)
	t.Run("OR-J46-S10/the-program-in-force-is-the-months", disputeProgramDates)
	t.Run("OR-J46-S11/a-charged-back-card-is-never-charged-again", disputeBlockedCard)
	t.Run("OR-J46-S12/the-dispute-metrics-equal-the-records", disputeMetrics)
	t.Run("OR-J46-S13/a-restored-book-has-the-sources-program-standings", disputeStandingsRestore)
	t.Run("OR-J46-S14/refunds-carry-their-reason-and-count-in-no-ratio", disputeRefundReasons)
	t.Run("OR-J46-S15/a-chargeback-blocks-the-charged-card-only", disputeChargedCardOnly)
	t.Run("OR-J46-S16/a-report-on-an-unknown-charge-is-answered-and-kept-for-it", disputeUnknownCharge)
	t.Run("OR-J46-S17/an-unmatched-nmi-chargeback-is-attached-by-the-operator", disputeNMIAttach)
	t.Run("OR-J46-S18/an-nmi-chargeback-of-a-refunded-charge-books-the-processor-debit", disputeNMIRefunded)
	t.Run("OR-J46-S19/a-chargebacks-cancel-of-another-nmi-schedule-on-the-card-is-final", disputeOtherScheduleFinal)
	t.Run("OR-J46-S20/a-stripe-subscription-ended-by-a-chargeback-is-not-resumable", disputeStripeChargebackFinal)
	t.Run("OR-J46-S21/every-notice-of-an-unbookable-stripe-chargeback-is-one-item", disputeUnbookableOnce)
	t.Run("OR-J46-S22/one-customers-nmi-charges-book-the-chargeback-against-the-one-inside-its-day", disputeNMIClosest)
	t.Run("OR-J46-S23/a-ccbill-chargeback-before-its-charge-keeps-as-orphan-and-books-on-arrival-without-refund-proposal", disputeCCBillBeforeCharge)
	t.Run("OR-J46-S24/an-nmi-chargeback-matches-the-one-charge-inside-its-calendar-day", disputeNMISameDay)
	t.Run("OR-J46-S26/a-reprocessed-nmi-batch-books-an-entry-without-an-id-once", disputeNMIReprocessed)
	t.Run("OR-J46-S27/a-failed-nmi-chargeback-match-is-retried-and-books-the-entry-once", disputeNMIMatchFails)
	t.Run("OR-J46-S28/a-chargeback-withdraws-only-its-packs-rest-and-leaves-credit-bought-with-another-card", disputeOtherCardCredits)
	t.Run("OR-J46-S29/another-provider-billed-subscription-on-the-card-keeps-its-paid-period", disputeOtherKeepsPaidPeriod)
	t.Run("OR-J46-S31/the-program-ratios-are-read-from-the-records", disputeRatiosFromRecords)
	t.Run("OR-J46-S32/an-nmi-chargeback-near-several-identical-charges-matches-none-by-nearness", disputeNMINotByNearness)
	t.Run("OR-J46-S304/nmi-matches-the-settled-remainder-and-attaches-proven-debits-up-to-the-sale", disputeNMIRemainder)
	t.Run("OR-J46-S305/an-nmi-chargeback-attach-makes-room-by-releasing-a-held-refund", disputeNMIHeldRefund)
	t.Run("OR-J46-S306/stripe-books-overlapping-debit-and-exact-issuer-credits", disputeStripeCashMovements)
	t.Run("OR-J46-S307/nmi-books-a-full-debit-beside-a-settled-partial-refund", disputeNMIPartialRefund)
	t.Run("OR-J46-S308/a-second-reference-for-the-same-debit-is-kept-without-booking-it-twice", disputeDuplicateDebit)
	t.Run("OR-J46-S309/a-provider-refund-after-a-full-debit-books-within-the-refund-cap", disputeProviderRefundAfterDebit)
}

// finality is what a chargeback-canceled subscription's reads and resumes
// answer.
type finality struct {
	Resumable      bool
	CancelMode     billing.CancelMode
	CustomerResume int
	MerchantResume billing.ErrorCode
	Status         billing.SubscriptionStatus
}

// finalityOf reads the subscription, then resumes it as its customer and as
// the merchant.
func finalityOf(t *testing.T, a *authorityWorld, id billing.SubscriptionID) finality {
	t.Helper()
	read, err := a.alpha.Subscriptions().Get(t.Context(), id)
	require.NoError(t, err)
	out := finality{Resumable: read.Resumable, CancelMode: read.CancelMode}
	status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+id.String()+"/resume", a.aliceToken, map[string]any{})
	out.CustomerResume = status
	if status == http.StatusBadRequest {
		require.Contains(t, string(raw), "subscription can no longer be resumed")
	}
	_, err = invoke[*billing.Subscription](t.Context(), a.alpha, "ResumeSubscription", id)
	var refused *billing.StatusError
	if errors.As(err, &refused) {
		out.MerchantResume = refused.Code
	} else if err != nil {
		out.MerchantResume = billing.ErrorCode(err.Error())
	}
	after, err := a.alpha.Subscriptions().Get(t.Context(), id)
	require.NoError(t, err)
	out.Status = after.Status
	return out
}

var chargebackFinal = finality{Resumable: false, CancelMode: billing.CancelModeDestructive, CustomerResume: http.StatusBadRequest, MerchantResume: billing.CodeInvalidParam, Status: billing.SubscriptionEnded}

// A chargeback on one charge cancels the customer's NMI schedule billing the
// same card. OpenRails cannot keep NMI from charging the card while the
// schedule lives, so that cancel is final: no resume brings the schedule
// back while its NMI delete waits (here NMI answers 429). The schedule's own
// payment stands, so its paid access does too.
func disputeOtherScheduleFinal(t *testing.T) {
	a, p, charged := nmiEngineMembership(t)
	paid, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: charged.ID})
	require.NoError(t, err)
	require.Len(t, paid.Items, 1)
	payment := paid.Items[0]
	// The engine charge names its card, in alice's NMI vault.
	var card uuid.UUID
	var vault, billingID string
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT m.id, m.rail_customer_ref, m.rail_method_ref FROM "+pgx.Identifier{a.schema, "payments"}.Sanitize()+" p JOIN "+
		pgx.Identifier{a.schema, "payment_methods"}.Sanitize()+" m ON m.merchant_id = p.merchant_id AND m.id = p.payment_method_id WHERE p.merchant_id = $1 AND p.id = $2",
		a.alpha.MerchantID().UUID(), payment.ID.UUID()).Scan(&card, &vault, &billingID))

	// Alice's legacy NMI schedule bills the same card.
	p.core.AddPlan(nmimock.Plan{ID: "monthly-other", Name: "Monthly", Amount: "15.00", Days: 30})
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "nmi-other-schedule", DisplayName: "NMI schedule", Entitlements: []string{"nmi:other"}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "nmi-other-monthly", PSP: "nmi", PlanID: "monthly-other", Currency: "USD"})
	require.NoError(t, err)
	started, due := a.clock.Now(), a.clock.Now().Add(30*24*time.Hour)
	schedule := p.core.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly-other", Amount: "15.00", Days: 30, Created: started, NextBilling: due, Order: "legacy-other-schedule"})
	p.core.AddScheduleSale(schedule, started)
	require.NoError(t, p.persist(t.Context()))
	customer := charged.CustomerID
	landBook(t, a.alpha, billing.DeclaredBilling{AsOf: started, DefaultPSP: billing.PSPRef{Key: "nmi"},
		Customers:      []billing.DeclaredCustomer{{Customer: customer}},
		PaymentMethods: []billing.DeclaredPaymentMethod{{SourceID: "legacy-other-card", Customer: customer, Rail: "nmi", RailCustomerRef: vault, RailMethodRef: billingID}},
		Subscriptions:  []billing.DeclaredSubscription{{SourceID: "legacy-other-schedule", Customer: customer, Price: price.ID, Rail: "nmi", RailSubscriptionID: schedule}},
	})
	settleImport(t, a.world)
	subs, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), a.alpha, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: customer})
	require.NoError(t, err)
	i := slices.IndexFunc(subs.Items, func(s billing.Subscription) bool {
		return s.RailSubscriptionID != nil && *s.RailSubscriptionID == schedule
	})
	require.GreaterOrEqual(t, i, 0)
	other := subs.Items[i]
	require.Equal(t, billing.CollectionPolicyNMISchedule, other.CollectionPolicy)
	require.Equal(t, billing.SubscriptionActive, other.Status, "NMI's read settles the schedule")
	require.Equal(t, "verified", subscriptionReadState(t, a.world, other.ID), "NMI's read settles the schedule")
	var bills *uuid.UUID
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT COALESCE(s.payment_method_id, cu.default_payment_method_id) FROM "+pgx.Identifier{a.schema, "subscriptions"}.Sanitize()+" s LEFT JOIN "+
		pgx.Identifier{a.schema, "customers"}.Sanitize()+" cu ON cu.merchant_id = s.merchant_id AND cu.id = s.customer_id AND s.payment_method_id IS NULL AND s.price_id IS NOT NULL AND s.card_subscription"+
		" WHERE s.merchant_id = $1 AND s.id = $2", a.alpha.MerchantID().UUID(), other.ID.UUID()).Scan(&bills))
	require.NotNil(t, bills, "the schedule bills a card OpenRails holds")
	require.Equal(t, card, *bills, "the schedule bills the charged card its NMI vault holds")
	require.True(t, entitled(t, a.alpha, customer, "nmi:other"), "NMI's read grants the schedule's paid period")

	// NMI answers every request about the schedule 429, so its delete waits.
	about := func(r *http.Request) bool {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		return bytes.Contains(body, []byte(schedule)) || strings.Contains(r.URL.RawQuery, schedule)
	}
	p.core.TooManyRequests(about, 1000, time.Hour)
	armDestructive(t, a, true)
	startFleet(t, a.world)
	status, raw := nmiSignedDelivery(t, a, map[string]any{"event_id": "other-schedule-chargeback", "event_type": "chargeback.batch.complete", "event_body": map[string]any{
		"merchant": map[string]string{"id": "critical-gateway"}, "count": 1,
		"chargebacks": []map[string]string{{"id": "cb-other-schedule", "date": payment.CreatedAt.UTC().Format(time.DateOnly), "cc_number": "************4242", "amount": "10.00", "reason_code": "10.4", "reason": "Fraud"}}}}, "other-schedule-chargeback")
	require.Equal(t, http.StatusOK, status, raw)
	waitDisputeJobs(t, a)
	subscriptionState(t, a, charged.ID, "ended")
	canceled := subscriptionState(t, a, other.ID, "active")
	require.True(t, canceled.CancelAtPeriodEnd, "a period-end cancel keeps the paid period active until period end")
	require.NotNil(t, canceled.EndReason)
	require.Equal(t, billing.EndReasonMerchant, *canceled.EndReason, "the response cancels the other schedule on the card, whose own payment stands")

	got := finalityOf(t, a, other.ID)
	access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{"nmi:other"}})
	require.NoError(t, err)
	rows, err := a.pool.Query(t.Context(), "SELECT status FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
		" WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = 'provider_cancel' ORDER BY created_at", a.alpha.MerchantID().UUID(), other.ID.UUID())
	require.NoError(t, err)
	deletes, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	require.NotEmpty(t, deletes, "the cancel queues the schedule's NMI delete")
	type outcome struct {
		finality
		Entitled         bool
		DeleteSuperseded bool
	}
	periodEndFinal := chargebackFinal
	periodEndFinal.Status = billing.SubscriptionActive
	require.Equal(t, outcome{finality: periodEndFinal, Entitled: true}, outcome{finality: got, Entitled: access.Entitlements["nmi:other"], DeleteSuperseded: deletes[len(deletes)-1] == "superseded"},
		"a resume must not withdraw the delete that stops NMI charging the disputed card, and the paid period keeps its access (deletes: %v)", deletes)
}

// A chargeback of one of a customer's two NMI schedules on one card ends what
// the reversed charge bought, and NMI deletes the charged schedule though the
// merchant's destructive actions are disarmed: the notice is the provider's
// word. The other schedule's own payment stands: once armed, a merchant
// cancel naming the case stops it renewing, its access runs to the end of its
// paid period, NMI deletes it, and then its access ends. NMI never bills the
// card again.
func disputeOtherKeepsPaidPeriod(t *testing.T) {
	c := newClaimWorld(t)
	c.p.core.AddPlan(nmimock.Plan{ID: "weekly-extra", Name: "Weekly extra", Amount: "15.00", Days: 7})
	product, err := invoke[*billing.Product](t.Context(), c.a.alpha, "CreateProduct", billing.CreateProductParams{Key: "nmi-extra", DisplayName: "NMI extra", Entitlements: []string{"nmi:extra"}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), c.a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "nmi-extra-weekly", PSP: "nmi", PlanID: "weekly-extra", Currency: "USD"})
	require.NoError(t, err)

	// Ann pays both schedules with the one card in her NMI vault.
	ann := c.schedule(t, c.now.Add(-4*claimDay), c.now.Add(3*claimDay))
	c.p.core.AddScheduleSale(ann.schedule, ann.start)
	extra := claimed{customer: ann.customer, vault: ann.vault, start: c.now.Add(-2 * claimDay)}
	extra.end = extra.start.Add(7 * claimDay)
	extra.schedule = c.p.core.AddSchedule(nmimock.Schedule{Vault: ann.vault, Plan: "weekly-extra", Amount: "15.00", Days: 7, Created: extra.start, NextBilling: extra.end, Order: "legacy-extra-" + ann.vault})
	c.p.core.AddScheduleSale(extra.schedule, extra.start)
	res := c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{c.subscription(ann, "sub-ann", nil),
		{SourceID: "sub-ann-extra", Customer: ann.customer, Price: price.ID, Rail: "nmi", RailSubscriptionID: extra.schedule}}})
	require.ElementsMatch(t, []string{"sub-ann", "sub-ann-extra"}, res.Imported, "%v", res.Reasons)
	fleet := quietFleet(t, c.a.world)
	wakeJobs(t, fleet, "openrails.psp_reads")
	eventually(t, func() bool {
		return c.stored(t, ann).Read != nil && c.stored(t, extra).Read != nil && c.count(t, "psp_reads", "reasons <> '{unverified}'") == 0
	}, 3*time.Minute, 100*time.Millisecond, "the schedules' first reads finish")
	customer := ann.customer.UUID()
	require.Equal(t, 1, c.count(t, "payment_methods", "customer_id = $2", customer), "one card")
	require.Equal(t, 2, c.count(t, "subscriptions", "customer_id = $2 AND status = 'active' AND payment_method_id IS NOT NULL", customer), "both schedules bill it")
	require.Equal(t, 2, c.count(t, "payments", "customer_id = $2 AND payment_method_id IS NOT NULL", customer), "each sale names it")
	require.True(t, entitled(t, c.a.alpha, ann.customer, "nmi:member"))
	require.True(t, entitled(t, c.a.alpha, ann.customer, "nmi:extra"))
	subs, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), c.a.alpha, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: ann.customer})
	require.NoError(t, err)
	bySchedule := map[string]billing.Subscription{}
	for _, s := range subs.Items {
		require.NotNil(t, s.RailSubscriptionID)
		bySchedule[*s.RailSubscriptionID] = s
	}
	charged, other := bySchedule[ann.schedule], bySchedule[extra.schedule]
	require.NotNil(t, other.CurrentPeriodEndsAt)
	paidThrough := *other.CurrentPeriodEndsAt
	require.True(t, paidThrough.After(c.a.clock.Now()), "the other schedule is paid ahead")

	// Her bank charges back the first schedule's sale; destructive actions
	// are disarmed.
	status, body := nmiSignedDelivery(t, c.a, map[string]any{"event_id": "ann-member-chargeback", "event_type": "chargeback.batch.complete", "event_body": map[string]any{
		"merchant": map[string]string{"id": "critical-gateway"}, "count": 1,
		"chargebacks": []map[string]string{{"id": "cb-ann-member", "date": ann.start.UTC().Format(time.DateOnly), "cc_number": "************4242", "amount": "10.00", "reason_code": "10.4", "reason": "Fraud"}}}}, "ann-member-chargeback")
	require.Equal(t, http.StatusOK, status, body)
	waitDisputeJobs(t, c.a)
	cases, err := invoke[*billing.ListPage[billing.Dispute]](t.Context(), c.a.alpha, "ListDisputes", billing.DisputeListParams{})
	require.NoError(t, err)
	require.Len(t, cases.Items, 1)
	require.NotNil(t, cases.Items[0].ReversalPaymentID, "the chargeback is booked")
	ended := subscriptionState(t, c.a, charged.ID, "ended")
	require.Equal(t, billing.EndReasonChargeback, *ended.EndReason)
	require.False(t, entitled(t, c.a.alpha, ann.customer, "nmi:member"), "the reversed charge's access ends")
	require.Contains(t, cardStatuses(t, c.a, ann.customer), "disputed", "the card is never charged again")
	// A succeeded operation keeps no payload; its origin and reason say why,
	// and sent_attempt that the destructive-action breaker counted it.
	eventually(t, func() bool {
		wakeJobs(t, fleet, "openrails.provider_operation")
		return !c.p.core.ScheduleLive(ann.schedule) && c.count(t, "actions", "subscription_id = $2 AND intent_type = 'provider_cancel' AND status = 'succeeded' AND origin = 'provider' AND strpos(origin_reason, $3) > 0 AND sent_attempt IS NOT NULL",
			charged.ID.UUID(), cases.Items[0].ID.String()) == 1
	}, time.Minute, 200*time.Millisecond, "the notice deletes the charged schedule at NMI, disarmed and through the breaker, and the stop names the case")
	require.False(t, destructiveArmed(t, c.a.world, c.a.alpha.MerchantID()), "nothing armed destructive actions")

	// Stopping the other schedule waits for arming.
	require.NotNil(t, waiting(t, c.a), "the other schedule's cancel waits for arming")
	require.Equal(t, "active", c.stored(t, extra).Status)
	require.True(t, c.p.core.ScheduleLive(extra.schedule))
	armMerchant(t, c.a)
	var stopped billing.Subscription
	eventually(t, func() bool {
		cur, err := c.a.alpha.Subscriptions().Get(t.Context(), other.ID)
		if err != nil {
			return false
		}
		stopped = *cur
		return cur.Status == billing.SubscriptionActive && cur.CancelAtPeriodEnd
	}, 20*time.Second, 50*time.Millisecond, "the other schedule cancels at period end")
	require.True(t, entitled(t, c.a.alpha, ann.customer, "nmi:extra"), "its own payment was not reversed, so its access stands")
	before, err := c.a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: ann.customer, Entitlements: []string{"nmi:extra"}, At: paidThrough.Add(-time.Minute)})
	require.NoError(t, err)
	require.True(t, before.Entitlements["nmi:extra"], "to the end of its paid period")
	require.NotNil(t, stopped.EndReason)
	require.Equal(t, billing.EndReasonMerchant, *stopped.EndReason, "churn counts no chargeback of it")
	require.Equal(t, "CHARGEBACK "+cases.Items[0].ID.String()+" on the card", cancelReason(t, c.a.world, c.a.alpha.MerchantID().UUID(), other.ID.UUID()),
		"staff see why, on the cancel decision")
	require.Nil(t, stopped.EndedAt, "ended_at is unset until period end")
	require.NotNil(t, stopped.CurrentPeriodEndsAt)
	require.True(t, stopped.CurrentPeriodEndsAt.Equal(paidThrough), "it ends with its paid period: %s, not %s", paidThrough, *stopped.CurrentPeriodEndsAt)
	require.False(t, stopped.Resumable)

	// NMI's schedule is deleted, so it never renews.
	eventually(t, func() bool {
		wakeJobs(t, fleet, "openrails.provider_operation")
		return !c.p.core.ScheduleLive(extra.schedule)
	}, time.Minute, 200*time.Millisecond, "NMI deletes the other schedule")
	c.a.clock.advanceTo(paidThrough.Add(time.Hour))
	require.Empty(t, c.p.core.RunDue(), "NMI never bills the card again")
	for _, sub := range []billing.SubscriptionID{charged.ID, other.ID} {
		require.Equal(t, 1, c.count(t, "payments", "subscription_id = $2 AND amount > 0", sub.UUID()), "its one sale")
	}
	require.False(t, entitled(t, c.a.alpha, ann.customer, "nmi:extra"), "its access ends with its paid period")
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	endedOther := subscriptionState(t, c.a, other.ID, "ended")
	require.NotNil(t, endedOther.EndedAt)
	require.True(t, endedOther.EndedAt.Equal(paidThrough), "it ends with its paid period: %s, not %s", paidThrough, *endedOther.EndedAt)
}

// A Stripe subscription its provider ended for a chargeback, its paid period
// still ahead at Stripe, is final: nothing of it is resumable.
func disputeStripeChargebackFinal(t *testing.T) {
	var accounts *stripeAccounts
	a := newAuthorityWorld(t, func(w *world) {
		accounts = newStripeAccounts(t, w, "sk_test_old")
		w.posture = "full"
		m := cfgMerchant(w.cfg, "alpha")
		m.PSPs = billing.PSPs{"old": stripePSP("acct_old", "sk_test_old", false)}
		setCfgMerchant(&w.cfg, "alpha", m)
	})
	stripe := accounts.accounts["sk_test_old"].core
	stripe.AddProduct("prod_disputed", "Disputed membership")
	stripe.AddPrice(stripemock.Price{ID: "price_disputed_monthly", Product: "prod_disputed", Amount: 1000, Interval: "month"})
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "stripe-disputed", DisplayName: "Stripe membership", Entitlements: []string{"stripe:disputed"}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "stripe-disputed-monthly", PSP: "old", PriceID: "price_disputed_monthly"})
	require.NoError(t, err)
	asOf := a.clock.Now().Truncate(time.Second)
	start, end := asOf.Add(-48*time.Hour), asOf.Add(28*24*time.Hour)
	customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
	stripeCustomer := stripe.AddCustomer(a.alice.Email, "Disputed member", nil)
	remote := stripe.AddSubscription(stripeCustomer, "pm_disputed", "price_disputed_monthly", 1000, start, end)
	// Stripe ended it for a dispute of the charge that paid the period.
	stripe.EndSubscription(remote, "payment_disputed")
	armDestructive(t, a, true)
	imported := importStripeMember(t, a, "old", price.ID, customer, stripeCustomer, "pm_disputed", remote)
	sub := subscriptionState(t, a, imported.ID, "ended")
	require.NotNil(t, sub.EndReason)
	require.Equal(t, billing.EndReasonChargeback, *sub.EndReason, "Stripe says why it ended")
	require.Equal(t, chargebackFinal, finalityOf(t, a, sub.ID))
	require.Empty(t, stripe.Mutations(""), "no resume reaches Stripe")
}

// disputedMembership is alice's engine-renewed $10 Stripe membership with the
// charge and payment intent that paid it.
type disputedMembership struct {
	a              *authorityWorld
	p              *providerLedger
	sub            *billing.Subscription
	payment        billing.PaymentID
	charge, intent string
}

func newDisputedMembership(t *testing.T, configure ...func(*world)) *disputedMembership {
	t.Helper()
	a, p, sub := purchasedMembershipWith(t, 24, configure...)
	effects := p.effects(t)
	require.Len(t, effects, 1)
	paid, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
	require.NoError(t, err)
	require.Len(t, paid.Items, 1)
	return &disputedMembership{a: a, p: p, sub: sub, payment: paid.Items[0].ID, charge: effects[0].ID, intent: effects[0].Operation}
}

// dispute is a Stripe dispute of the membership's whole charge.
func (m *disputedMembership) dispute(id, status, caseType, reason string) stripemock.Object {
	return stripemock.Object{"id": id, "object": "dispute", "amount": int64(1000), "currency": "usd", "charge": m.charge, "payment_intent": m.intent,
		"status": status, "reason": reason, "created": m.a.clock.Now().Unix(),
		"payment_method_details": map[string]any{"type": "card", "card": map[string]any{"brand": "visa", "case_type": caseType, "network_reason_code": "10.4"}}}
}

func (m *disputedMembership) notice(t *testing.T, id, kind string, object stripemock.Object) {
	t.Helper()
	body := stripeNotice(t, id, kind, object)
	status, raw := callback(t, m.a, "acct_e2e", body, stripeSignature(body, "whsec_critical_fixture"))
	require.Equal(t, http.StatusOK, status, raw)
}

// reversals are the reversal rows of the membership's charge.
func (m *disputedMembership) reversals(t *testing.T) []billing.Payment {
	t.Helper()
	read, err := m.a.alpha.Payments().Get(t.Context(), m.payment)
	require.NoError(t, err)
	return read.Refunds
}

func (m *disputedMembership) entitled(t *testing.T) bool {
	t.Helper()
	access, err := m.a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: m.sub.CustomerID, Entitlements: []string{"membership:paid"}})
	require.NoError(t, err)
	return access.Entitlements["membership:paid"]
}

// An inquiry withdraws nothing: it books no reversal, cancels nothing and
// keeps access, and its closing undoes nothing because nothing was done. An
// inquiry the issuer escalates is a chargeback from that notice, booked once.
// The reconcile pull proposes nothing for an inquiry either.
func disputeInquiry(t *testing.T) {
	t.Run("webhooks", func(t *testing.T) {
		m := newDisputedMembership(t)
		untouched := func(why string) {
			t.Helper()
			require.Empty(t, m.reversals(t), why)
			current, err := m.a.alpha.Subscriptions().Get(t.Context(), m.sub.ID)
			require.NoError(t, err)
			require.Equal(t, "active", string(current.Status), why)
			require.True(t, m.entitled(t), why)
		}

		inquiry := m.dispute("dp_inquiry", "warning_needs_response", "inquiry", "general")
		m.notice(t, "evt_inquiry_created", "charge.dispute.created", inquiry)
		untouched("an inquiry is not a chargeback")
		inquiry["status"] = "warning_under_review"
		m.notice(t, "evt_inquiry_updated", "charge.dispute.updated", inquiry)
		untouched("an inquiry under review is not a chargeback")
		inquiry["status"] = "warning_closed"
		m.notice(t, "evt_inquiry_closed", "charge.dispute.closed", inquiry)
		untouched("a closed inquiry undoes nothing")

		escalated := m.dispute("dp_escalated", "warning_needs_response", "inquiry", "fraudulent")
		m.notice(t, "evt_escalated_created", "charge.dispute.created", escalated)
		untouched("the second inquiry is not a chargeback yet")
		escalated["status"] = "needs_response"
		escalated["payment_method_details"] = map[string]any{"type": "card", "card": map[string]any{"brand": "visa", "case_type": "chargeback", "network_reason_code": "10.4"}}
		m.notice(t, "evt_escalated_updated", "charge.dispute.updated", escalated)
		m.notice(t, "evt_escalated_withdrawn", "charge.dispute.funds_withdrawn", escalated)
		reversals := m.reversals(t)
		require.Len(t, reversals, 1, "the escalation books the chargeback once")
		require.Equal(t, billing.PaymentChargeback, reversals[0].Kind)
		require.Equal(t, decUSD(-10_000_000), reversals[0].Amount)
		canceled := subscriptionState(t, m.a, m.sub.ID, "ended")
		require.NotNil(t, canceled.EndReason)
		require.Equal(t, billing.EndReasonChargeback, *canceled.EndReason)
		require.False(t, m.entitled(t), "a chargeback ends access")
	})

	t.Run("reconcile-pull", func(t *testing.T) {
		iw, _ := pulledChargeback(t)
		eventually(t, func() bool { return waiting(t, iw.authorityWorld) != nil }, 20*time.Second, 50*time.Millisecond,
			"an advisory pull's chargeback waits for the merchant to be armed")
		require.False(t, responded(t, iw.authorityWorld, "dp_pulled"))
		armMerchant(t, iw.authorityWorld)
		eventually(t, func() bool { return responded(t, iw.authorityWorld, "dp_pulled") }, 20*time.Second, 50*time.Millisecond, "arming wakes it")
	})
	t.Run("a-notice-releases-a-pulled-case", func(t *testing.T) {
		iw, sub := pulledChargeback(t)
		eventually(t, func() bool { return waiting(t, iw.authorityWorld) != nil }, 20*time.Second, 50*time.Millisecond)
		trail(iw).send(t, "charge.dispute.updated", iw.stripe.Dispute("dp_pulled", sub, "under_review", "chargeback", "fraudulent"))
		eventually(t, func() bool { return responded(t, iw.authorityWorld, "dp_pulled") }, 20*time.Second, 50*time.Millisecond,
			"a provider's notice is no advisory pull's: the response runs unarmed")
		// The notice's chargeback ends the subscription: its provider cancel
		// runs on the fleet, after the response.
		eventually(t, func() bool { return len(iw.stripe.Mutations("")) == 1 }, 20*time.Second, 50*time.Millisecond)
		iw.stripeWrites = iw.stripe.Mutations("")
		require.Equal(t, "/v1/subscriptions/"+sub, iw.stripeWrites[0].Path)
		require.Equal(t, "true", iw.stripeWrites[0].Form.Get("cancel_at_period_end"), "Stripe stops billing it at its period end")
	})
}

// pulledChargeback is a Stripe membership imported by an advisory pull whose
// charge a later pull finds charged back, its webhook missed.
func pulledChargeback(t *testing.T) (*importWorld, string) {
	t.Helper()
	iw := newImportWorld(t, "stripe")
	iw.stripe.AddProduct("prod_member", "Member")
	iw.stripe.AddPrice(stripemock.Price{ID: "price_member", Product: "prod_member", Amount: 999, Interval: "month"})
	product, err := invoke[*billing.Product](t.Context(), iw.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: "member", DisplayName: "Member", Entitlements: []string{"member:paid"}})
	require.NoError(t, err)
	_, err = invoke[*billing.Price](t.Context(), iw.alphaRemote, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "stripe-member", PSP: "stripe", PriceID: "price_member"})
	require.NoError(t, err)
	start := iw.clock.Now().Add(-10 * 24 * time.Hour)
	customer := iw.stripe.AddCustomer(iw.alice.Email, "Alice", nil)
	sub := iw.stripe.AddSubscription(customer, "pm_alice", "price_member", 999, start, start.AddDate(0, 1, 0))
	since := start.Add(-24 * time.Hour)
	first := iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "stripe"}, HistorySince: &since})
	iw.apply(t, first.ID)
	iw.converge(t, customerOf(iw.alice), sub)
	require.True(t, iw.entitled(t, customerOf(iw.alice), "member:paid"))

	kinds := func() []billing.DisputeKind {
		recorded, err := invoke[*billing.ListPage[billing.Dispute]](t.Context(), iw.alpha, "ListDisputes", billing.DisputeListParams{})
		require.NoError(t, err)
		var out []billing.DisputeKind
		for _, d := range recorded.Items {
			out = append(out, d.Kind)
		}
		return out
	}
	iw.stripe.Dispute("dp_pulled", sub, "warning_needs_response", "inquiry", "general")
	iw.manual(t, "stripe")
	require.Equal(t, []billing.DisputeKind{billing.DisputeInquiry}, kinds(), "a missed webhook's inquiry is recorded by the pull")
	iw.stripe.Dispute("dp_pulled", sub, "needs_response", "chargeback", "fraudulent")
	iw.manual(t, "stripe")
	require.Equal(t, []billing.DisputeKind{billing.DisputeChargeback}, kinds(), "and so is its escalation")
	require.True(t, iw.entitled(t, customerOf(iw.alice), "member:paid"), "a pull lands nothing")
	return iw, sub
}

// responded reports whether the dispute's response finished.
func responded(t *testing.T, a *authorityWorld, dispute string) bool {
	t.Helper()
	var at *time.Time
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT responded_at FROM "+pgx.Identifier{a.schema, "disputes"}.Sanitize()+
		" WHERE merchant_id = $1 AND provider_ref = $2", a.alpha.MerchantID().UUID(), dispute).Scan(&at))
	return at != nil
}

// disputeOf is the one dispute recorded against payment.
func disputeOf(t *testing.T, a *authorityWorld, payment billing.PaymentID) billing.Dispute {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.Dispute]](t.Context(), a.alpha, "ListDisputes", billing.DisputeListParams{PaymentID: payment})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	return page.Items[0]
}

// cardStatuses are the statuses of customer's saved cards.
func cardStatuses(t *testing.T, a *authorityWorld, customer billing.CustomerID) []string {
	t.Helper()
	rows, err := a.pool.Query(t.Context(), "SELECT status FROM "+pgx.Identifier{a.schema, "payment_methods"}.Sanitize()+" WHERE merchant_id = $1 AND customer_id = $2 ORDER BY id",
		a.alpha.MerchantID().UUID(), customer.UUID())
	require.NoError(t, err)
	statuses, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return statuses
}

// standing is the PSP's standing in program for the month containing at.
func standing(t *testing.T, a *authorityWorld, program billing.DisputeProgram, at time.Time) billing.DisputeStanding {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.DisputeStanding]](t.Context(), a.alpha, "ListDisputePrograms", billing.DisputeProgramListParams{At: &at})
	require.NoError(t, err)
	for _, s := range page.Items {
		if s.Program == program {
			return s
		}
	}
	t.Fatalf("no %s standing in %+v", program, page.Items)
	return billing.DisputeStanding{}
}

// A chargeback is one dispute with its network, reason family and code; it
// books one reversal, ends the subscription and its access, blocks the card
// and asks staff to review the customer. Replays change nothing.
func disputeChargeback(t *testing.T) {
	m := newDisputedMembership(t)
	startFleet(t, m.a.world)
	d := m.dispute("dp_chargeback", "needs_response", "chargeback", "fraudulent")
	m.notice(t, "evt_chargeback_created", "charge.dispute.created", d)
	m.notice(t, "evt_chargeback_created", "charge.dispute.created", d)
	m.notice(t, "evt_chargeback_withdrawn", "charge.dispute.funds_withdrawn", d)

	reversals := m.reversals(t)
	require.Len(t, reversals, 1, "one reversal however often the chargeback is reported")
	require.Equal(t, billing.PaymentChargeback, reversals[0].Kind)
	require.Equal(t, decUSD(-10_000_000), reversals[0].Amount)
	dispute := disputeOf(t, m.a, m.payment)
	require.Equal(t, "dp_chargeback", dispute.ProviderRef)
	require.Equal(t, billing.DisputeChargeback, dispute.Kind)
	require.Equal(t, billing.DisputeOpen, dispute.Status)
	require.Equal(t, billing.NetworkVisa, dispute.Network)
	require.Equal(t, billing.DisputeFraud, dispute.Reason)
	require.Equal(t, "10.4", dispute.ReasonCode)
	require.NotNil(t, dispute.ChargebackAt)
	require.Equal(t, reversals[0].ID, *dispute.ReversalPaymentID)
	require.Equal(t, m.sub.CustomerID, *dispute.CustomerID)

	canceled := subscriptionState(t, m.a, m.sub.ID, "ended")
	require.Equal(t, billing.EndReasonChargeback, *canceled.EndReason)
	require.False(t, m.entitled(t), "a chargeback ends access")
	waitDisputeJobs(t, m.a)
	require.Contains(t, cardStatuses(t, m.a, m.sub.CustomerID), "disputed", "the charged-back card is never charged again")
	reviews := customerReviews(t, m.a.alpha)
	require.Len(t, reviews, 1)
	require.Equal(t, m.sub.CustomerID.String(), reviews[0].ItemKey)
}

// An RDR resolution returns the money as a refund (dispute_prevention); a
// Compelling Evidence 3.0 block moves none. Neither is a chargeback nor
// counts in a ratio.
func disputePrevented(t *testing.T) {
	t.Run("rdr-resolution-is-a-refund", func(t *testing.T) {
		m := newDisputedMembership(t)
		m.notice(t, "evt_rdr", "charge.dispute.created", m.dispute("dp_rdr", "lost", "resolution", "subscription_canceled"))
		reversals := m.reversals(t)
		require.Len(t, reversals, 1)
		require.Equal(t, billing.PaymentRefund, reversals[0].Kind)
		require.Equal(t, decUSD(-10_000_000), reversals[0].Amount)
		require.NotNil(t, reversals[0].RefundReason)
		require.Equal(t, billing.RefundDisputePrevention, *reversals[0].RefundReason)
		dispute := disputeOf(t, m.a, m.payment)
		require.Equal(t, billing.DisputePrevented, dispute.Kind)
		require.Equal(t, billing.DisputeClosed, dispute.Status)
		require.Nil(t, dispute.ChargebackAt)
		require.Equal(t, catalog.Decimal("0"), standing(t, m.a, billing.ProgramStripe, m.a.clock.Now()).Count)
		m.notice(t, "evt_rdr_stale", "charge.dispute.updated", m.dispute("dp_rdr", "warning_needs_response", "inquiry", "subscription_canceled"))
		dispute = disputeOf(t, m.a, m.payment)
		require.Equal(t, billing.DisputePrevented, dispute.Kind, "a stale inquiry notice reopens nothing")
		require.Equal(t, billing.DisputeClosed, dispute.Status)
		require.Len(t, m.reversals(t), 1)
	})
	t.Run("refund-first-is-the-resolution", func(t *testing.T) {
		m := newDisputedMembership(t)
		d := m.dispute("dp_rdr_late", "lost", "resolution", "subscription_canceled")
		ch := m.charge
		body := stripeNotice(t, "evt_rdr_refund", "refund.created", stripemock.Object{"id": "re_rdr", "object": "refund", "amount": int64(1000), "currency": "usd",
			"charge": ch, "payment_intent": m.intent, "status": "succeeded", "reason": "fraudulent", "created": m.a.clock.Now().Unix(), "metadata": map[string]string{}})
		status, raw := callback(t, m.a, "acct_e2e", body, stripeSignature(body, "whsec_critical_fixture"))
		require.Equal(t, http.StatusOK, status, raw)
		m.notice(t, "evt_rdr_after", "charge.dispute.created", d)
		reversals := m.reversals(t)
		require.Len(t, reversals, 1, "Stripe's refund is the resolution's")
		require.Equal(t, "re_rdr", reversals[0].TransactionID)
		dispute := disputeOf(t, m.a, m.payment)
		require.Equal(t, reversals[0].ID, *dispute.ReversalPaymentID)
		require.Equal(t, "re_rdr", absorbedRefund(t, m.a, "dp_rdr_late"))
	})
	t.Run("resolution-first-absorbs-the-refund", func(t *testing.T) {
		m := newDisputedMembership(t)
		m.notice(t, "evt_rdr_first", "charge.dispute.created", m.dispute("dp_rdr_first", "lost", "resolution", "subscription_canceled"))
		body := stripeNotice(t, "evt_rdr_refund_after", "refund.created", stripemock.Object{"id": "re_rdr_after", "object": "refund", "amount": int64(1000), "currency": "usd",
			"charge": m.charge, "payment_intent": m.intent, "status": "succeeded", "reason": "fraudulent", "created": m.a.clock.Now().Unix(), "metadata": map[string]string{}})
		for range 2 {
			status, raw := callback(t, m.a, "acct_e2e", body, stripeSignature(body, "whsec_critical_fixture"))
			require.Equal(t, http.StatusOK, status, raw)
		}
		require.Len(t, m.reversals(t), 1, "one refund, whichever arrives first")
		require.Equal(t, "re_rdr_after", absorbedRefund(t, m.a, "dp_rdr_first"))
	})
	t.Run("ce3-block-books-nothing", func(t *testing.T) {
		m := newDisputedMembership(t)
		m.notice(t, "evt_block", "charge.dispute.created", m.dispute("dp_block", "prevented", "block", "fraudulent"))
		require.Empty(t, m.reversals(t))
		require.True(t, m.entitled(t))
		dispute := disputeOf(t, m.a, m.payment)
		require.Equal(t, billing.DisputePrevented, dispute.Kind)
		require.Equal(t, catalog.Decimal("0"), standing(t, m.a, billing.ProgramStripe, m.a.clock.Now()).Count)
		require.Equal(t, catalog.Decimal("0"), standing(t, m.a, billing.ProgramVisaVAMP, m.a.clock.Now()).Count)
	})
}

// A won dispute returns the money and stays won: a late notice that it was
// opened reverses nothing. A lost one stays lost against a late notice from
// before the decision.
func disputeWon(t *testing.T) {
	t.Run("won", func(t *testing.T) {
		m := newDisputedMembership(t)
		d := m.dispute("dp_won", "needs_response", "chargeback", "product_not_received")
		d["payment_method_details"] = map[string]any{"type": "card", "card": map[string]any{"brand": "visa", "case_type": "chargeback", "network_reason_code": "13.1"}}
		m.notice(t, "evt_won_created", "charge.dispute.created", d)
		d["status"] = "won"
		m.notice(t, "evt_won_closed", "charge.dispute.closed", d)
		d["status"] = "needs_response"
		m.notice(t, "evt_won_late", "charge.dispute.updated", d)

		reversals := m.reversals(t)
		require.Len(t, reversals, 2, "the chargeback and its recovery")
		dispute := disputeOf(t, m.a, m.payment)
		require.Equal(t, billing.DisputeWon, dispute.Status)
		require.Equal(t, billing.DisputeNotReceived, dispute.Reason)
		require.NotNil(t, dispute.ClosedAt)
		require.NotNil(t, dispute.RecoveryPaymentID)
		require.NotNil(t, dispute.ReversalPaymentID)
	})
	t.Run("lost", func(t *testing.T) {
		m := newDisputedMembership(t)
		d := m.dispute("dp_lost", "needs_response", "chargeback", "fraudulent")
		m.notice(t, "evt_lost_created", "charge.dispute.created", d)
		d["status"] = "lost"
		m.notice(t, "evt_lost_closed", "charge.dispute.closed", d)
		d["status"] = "under_review"
		m.notice(t, "evt_lost_late", "charge.dispute.updated", d)
		dispute := disputeOf(t, m.a, m.payment)
		require.Equal(t, billing.DisputeLost, dispute.Status, "a notice from before the decision reopens nothing")
		require.NotNil(t, dispute.ClosedAt)
		require.Len(t, m.reversals(t), 1)
	})
}

// A CCBill chargeback is recorded with its reason and card network; CCBill
// reports no outcome.
func disputeCCBill(t *testing.T) {
	a := ccbillWebhookWorld(t)
	price := ccbillMemberPrice(t, a.alpha)
	carol := customerOf(a.alice)
	now := a.clock.Now().UTC().Truncate(time.Second)
	importLegacyCCBill(t, a, now)(legacyCCBillMember(carol, price, "334455667788990011", "0812233445566778803", now.Add(5*24*time.Hour)))
	status, body := ccbillNotice(t, a, "Chargeback", map[string]any{"subscriptionId": "0334455667788990011", "transactionId": "0812233445566778803",
		"amount": "10.00", "currencyCode": "840", "reason": "Fraudulent transaction", "cardType": "VISA"})
	require.Equal(t, http.StatusOK, status, body)
	page, err := invoke[*billing.ListPage[billing.Dispute]](t.Context(), a.alpha, "ListDisputes", billing.DisputeListParams{CustomerID: carol})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	dispute := page.Items[0]
	require.Equal(t, billing.RailCCBill, dispute.Rail)
	require.Equal(t, billing.DisputeChargeback, dispute.Kind)
	require.Equal(t, billing.DisputeUnreported, dispute.Status)
	require.Equal(t, billing.NetworkVisa, dispute.Network)
	require.Equal(t, billing.DisputeFraud, dispute.Reason)
	require.NotNil(t, dispute.ReversalPaymentID)
	require.NotNil(t, dispute.Amount)
	require.Equal(t, decUSD(10_000_000), *dispute.Amount)
}

func disputeCCBillBeforeCharge(t *testing.T) {
	a := ccbillWebhookWorld(t)
	fleet := quietFleet(t, a.world)
	price := ccbillMemberPrice(t, a.alpha)
	customer := customerOf(a.alice)
	now := a.clock.Now().UTC().Truncate(time.Second)
	const subRef, oldSale, renewalSale = "0334455667788990011", "0812233445566778803", "0812233445566779999"
	importLegacyCCBill(t, a, now)(legacyCCBillMember(customer, price, "334455667788990011", oldSale, now.Add(5*24*time.Hour)))
	sub := onlySubscription(t, a.alpha, customer)
	paid, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
	require.NoError(t, err)
	require.Len(t, paid.Items, 1)
	oldPayment := paid.Items[0]
	require.True(t, entitledTo(t, a.alpha, customer, "ccbill:member"))

	// Chargeback arrives before its renewal charge with the same $10.00 amount
	// as the older charge: it must NEVER fall back to the older charge.
	status, body := ccbillNotice(t, a, "Chargeback", map[string]any{"subscriptionId": subRef, "transactionId": renewalSale,
		"amount": "10.00", "currencyCode": "840", "reason": "Fraudulent transaction", "cardType": "VISA"})
	require.Equal(t, http.StatusOK, status, body)

	// Access is revoked immediately, the dispute is recorded without linking the
	// older charge, the older charge is untouched, and the chargeback is kept
	// as a charge.unknown orphan.
	canceled := onlySubscription(t, a.alpha, customer)
	require.Equal(t, billing.SubscriptionEnded, canceled.Status)
	require.Equal(t, billing.EndReasonChargeback, *canceled.EndReason)
	require.False(t, entitledTo(t, a.alpha, customer, "ccbill:member"))

	readOld, err := a.alpha.Payments().Get(t.Context(), oldPayment.ID)
	require.NoError(t, err)
	require.Equal(t, catalog.Decimal("0"), readOld.AmountRefunded, "older charge must never absorb an unknown charge's chargeback")
	require.Empty(t, readOld.Refunds)

	page, err := invoke[*billing.ListPage[billing.Dispute]](t.Context(), a.alpha, "ListDisputes", billing.DisputeListParams{})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Nil(t, page.Items[0].PaymentID)
	require.Nil(t, page.Items[0].ReversalPaymentID)
	require.NotNil(t, page.Items[0].CustomerID)
	require.Equal(t, customer, *page.Items[0].CustomerID)

	unknown := incidentsOf(t, a.alpha, incidents.OrphanUnplaced, "charge.unknown:", "")
	require.Len(t, unknown, 1, "chargeback is kept as a charge.unknown orphan")
	require.Empty(t, incidentsOf(t, a.alpha, incidents.LedgerUnbooked, "", ""))

	// The out-of-order RenewalSuccess arrives: the payment is recorded, the
	// kept chargeback replays against it, the dispute attaches and links its
	// reversal, and no refund proposal (pull.charge.after_cancel) is raised.
	renewedAt := now.Add(5 * 24 * time.Hour)
	a.clock.advanceTo(renewedAt)
	status, body = ccbillNotice(t, a, "RenewalSuccess", map[string]any{
		"subscriptionId": subRef, "transactionId": renewalSale,
		"billedAmount": "10.00", "billedCurrencyCode": "840",
		"timestamp": renewedAt.Format(time.DateTime), "renewalDate": renewedAt.Format(time.DateOnly),
		"nextRenewalDate": renewedAt.Add(30 * 24 * time.Hour).Format(time.DateOnly),
		"cardType":        "VISA", "last4": "1111",
	})
	require.Equal(t, http.StatusOK, status, body)
	wakeJobs(t, fleet, kindPlace)

	var renewalPayment *billing.Payment
	eventually(t, func() bool {
		listed, lerr := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
		if lerr != nil {
			return false
		}
		for _, item := range listed.Items {
			if item.TransactionID == renewalSale[1:] {
				full, gerr := a.alpha.Payments().Get(t.Context(), item.ID)
				if gerr == nil && len(full.Refunds) == 1 {
					renewalPayment = full
					return true
				}
			}
		}
		return false
	}, 30*time.Second, 50*time.Millisecond, "the replayed chargeback reverses its named renewal charge")

	require.Equal(t, decUSD(10_000_000), renewalPayment.AmountRefunded)
	require.Len(t, renewalPayment.Refunds, 1)
	require.Equal(t, billing.PaymentChargeback, renewalPayment.Refunds[0].Kind)

	readOld, err = a.alpha.Payments().Get(t.Context(), oldPayment.ID)
	require.NoError(t, err)
	require.Equal(t, catalog.Decimal("0"), readOld.AmountRefunded)
	require.Empty(t, readOld.Refunds)

	page, err = invoke[*billing.ListPage[billing.Dispute]](t.Context(), a.alpha, "ListDisputes", billing.DisputeListParams{})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.NotNil(t, page.Items[0].PaymentID)
	require.Equal(t, renewalPayment.ID, *page.Items[0].PaymentID)
	require.NotNil(t, page.Items[0].ReversalPaymentID)
	require.Equal(t, renewalPayment.Refunds[0].ID, *page.Items[0].ReversalPaymentID)

	eventually(t, func() bool { return len(openOrphans(t, a.world)) == 0 }, 20*time.Second, 50*time.Millisecond, "the chargeback orphan clears")
	require.Empty(t, incidentsOf(t, a.alpha, incidents.PullChargeAfterCancel, "", ""), "no refund proposal for a charge a chargeback reversed")
	require.Empty(t, incidentsOf(t, a.alpha, incidents.LedgerUnbooked, "", ""))
	require.Equal(t, billing.SubscriptionEnded, onlySubscription(t, a.alpha, customer).Status)
	require.False(t, entitledTo(t, a.alpha, customer, "ccbill:member"))
}

func (m *disputedMembership) fraudWarning(t *testing.T, event, kind, id string, actionable bool) {
	t.Helper()
	m.notice(t, event, kind, stripemock.Object{"id": id, "object": "radar.early_fraud_warning", "charge": m.charge,
		"payment_intent": m.intent, "fraud_type": "made_with_stolen_card", "actionable": actionable, "created": m.a.clock.Now().Unix(), "livemode": false})
}

// waitDisputeJobs waits until no dispute job is left to run now: the
// monitor's and the response's. A job in one of keep (a snoozed response)
// is allowed to stay.
func waitDisputeJobs(t *testing.T, a *authorityWorld, keep ...rivertype.JobState) {
	t.Helper()
	pending := []rivertype.JobState{rivertype.JobStateAvailable, rivertype.JobStateRunning, rivertype.JobStateRetryable, rivertype.JobStatePending, rivertype.JobStateScheduled}
	var waiting []string
	for _, state := range pending {
		if !slices.Contains(keep, state) {
			waiting = append(waiting, string(state))
		}
	}
	eventually(t, func() bool {
		var n int
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema + "_river", "river_job"}.Sanitize()+
			" WHERE kind IN ('openrails.dispute_monitor', 'openrails.dispute_response') AND state::text = ANY($1)", waiting).Scan(&n))
		return n == 0
	}, 20*time.Second, 50*time.Millisecond, "the dispute jobs ran")
}

// An actionable early fraud warning is a fraud report Visa counts; it refunds
// the charge in full once (fraud_warning, sent to Stripe as fraudulent), ends
// what it paid for and blocks the card, however often and in whatever events
// the report arrives, without waiting for the destructive switch; one any
// event calls unactionable is not acted on. A charge already in dispute is
// not refunded; a charge with nothing left to refund is still ended. A merchant
// that records reports only refunds nothing. Below a full write posture the
// response waits, raises one incident told once, and runs when the posture
// is raised.
func disputeFraudWarning(t *testing.T) {
	t.Run("refunds-by-default", func(t *testing.T) {
		m := newDisputedMembership(t)
		armDestructive(t, m.a, true)
		startFleet(t, m.a.world)
		m.fraudWarning(t, "evt_efw_created", "radar.early_fraud_warning.created", "issfr_refund", true)
		m.fraudWarning(t, "evt_efw_created", "radar.early_fraud_warning.created", "issfr_refund", true)
		m.fraudWarning(t, "evt_efw_again", "radar.early_fraud_warning.created", "issfr_refund", true)
		m.fraudWarning(t, "evt_efw_updated", "radar.early_fraud_warning.updated", "issfr_refund", true)
		eventually(t, func() bool {
			reversals := m.reversals(t)
			return len(reversals) == 1 && reversals[0].Status == billing.PaymentSucceeded
		}, 20*time.Second, 50*time.Millisecond, "one refund, settled at the provider")
		reversals := m.reversals(t)
		require.Equal(t, billing.PaymentRefund, reversals[0].Kind)
		require.Equal(t, decUSD(-10_000_000), reversals[0].Amount)
		require.Equal(t, billing.RefundFraudWarning, *reversals[0].RefundReason)
		var reasons []string
		rows, err := m.p.pool.Query(t.Context(), "SELECT object->>'reason' FROM "+pgx.Identifier{m.p.schema, "effects"}.Sanitize()+" WHERE kind = 'refund'")
		require.NoError(t, err)
		reasons, err = pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		require.Equal(t, []string{"fraudulent"}, reasons, "Stripe is told the refund answers fraud")
		subscriptionState(t, m.a, m.sub.ID, "ended")
		require.False(t, m.entitled(t))
		require.Contains(t, cardStatuses(t, m.a, m.sub.CustomerID), "disputed")
		warning := disputeOf(t, m.a, m.payment)
		require.Equal(t, billing.DisputeFraudWarning, warning.Kind, "the report is one case of the charge")
		require.Equal(t, billing.DisputeResponseRefunded, *warning.Response)
		require.Equal(t, reversals[0].ID, *warning.ReversalPaymentID, "the case names its refund")
		require.Equal(t, catalog.Decimal("1"), standing(t, m.a, billing.ProgramVisaVAMP, m.a.clock.Now()).Count, "Visa counts the report once, refunded or not")
	})
	t.Run("spent-credits-allow-the-refund", func(t *testing.T) {
		s := newCreditShop(t)
		amount := int64(10_000_000)
		payment, _ := s.buy(t, s.pack(t, "fraud-pack", amount, amount, 365), amount, "fraud-pack")
		s.spend(t, amount, "spend-before-fraud-warning")
		m := &mixedSale{a: s.a, p: s.p}
		charge, intent := m.charge(t, payment)

		startFleet(t, s.a.world)
		m.notice(t, "evt_efw_spent_pack", "radar.early_fraud_warning.created", stripemock.Object{
			"id": "issfr_spent_pack", "object": "radar.early_fraud_warning", "charge": charge,
			"payment_intent": intent, "fraud_type": "made_with_stolen_card", "actionable": true,
			"created": s.a.clock.Now().Unix(), "livemode": false,
		})

		var refund billing.Payment
		eventually(t, func() bool {
			read, err := s.a.alpha.Payments().Get(t.Context(), payment)
			require.NoError(t, err)
			if len(read.Refunds) != 1 || read.Refunds[0].Status != billing.PaymentSucceeded {
				return false
			}
			refund = read.Refunds[0]
			return true
		}, 20*time.Second, 50*time.Millisecond, "the spent credits do not prevent a settled refund")
		require.Equal(t, billing.PaymentRefund, refund.Kind)
		require.Equal(t, decUSD(-amount), refund.Amount)
		require.Equal(t, billing.RefundFraudWarning, *refund.RefundReason)
		require.EqualValues(t, 0, creditAdjustmentUnits(t, s.a.world, refund.ID.UUID()))
	})
	t.Run("a-disputed-charge-is-not-refunded", func(t *testing.T) {
		m := newDisputedMembership(t)
		startFleet(t, m.a.world)
		m.notice(t, "evt_open_inquiry", "charge.dispute.created", m.dispute("dp_open_inquiry", "warning_needs_response", "inquiry", "fraudulent"))
		m.fraudWarning(t, "evt_efw_disputed", "radar.early_fraud_warning.created", "issfr_disputed", true)
		waitDisputeJobs(t, m.a)
		require.Empty(t, m.reversals(t), "the open inquiry decides the charge")
		require.True(t, m.entitled(t))
	})
	t.Run("unactionable-stays-so", func(t *testing.T) {
		m := newDisputedMembership(t)
		startFleet(t, m.a.world)
		m.fraudWarning(t, "evt_efw_unactionable", "radar.early_fraud_warning.created", "issfr_unactionable", false)
		m.fraudWarning(t, "evt_efw_actionable", "radar.early_fraud_warning.updated", "issfr_unactionable", true)
		waitDisputeJobs(t, m.a)
		require.Empty(t, m.reversals(t), "a report one event called unactionable stays so")
		require.True(t, m.entitled(t))
	})
	t.Run("record-only", func(t *testing.T) {
		m := newDisputedMembership(t, func(w *world) {
			declaration := cfgMerchant(w.cfg, "alpha")
			declaration.FraudWarningRefund = ptr(billing.FraudWarningRecord)
			setCfgMerchant(&w.cfg, "alpha", declaration)
		})
		startFleet(t, m.a.world)
		m.fraudWarning(t, "evt_efw_record", "radar.early_fraud_warning.created", "issfr_record", true)
		waitDisputeJobs(t, m.a)
		require.Empty(t, m.reversals(t))
		require.True(t, m.entitled(t))
		require.Equal(t, catalog.Decimal("1"), standing(t, m.a, billing.ProgramVisaVAMP, m.a.clock.Now()).Count)
	})
	t.Run("a-held-response-waits-and-wakes", func(t *testing.T) {
		m := newDisputedMembership(t)
		armDestructive(t, m.a, true)
		setPosture(t, m.a, "limited")
		fleet := startFleet(t, m.a.world)
		m.fraudWarning(t, "evt_efw_limited", "radar.early_fraud_warning.created", "issfr_limited", true)
		var held *billing.Incident
		eventually(t, func() bool {
			held = waiting(t, m.a)
			return held != nil
		}, 20*time.Second, 50*time.Millisecond, "a held response is an incident")
		require.Equal(t, "high", held.Severity)
		require.True(t, held.NeedsPerson)
		waitDisputeJobs(t, m.a)
		require.Equal(t, 1, incidentNoticeJobs(t, fleet, held.ID), "told once")
		require.Empty(t, m.reversals(t), "the refund waits with everything else")
		require.True(t, m.entitled(t), "access stays while the refund cannot be sent")
		require.NotContains(t, cardStatuses(t, m.a, m.sub.CustomerID), "disputed")
		changePosture(t, m.a, ops.ProviderWritesFull)
		eventually(t, func() bool {
			reversals := m.reversals(t)
			return len(reversals) == 1 && reversals[0].Status == billing.PaymentSucceeded
		}, 20*time.Second, 50*time.Millisecond, "a full posture wakes it")
		require.False(t, m.entitled(t))
		eventually(t, func() bool { return waiting(t, m.a) == nil }, 20*time.Second, 50*time.Millisecond, "and resolves the incident")
	})
	t.Run("nothing-to-refund-still-ends", func(t *testing.T) {
		m := newDisputedMembership(t)
		armDestructive(t, m.a, true)
		startFleet(t, m.a.world)
		_, err := m.a.alpha.Payments().Refund(t.Context(), m.payment, billing.RefundPaymentParams{Full: true}, openrails.WithIdempotencyKey("efw-prior-refund"))
		require.NoError(t, err)
		m.fraudWarning(t, "evt_efw_refunded", "radar.early_fraud_warning.created", "issfr_refunded", true)
		waitDisputeJobs(t, m.a)
		warnings, err := invoke[*billing.ListPage[billing.Dispute]](t.Context(), m.a.alpha, "ListDisputes", billing.DisputeListParams{Kind: []billing.DisputeKind{billing.DisputeFraudWarning}})
		require.NoError(t, err)
		require.Len(t, warnings.Items, 1)
		require.Equal(t, "issfr_refunded", warnings.Items[0].ProviderRef)
		require.Equal(t, billing.DisputeResponseNothingToRefund, *warnings.Items[0].Response)
		require.Len(t, m.reversals(t), 1, "the earlier refund only")
		subscriptionState(t, m.a, m.sub.ID, "ended")
		require.Contains(t, cardStatuses(t, m.a, m.sub.CustomerID), "disputed")
	})
}

// sales is a world of one-off $10 Stripe sales.
type sales struct {
	a       *authorityWorld
	p       *providerLedger
	price   billing.PriceID
	amount  int64
	charges map[billing.PaymentID][2]string
}

func newSales(t *testing.T, configure ...func(*world)) *sales {
	t.Helper()
	return newSalesAtPrice(t, 10_000_000, configure...)
}

func newSalesAtPrice(t *testing.T, amount int64, configure ...func(*world)) *sales {
	t.Helper()
	a, p := newPaymentWorld(t, configure...)
	armDestructive(t, a, true)
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "download", DisplayName: "Download", Ownership: catalog.OwnershipConsumable, Entitlements: []string{"download:owned"}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "download", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(amount)}})
	require.NoError(t, err)
	return &sales{a: a, p: p, price: price.ID, amount: amount, charges: map[billing.PaymentID][2]string{}}
}

func (s *sales) buy(t *testing.T, key string) billing.Payment {
	t.Helper()
	return s.buyAs(t, s.a.aliceToken, key)
}

// buyAs is one sale to the customer token signs in.
func (s *sales) buyAs(t *testing.T, token, key string) billing.Payment {
	t.Helper()
	input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: s.price}}, ExpectedTotal: ptr(decUSD(s.amount)), Reusable: ptr(true),
		Payment: &billing.PaymentParams{Token: s.p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
	status, raw := s.a.request(t, http.MethodPost, "/v1/me/checkout-sessions", token, input, map[string]string{"Idempotency-Key": key})
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoice(t, s.a, raw)
	paid, err := s.a.alpha.Payments().Get(t.Context(), *invoice.Payment.PaymentID)
	require.NoError(t, err)
	for _, effect := range s.p.effects(t) {
		if effect.Kind == "charge" && (effect.ID == paid.TransactionID || effect.Operation == paid.TransactionID) {
			s.charges[paid.ID] = [2]string{effect.ID, effect.Operation}
		}
	}
	require.Contains(t, s.charges, paid.ID)
	return *paid
}

func (s *sales) chargeback(t *testing.T, payment billing.PaymentID, id string) {
	t.Helper()
	s.dispute(t, payment, "evt_"+id, "charge.dispute.created", id, "needs_response", "chargeback", "fraudulent", "10.4")
}

// dispute is Stripe's notice of a dispute of payment's whole charge.
func (s *sales) dispute(t *testing.T, payment billing.PaymentID, event, kind, id, status, caseType, reason, code string) {
	t.Helper()
	ch := s.charges[payment]
	d := stripemock.Object{"id": id, "object": "dispute", "amount": int64(1000), "currency": "usd", "charge": ch[0], "payment_intent": ch[1],
		"status": status, "reason": reason, "created": s.a.clock.Now().Unix(),
		"payment_method_details": map[string]any{"type": "card", "card": map[string]any{"brand": "visa", "case_type": caseType, "network_reason_code": code}}}
	body := stripeNotice(t, event, kind, d)
	code2, raw := callback(t, s.a, "acct_e2e", body, stripeSignature(body, "whsec_critical_fixture"))
	require.Equal(t, http.StatusOK, code2, raw)
}

// The dispute metrics equal the records: disputes by kind, reason, outcome
// and the disputed charge's kind, the win rate, the chargeback rate by
// network against the networks' levels, fraud warnings by outcome and
// refunds by reason. A card merchant's overview carries the programs widget,
// whose read answers.
func disputeMetrics(t *testing.T) {
	// The fraud report is recorded as it arrives, not refunded later.
	s := newSales(t, func(w *world) {
		declaration := cfgMerchant(w.cfg, "alpha")
		declaration.FraudWarningRefund = ptr(billing.FraudWarningRecord)
		setCfgMerchant(&w.cfg, "alpha", declaration)
	})
	var paid []billing.Payment
	for i := range 4 {
		paid = append(paid, s.buy(t, fmt.Sprintf("metrics-sale-%d", i)))
	}
	s.chargeback(t, paid[0].ID, "dp_metrics_fraud")
	s.dispute(t, paid[1].ID, "evt_metrics_won_created", "charge.dispute.created", "dp_metrics_won", "needs_response", "chargeback", "product_not_received", "13.1")
	s.dispute(t, paid[1].ID, "evt_metrics_won_closed", "charge.dispute.closed", "dp_metrics_won", "won", "chargeback", "product_not_received", "13.1")
	s.dispute(t, paid[2].ID, "evt_metrics_inquiry", "charge.dispute.created", "dp_metrics_inquiry", "warning_needs_response", "inquiry", "general", "")
	_, err := s.a.alpha.Payments().Refund(t.Context(), paid[3].ID, billing.RefundPaymentParams{Full: true, RefundReason: billing.RefundDuplicate}, openrails.WithIdempotencyKey("metrics-refund"))
	require.NoError(t, err)
	ch := s.charges[paid[2].ID]
	body := stripeNotice(t, "evt_metrics_efw", "radar.early_fraud_warning.created", stripemock.Object{"id": "issfr_metrics", "object": "radar.early_fraud_warning",
		"charge": ch[0], "payment_intent": ch[1], "fraud_type": "made_with_stolen_card", "actionable": true, "created": s.a.clock.Now().Unix()})
	status, raw := callback(t, s.a, "acct_e2e", body, stripeSignature(body, "whsec_critical_fixture"))
	require.Equal(t, http.StatusOK, status, raw)

	window := &billing.MetricsRange{Last: "30d"}
	by := func(measure, dim string, filters map[string][]string) map[string]int64 {
		t.Helper()
		return split(t, metricTable(t, s.a.alpha, billing.QueryMetricsParams{Measures: []string{measure}, By: []string{dim}, Filters: filters, Range: window}), dim, measure)
	}
	require.Equal(t, map[string]int64{"chargeback": 2, "inquiry": 1}, by("disputes", "dispute_kind", nil))
	require.Equal(t, map[string]int64{"fraud": 1, "not_received": 1}, by("disputes", "dispute_reason", map[string][]string{"dispute_kind": {"chargeback"}}))
	require.Equal(t, map[string]int64{"open": 2, "won": 1}, by("disputes", "outcome", nil))
	require.Equal(t, map[string]int64{"initial": 3}, by("disputes", "kind", nil), "every disputed charge was a first sale")
	require.Equal(t, map[string]int64{"recorded": 1}, by("fraud_warnings", "outcome", nil))
	require.Equal(t, map[string]int64{"duplicate": 1}, by("payments", "refund_reason", map[string][]string{"payment_kind": {"refund"}}))
	rates := metricTable(t, s.a.alpha, billing.QueryMetricsParams{Measures: []string{"chargeback_rate"}, By: []string{"network"}, Range: window})
	require.Len(t, rates, 1)
	require.Equal(t, "visa", rates[0]["network"])
	require.InDelta(t, 0.5, fraction(t, rates[0]["chargeback_rate"]), 1e-12, "two chargebacks of four visa sales")

	vamp := only(t, metricTable(t, s.a.alpha, billing.QueryMetricsParams{Measures: []string{"vamp_ratio"}, Range: window}))
	require.InDelta(t, 0.75, fraction(t, vamp["vamp_ratio"]), 1e-12, "two chargebacks and a fraud report of four visa sales")
	schema, err := invoke[*billing.MetricsSchema](t.Context(), s.a.alpha, "GetMetricsSchema")
	require.NoError(t, err)
	lines := map[string]int{}
	for _, m := range schema.Measures {
		lines[m.Name] = len(m.Thresholds)
	}
	require.Zero(t, lines["chargeback_rate"], "a chargeback rate is no program's ratio")
	require.Equal(t, 3, lines["vamp_ratio"], "Visa's warning, and its excessive level before and from 1 April 2026")
	require.Equal(t, 3, lines["ecm_ratio"], "Mastercard's warning, excessive and high excessive levels")
	board, err := invoke[*ops.Dashboard](t.Context(), s.a.alpha, "GetDashboard")
	require.NoError(t, err)
	programs := 0
	var chargebackTile *ops.DashboardWidget
	for i := range board.Widgets {
		w := &board.Widgets[i]
		if w.Viz == dashboard.Programs {
			programs++
		}
		if w.ID == "kpi-chargeback-ratio" {
			chargebackTile = w
		}
	}
	require.NotNil(t, chargebackTile, "a card merchant's payment health keeps the chargeback ratio headline KPI")
	require.Equal(t, []string{"vamp_ratio"}, chargebackTile.Query.Measures)
	require.Equal(t, 0, programs, "dispute programs table lives on /payments/health, not default overview")
	standings, err := invoke[*billing.ListPage[billing.DisputeStanding]](t.Context(), s.a.alpha, "ListDisputePrograms", billing.DisputeProgramListParams{})
	require.NoError(t, err)
	require.NotEmpty(t, standings.Items)
	require.Equal(t, catalog.Decimal("3"), standing(t, s.a, billing.ProgramVisaVAMP, s.a.clock.Now()).Count, "two chargebacks and a fraud report")
}

// thresholdIncident is the open threshold incident of program, if any.
func thresopenIncidentAbout(t *testing.T, a *authorityWorld, psp billing.PSPID, program billing.DisputeProgram) *billing.Incident {
	t.Helper()
	subject := "threshold:" + psp.String() + ":" + string(program) + ":" + a.clock.Now().UTC().Format("2006-01")
	for _, f := range incidentsOf(t, a.alpha, incidents.DisputesReview, subject, "") {
		if f.Subject == subject {
			return &f
		}
	}
	return nil
}

// customerReviews are the open disputes incidents asking staff to review the
// customers a chargeback was filed against, an item each.
func customerReviews(t *testing.T, client *openrails.Client) []billing.Incident {
	t.Helper()
	return incidentsOf(t, client, incidents.DisputesReview, "customer_review", "")
}

// Chargebacks that bring a PSP's ratio to its acquirer limit's warning raise
// one high incident, told once; at the limit it escalates to critical and is
// told again. Sales that settle afterwards re-evaluate it, and enough of
// them resolve it. The minimums are actual counts, never projected ones.
func disputeMonitor(t *testing.T) {
	s := newSales(t, func(w *world) {
		// Thirty sales in a minute: the purchase limit is not under test.
		w.cfg.RateLimits.Purchase = &billing.RateLimit{RequestsPerMinute: 100}
		declaration := cfgMerchant(w.cfg, "alpha")
		psp := declaration.PSPs["stripe"]
		psp.Settings["dispute_ratio_limit"] = "60%"
		declaration.PSPs["stripe"] = psp
		setCfgMerchant(&w.cfg, "alpha", declaration)
	})
	fleet := startFleet(t, s.a.world)
	var paid []billing.Payment
	for i := range 10 {
		paid = append(paid, s.buy(t, fmt.Sprintf("monitor-sale-%d", i)))
	}
	psp := *paid[0].PSPID
	for i := range 4 {
		s.chargeback(t, paid[i].ID, fmt.Sprintf("dp_monitor_%d", i))
	}
	waitDisputeJobs(t, s.a)
	require.Nil(t, thresopenIncidentAbout(t, s.a, psp, billing.ProgramAcquirer), "four chargebacks are under every minimum, whatever the projection")
	require.Equal(t, billing.DisputeLevelNone, standing(t, s.a, billing.ProgramAcquirer, s.a.clock.Now()).Level)

	s.chargeback(t, paid[4].ID, "dp_monitor_4")
	var warning *billing.Incident
	eventually(t, func() bool {
		warning = thresopenIncidentAbout(t, s.a, psp, billing.ProgramAcquirer)
		return warning != nil
	}, 20*time.Second, 50*time.Millisecond, "5 of 10 is past two thirds of 60%%: a high incident")
	require.Equal(t, "high", warning.Severity)
	require.True(t, warning.NeedsPerson)
	require.Equal(t, 1, incidentNoticeJobs(t, fleet, warning.ID), "told once")
	acquirer := standing(t, s.a, billing.ProgramAcquirer, s.a.clock.Now())
	require.Equal(t, billing.DisputeLevelWarning, acquirer.Level)
	require.Equal(t, catalog.Decimal("5"), acquirer.Count)
	require.Equal(t, catalog.Decimal("10"), acquirer.Denominator)

	s.chargeback(t, paid[5].ID, "dp_monitor_5")
	eventually(t, func() bool {
		f := thresopenIncidentAbout(t, s.a, psp, billing.ProgramAcquirer)
		return f != nil && f.Severity == "critical"
	}, 20*time.Second, 50*time.Millisecond, "6 of 10 is the limit: the incident escalates")
	require.Equal(t, 2, incidentNoticeJobs(t, fleet, warning.ID), "graver, it is told again")
	require.Equal(t, billing.DisputeLevelExcessive, standing(t, s.a, billing.ProgramAcquirer, s.a.clock.Now()).Level)
	require.NotNil(t, thresopenIncidentAbout(t, s.a, psp, billing.ProgramStripe), "Stripe's own 0.75% is passed too")

	for i := 10; i < 30; i++ {
		s.buy(t, fmt.Sprintf("monitor-sale-%d", i))
	}
	eventually(t, func() bool {
		return thresopenIncidentAbout(t, s.a, psp, billing.ProgramAcquirer) == nil
	}, 20*time.Second, 50*time.Millisecond, "6 of 30 is under the warning: the settled sales resolve the incident")
}

// Mastercard divides a month's chargebacks by the previous month's sales;
// Visa by the month's own.
func disputeMastercardLag(t *testing.T) {
	s := newSales(t)
	base := s.buy(t, "lag-sale")
	now := s.a.clock.Now().UTC()
	month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, -2, 0)
	recordSales(t, s.a, base.ID, month.AddDate(0, -1, 3), "mastercard", 1000, false)
	recordSales(t, s.a, base.ID, month.AddDate(0, 0, 5), "mastercard", 10, false)
	recordCases(t, s.a, base.ID, month.AddDate(0, 0, 5), "mastercard", billing.DisputeChargeback, 20)
	recordSales(t, s.a, base.ID, month.AddDate(0, 0, 5), "visa", 400, false)
	recordCases(t, s.a, base.ID, month.AddDate(0, 0, 5), "visa", billing.DisputeChargeback, 4)
	at := month.AddDate(0, 0, 20)
	ecp := standing(t, s.a, billing.ProgramMastercardECP, at)
	require.Equal(t, catalog.Decimal("20"), ecp.Count)
	require.Equal(t, catalog.Decimal("1000"), ecp.Denominator, "the previous month's sales")
	require.InDelta(t, 0.02, ecp.ProjectedRatio, 1e-9)
	vamp := standing(t, s.a, billing.ProgramVisaVAMP, at)
	require.Equal(t, catalog.Decimal("4"), vamp.Count)
	require.Equal(t, catalog.Decimal("400"), vamp.Denominator, "the month's own sales")
}

// recordSales writes n settled card sales of brand on day straight to
// payments, deleted ones when deleted, copying base's customer, invoice and
// PSP: no writer runs, so nothing could keep a count of them.
func recordSales(t *testing.T, a *authorityWorld, base billing.PaymentID, day time.Time, brand string, n int, deleted bool) {
	t.Helper()
	_, err := a.pool.Exec(t.Context(), "INSERT INTO "+pgx.Identifier{a.schema, "payments"}.Sanitize()+
		` (merchant_id, channel, rail, psp_id, transaction_id, amount, currency, occurred_at, customer_id, invoice_id, card_brand, deleted_at)
		SELECT b.merchant_id, b.channel, b.rail, b.psp_id, 'recorded-' || $3::text || '-' || ($5::boolean)::text || '-' || to_char($4::timestamptz, 'YYYYMMDD') || '-' || g,
			b.amount, b.currency, $4::timestamptz, b.customer_id, b.invoice_id, $3::text, CASE WHEN $5::boolean THEN $4::timestamptz END
		FROM `+pgx.Identifier{a.schema, "payments"}.Sanitize()+` b, generate_series(1, $6::int) g
		WHERE b.merchant_id = $1 AND b.id = $2`,
		a.alpha.MerchantID().UUID(), base.UUID(), brand, day, deleted, n)
	require.NoError(t, err)
}

// recordCases writes n cases of kind on network on day straight to
// disputes, on base's PSP. A fraud warning names base's charge; the others
// name none, as an unmatched NMI entry does.
func recordCases(t *testing.T, a *authorityWorld, base billing.PaymentID, day time.Time, network string, kind billing.DisputeKind, n int) {
	t.Helper()
	_, err := a.pool.Exec(t.Context(), "INSERT INTO "+pgx.Identifier{a.schema, "disputes"}.Sanitize()+
		` (merchant_id, psp_id, rail, provider_ref, customer_id, payment_id, kind, network, reason, amount, currency, status, disputed_at, chargeback_at,
			observed_via, actionable, response)
		SELECT b.merchant_id, b.psp_id, b.rail, 'recorded-' || $3::text || '-' || $4::text || '-' || to_char($5::timestamptz, 'YYYYMMDD') || '-' || g,
			CASE WHEN $3::text = 'fraud_warning' THEN b.customer_id END, CASE WHEN $3::text = 'fraud_warning' THEN b.id END, $3::text, $4::text, 'fraud',
			CASE WHEN $3::text = 'fraud_warning' THEN b.amount END, CASE WHEN $3::text = 'fraud_warning' THEN b.currency END,
			CASE WHEN $3::text = 'fraud_warning' THEN 'unreported' ELSE 'open' END, $5::timestamptz, CASE WHEN $3::text = 'chargeback' THEN $5::timestamptz END,
			'notice', CASE WHEN $3::text = 'fraud_warning' THEN false END, CASE WHEN $3::text = 'fraud_warning' THEN 'recorded' END
		FROM `+pgx.Identifier{a.schema, "payments"}.Sanitize()+` b, generate_series(1, $6::int) g
		WHERE b.merchant_id = $1 AND b.id = $2`,
		a.alpha.MerchantID().UUID(), base.UUID(), string(kind), network, day, n)
	require.NoError(t, err)
}

// The dispute monitor and the program ratios read a PSP's payments and cases
// as they are: no table keeps network counts, and records written straight
// to the tables, by no writer that could keep one, are what they count. A
// deleted sale and an inquiry count in no ratio.
func disputeRatiosFromRecords(t *testing.T) {
	s := newSales(t)
	base := s.buy(t, "records-sale")
	var rollup *string
	require.NoError(t, s.a.pool.QueryRow(t.Context(), "SELECT to_regclass($1)::text", s.a.schema+".network_activity_daily").Scan(&rollup))
	require.Nil(t, rollup, "no table keeps network counts")

	now := s.a.clock.Now().UTC()
	month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, -1, 0)
	recordSales(t, s.a, base.ID, month.AddDate(0, -1, 4), "mastercard", 100, false)
	recordSales(t, s.a, base.ID, month.AddDate(0, 0, 2), "visa", 40, false)
	recordSales(t, s.a, base.ID, month.AddDate(0, 0, 2), "visa", 5, true)
	recordCases(t, s.a, base.ID, month.AddDate(0, 0, 5), "visa", billing.DisputeChargeback, 2)
	recordCases(t, s.a, base.ID, month.AddDate(0, 0, 5), "visa", billing.DisputeInquiry, 1)
	recordCases(t, s.a, base.ID, month.AddDate(0, 0, 6), "visa", billing.DisputeFraudWarning, 1)
	recordCases(t, s.a, base.ID, month.AddDate(0, 0, 7), "mastercard", billing.DisputeChargeback, 3)

	at := month.AddDate(0, 0, 10)
	vamp := standing(t, s.a, billing.ProgramVisaVAMP, at)
	require.Equal(t, *base.PSPID, vamp.PSPID)
	require.Equal(t, catalog.Decimal("3"), vamp.Count, "two chargebacks and a fraud warning; an inquiry is none")
	require.Equal(t, catalog.Decimal("40"), vamp.Denominator, "the month's settled Visa sales; a deleted one is none")
	ecp := standing(t, s.a, billing.ProgramMastercardECP, at)
	require.Equal(t, catalog.Decimal("3"), ecp.Count)
	require.Equal(t, catalog.Decimal("100"), ecp.Denominator, "the month before's Mastercard sales")

	window := &billing.MetricsRange{From: month.Format(time.DateOnly), To: month.AddDate(0, 1, -1).Format(time.DateOnly)}
	ratios := only(t, metricTable(t, s.a.alpha, billing.QueryMetricsParams{Measures: []string{"vamp_ratio", "ecm_ratio"}, Range: window}))
	require.InDelta(t, 3.0/40, fraction(t, ratios["vamp_ratio"]), 1e-12, "the measure counts as the monitor does")
	require.InDelta(t, 3.0/100, fraction(t, ratios["ecm_ratio"]), 1e-12)
}

// The VAMP level in force is the evaluated month's: 2.2% in March 2026,
// 1.5% from April.
func disputeProgramDates(t *testing.T) {
	s := newSales(t)
	excessive := func(at time.Time) float64 {
		for _, th := range standing(t, s.a, billing.ProgramVisaVAMP, at).Thresholds {
			if th.Level == billing.DisputeLevelExcessive {
				return th.Ratio
			}
		}
		return 0
	}
	require.InDelta(t, 0.022, excessive(time.Date(2026, time.March, 15, 0, 0, 0, 0, time.UTC)), 1e-9)
	require.InDelta(t, 0.015, excessive(time.Date(2026, time.April, 15, 0, 0, 0, 0, time.UTC)), 1e-9)
}

// A staff refund carries its reason (requested_by_customer unless named); a
// Stripe dashboard refund Stripe's. Refunds count in no dispute ratio.
func disputeRefundReasons(t *testing.T) {
	s := newSales(t)
	named, plain, dashboard := s.buy(t, "reason-named"), s.buy(t, "reason-plain"), s.buy(t, "reason-dashboard")
	refund, err := s.a.alpha.Payments().Refund(t.Context(), named.ID, billing.RefundPaymentParams{Full: true, RefundReason: billing.RefundDuplicate, Reason: "charged twice"}, openrails.WithIdempotencyKey("reason-named"))
	require.NoError(t, err)
	require.Equal(t, billing.RefundDuplicate, *refund.RefundReason)
	refund, err = s.a.alpha.Payments().Refund(t.Context(), plain.ID, billing.RefundPaymentParams{Full: true}, openrails.WithIdempotencyKey("reason-plain"))
	require.NoError(t, err)
	require.Equal(t, billing.RefundRequestedByCustomer, *refund.RefundReason)
	ch := s.charges[dashboard.ID]
	body := stripeNotice(t, "evt_dashboard_refund", "refund.created", stripemock.Object{"id": "re_dashboard", "object": "refund", "amount": int64(1000), "currency": "usd",
		"charge": ch[0], "payment_intent": ch[1], "status": "succeeded", "reason": "fraudulent", "metadata": map[string]string{}})
	status, raw := callback(t, s.a, "acct_e2e", body, stripeSignature(body, "whsec_critical_fixture"))
	require.Equal(t, http.StatusOK, status, raw)
	read, err := s.a.alpha.Payments().Get(t.Context(), dashboard.ID)
	require.NoError(t, err)
	require.Len(t, read.Refunds, 1)
	require.Equal(t, billing.RefundFraudulent, *read.Refunds[0].RefundReason)
	now := s.a.clock.Now()
	require.Equal(t, catalog.Decimal("0"), standing(t, s.a, billing.ProgramStripe, now).Count)
	require.Equal(t, catalog.Decimal("0"), standing(t, s.a, billing.ProgramVisaVAMP, now).Count)
	require.Equal(t, catalog.Decimal("3"), standing(t, s.a, billing.ProgramVisaVAMP, now).Denominator, "three settled sales")
}

// A charged-back card is never charged again: the customer's other engine
// subscription on it keeps its paid period and waits for another card at
// renewal, while a subscription on their other card renews on it.
func disputeBlockedCard(t *testing.T) {
	m := newDisputedMembership(t)
	enableLifecycleMaintenance(t, m.a)
	methods, err := invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), m.a.alpha, "ListPaymentMethods", m.sub.CustomerID, billing.PaymentMethodListParams{})
	require.NoError(t, err)
	require.Len(t, methods.Items, 1)
	cardA := methods.Items[0].ID
	cardB := saveMethod(t, m.a, m.p, m.a.aliceToken, "1111").ID
	subscribe := func(key string, card billing.PaymentMethodID) billing.SubscriptionID {
		product, err := invoke[*billing.Product](t.Context(), m.a.alpha, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: key, Entitlements: []string{key + ":paid"}})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), m.a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: key + "-day", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(5_000_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24)}})
		require.NoError(t, err)
		input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(decUSD(5_000_000)), Payment: &billing.PaymentParams{PaymentMethodID: &card}}
		status, raw := m.a.request(t, http.MethodPost, "/v1/me/checkout-sessions", m.a.aliceToken, input, map[string]string{"Idempotency-Key": key + "-purchase"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		invoice := paidCheckoutInvoice(t, m.a, raw)
		require.NotNil(t, invoice.Lines[0].SubscriptionID)
		id := *invoice.Lines[0].SubscriptionID
		_, err = invoke[*billing.Subscription](t.Context(), m.a.alpha, "SetSubscriptionPaymentMethod", id, billing.SetSubscriptionPaymentMethodParams{PaymentMethodID: &card})
		require.NoError(t, err)
		return id
	}
	onA, onB := subscribe("on-card-a", cardA), subscribe("on-card-b", cardB)
	charges := len(m.p.effects(t))

	fleet := startFleet(t, m.a.world)
	m.notice(t, "evt_blocked_card", "charge.dispute.created", m.dispute("dp_blocked_card", "needs_response", "chargeback", "fraudulent"))
	waitDisputeJobs(t, m.a)
	statuses := map[billing.PaymentMethodID]billing.PaymentMethodStatus{}
	read, err := invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), m.a.alpha, "ListPaymentMethods", m.sub.CustomerID, billing.PaymentMethodListParams{})
	require.NoError(t, err)
	for _, method := range read.Items {
		statuses[method.ID] = method.Status
	}
	require.Contains(t, cardStatuses(t, m.a, m.sub.CustomerID), "disputed")
	require.NotEqual(t, billing.PaymentMethodDisputed, statuses[cardB], "only the charged-back card is blocked")
	current, err := m.a.alpha.Subscriptions().Get(t.Context(), onA)
	require.NoError(t, err)
	require.Equal(t, "active", string(current.Status), "its paid period stands")
	m.a.clock.advanceTo(*current.CurrentPeriodEndsAt)
	runRegistered(t, fleet, "openrails.billing_pass", 2)
	subscriptionSubState(t, m.a, onA, "past_due", "awaiting_method")
	// The renewal's charge runs after the pass, on the provider worker.
	eventually(t, func() bool {
		renewed, err := m.a.alpha.Subscriptions().Get(t.Context(), onB)
		return err == nil && string(renewed.Status) == "active" && renewed.CurrentPeriodEndsAt != nil && renewed.CurrentPeriodEndsAt.After(*current.CurrentPeriodEndsAt)
	}, 20*time.Second, 20*time.Millisecond, "the other card renews")
	require.Len(t, m.p.effects(t), charges+1, "only card B is charged")
}

// A chargeback of a partly spent pack withdraws only what its own grant still
// holds: credit bought with another card keeps its units, and the credit
// already spent is owed by no one, its money the chargeback's contra.
// Replaying it withdraws nothing more.
func disputeOtherCardCredits(t *testing.T) {
	s := newPostingShop(t)
	a, w := s.a, s.a.world
	cardA := saveMethod(t, a, s.p, a.aliceToken, "4242").ID
	cardB := saveMethod(t, a, s.p, a.aliceToken, "1111").ID
	require.NotEqual(t, cardA, cardB)

	buy := func(key string, amount int64, card billing.PaymentMethodID) (billing.PaymentID, billing.CreditGrantID) {
		price := s.pack(t, key, amount, amount, 365)
		input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price}}, ExpectedTotal: ptr(decUSD(amount)),
			Payment: &billing.PaymentParams{PaymentMethodID: &card}}
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": key})
		require.Equal(t, http.StatusCreated, status, string(raw))
		invoice := paidCheckoutInvoice(t, a, raw)
		require.Equal(t, billing.InvoicePaid, invoice.Status)
		require.NotNil(t, invoice.Payment)
		require.Equal(t, &card, invoice.Payment.PaymentMethodID)
		require.NotNil(t, invoice.Payment.PaymentID)
		payment := *invoice.Payment.PaymentID
		return payment, paymentGrant(t, a.alpha, s.customer, payment)
	}

	paymentA, grantA := buy("credits-on-card-a", 10_000_000, cardA)
	s.usage(t, 4_000_000, "use-card-a-credits")
	require.EqualValues(t, 6_000_000, grantUnits(t, w, grantA.UUID()))
	paymentB, grantB := buy("credits-on-card-b", 8_000_000, cardB)
	walletBalance(t, a.alpha, s.customer, 14_000_000, 0, 14_000_000)

	quietFleet(t, w) // the dispute jobs run on it
	dispute, reversal := s.chargeback(t, paymentA, "dp_card_a_credits", 1000)
	waitDisputeJobs(t, a)
	require.EqualValues(t, 6_000_000, creditAdjustmentUnits(t, w, reversal), "the 6 A held, of the 10 its cash bought")
	require.Zero(t, grantUnits(t, w, grantA.UUID()))
	require.EqualValues(t, 8_000_000, grantUnits(t, w, grantB.UUID()), "B's grant keeps its credit")
	require.Empty(t, grantTransactions(t, w, grantB, "refund"))
	walletBalance(t, a.alpha, s.customer, 8_000_000, 0, 8_000_000)

	s.usage(t, 3_000_000, "use-card-b-credits")
	(&mixedSale{a: a, p: s.p}).notice(t, "evt_card_a_credits_replayed", "charge.dispute.created", dispute)
	waitDisputeJobs(t, a)
	applyGrantReversal(t, w, paymentA.UUID(), reversal)
	require.EqualValues(t, 6_000_000, creditAdjustmentUnits(t, w, reversal))
	readA, err := a.alpha.Payments().Get(t.Context(), paymentA)
	require.NoError(t, err)
	require.Len(t, readA.Refunds, 1)
	require.Equal(t, reversal, readA.Refunds[0].ID.UUID())
	require.Equal(t, decUSD(-10_000_000), readA.Refunds[0].Amount)
	readB, err := a.alpha.Payments().Get(t.Context(), paymentB)
	require.NoError(t, err)
	require.Empty(t, readB.Refunds)
	require.EqualValues(t, 5_000_000, grantUnits(t, w, grantB.UUID()))
	after, err := invoke[*billing.CreditBalance](t.Context(), a.alpha, "GetCreditBalance", s.customer, billing.GetCreditBalanceParams{Currency: walletUnit})
	require.NoError(t, err)
	require.Equal(t, decCredits(5_000_000), after.Balance)
	require.Equal(t, decCredits(5_000_000), after.AvailableAmount)
	require.Equal(t, catalog.Decimal("0"), after.PendingAmount)
	require.Zero(t, owedOf(after), "the 4 spent from A are owed by no one")
	require.Equal(t, map[billing.CreditTransactionType]int64{billing.CreditTransactionDeposit: 18_000_000, billing.CreditTransactionSpend: -7_000_000,
		billing.CreditTransactionRefund: -6_000_000}, balanceMoves(t, a.alpha, s.customer, walletUnit))
	require.Equal(t, map[string]int64{"usage_revenue": 7_000_000, "chargebacks": -4_000_000}, revenueIn(t, a.alpha, window(w), "USD"),
		"the 4 spent from A are the chargeback's contra; nothing is breakage")
	require.EqualValues(t, 5_000_000, held(t, a.alpha, "deferred_revenue_credit", "USD", window(w)), "B's 5 left")
	booksAudited(t, w)
}

// A chargeback blocks the card the charge was taken from, never the card the
// subscription moved to since.
func disputeChargedCardOnly(t *testing.T) {
	m := newDisputedMembership(t)
	methods, err := invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), m.a.alpha, "ListPaymentMethods", m.sub.CustomerID, billing.PaymentMethodListParams{})
	require.NoError(t, err)
	require.Len(t, methods.Items, 1)
	cardA := methods.Items[0].ID
	cardB := saveMethod(t, m.a, m.p, m.a.aliceToken, "1111").ID
	_, err = invoke[*billing.Subscription](t.Context(), m.a.alpha, "SetSubscriptionPaymentMethod", m.sub.ID, billing.SetSubscriptionPaymentMethodParams{PaymentMethodID: &cardB})
	require.NoError(t, err)
	startFleet(t, m.a.world)
	m.notice(t, "evt_switched_card", "charge.dispute.created", m.dispute("dp_switched_card", "needs_response", "chargeback", "fraudulent"))
	waitDisputeJobs(t, m.a)
	statuses := map[billing.PaymentMethodID]string{}
	rows, err := m.a.pool.Query(t.Context(), "SELECT id, status FROM "+pgx.Identifier{m.a.schema, "payment_methods"}.Sanitize()+" WHERE merchant_id = $1 AND customer_id = $2",
		m.a.alpha.MerchantID().UUID(), m.sub.CustomerID.UUID())
	require.NoError(t, err)
	for rows.Next() {
		var id uuid.UUID
		var status string
		require.NoError(t, rows.Scan(&id, &status))
		statuses[billing.PaymentMethodID(id)] = status
	}
	require.NoError(t, rows.Err())
	require.Equal(t, "disputed", statuses[cardA], "the charged card is blocked")
	require.Equal(t, "active", statuses[cardB], "the card switched to since is not")
}

// A dispute update or an early fraud warning on a charge OpenRails does not
// know is answered, and kept as an item of the charge's incident until the
// charge is recorded; within its race it asks no person.
func disputeUnknownCharge(t *testing.T) {
	m := newDisputedMembership(t)
	d := m.dispute("dp_unknown_charge", "needs_response", "chargeback", "fraudulent")
	d["charge"], d["payment_intent"] = "ch_unknown", "pi_unknown"
	m.notice(t, "evt_unknown_update", "charge.dispute.updated", d)
	m.notice(t, "evt_unknown_efw", "radar.early_fraud_warning.created", stripemock.Object{"id": "issfr_unknown", "object": "radar.early_fraud_warning",
		"charge": "ch_unknown", "payment_intent": "pi_unknown", "fraud_type": "misc", "actionable": true, "created": m.a.clock.Now().Unix()})
	unknown := incidentsOf(t, m.a.alpha, incidents.OrphanUnplaced, "charge.unknown:", "")
	require.Len(t, unknown, 1, "one incident for the one unknown charge")
	require.Equal(t, "ch_unknown", causeRef(unknown[0].Subject))
	require.False(t, unknown[0].NeedsPerson, "it may yet appear: no person is asked within its race")
	require.ElementsMatch(t, []string{"event:dp_unknown_charge", "event:issfr_unknown"}, incidentItems(t, m.a.alpha, unknown[0].ID), "each kept report is an item of it")
}

// An NMI batch records every entry with its code. A matched entry is its
// charge's, reversed and linked; an unmatched one takes the masked number's
// network, books nothing and still counts in the monitor.
func disputeNMIBatch(t *testing.T) {
	a, _, sub := nmiMembership(t)
	payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
	require.NoError(t, err)
	require.Len(t, payments.Items, 1)
	day := payments.Items[0].CreatedAt.UTC().Format("2006-01-02")
	body, err := json.Marshal(map[string]any{"event_id": "nmi-chargeback-batch", "event_type": "chargeback.batch.complete", "event_body": map[string]any{
		"merchant": map[string]string{"id": "critical-gateway"}, "count": 2,
		"chargebacks": []map[string]any{
			{"id": "cb-matched", "date": day, "cc_number": "xxxxxxxxxxxx4242", "amount": "10.00", "reason_code": "10.4", "reason": "Other Fraud - Card Absent Environment"},
			{"id": "cb-unmatched", "date": day, "cc_number": "5555xxxxxxxx9999", "amount": "25.00", "reason_code": "4837", "reason": "No Cardholder Authorization"},
		}}})
	require.NoError(t, err)
	at := fmt.Sprint(time.Now().Unix())
	h := hmac.New(sha256.New, []byte("critical-nmi-webhook"))
	_, _ = h.Write([]byte(at + "."))
	_, _ = h.Write(body)
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, a.server.URL+"/v1/webhooks/nmi/critical-gateway", bytes.NewReader(body))
	require.NoError(t, err)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Webhook-Signature", "t="+at+",s="+hex.EncodeToString(h.Sum(nil)))
	response, err := a.server.Client().Do(r)
	require.NoError(t, err)
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, response.StatusCode, string(raw))

	recorded, err := invoke[*billing.ListPage[billing.Dispute]](t.Context(), a.alpha, "ListDisputes", billing.DisputeListParams{})
	require.NoError(t, err)
	cases := map[string]billing.Dispute{}
	for _, d := range recorded.Items {
		cases[d.ProviderRef] = d
	}
	require.Len(t, cases, 2, "every entry is a case")
	matched, unmatched := cases["cb-matched"], cases["cb-unmatched"]
	require.Equal(t, billing.DisputeChargeback, matched.Kind)
	require.Equal(t, billing.DisputeUnreported, matched.Status, "NMI reports no outcome")
	require.Equal(t, billing.DisputeFraud, matched.Reason)
	require.Equal(t, "10.4", matched.ReasonCode)
	require.NotNil(t, matched.PaymentID)
	require.Equal(t, payments.Items[0].ID, *matched.PaymentID)
	require.NotNil(t, matched.ReversalPaymentID, "the matched reversal is linked")
	require.Nil(t, unmatched.PaymentID)
	require.Nil(t, unmatched.ReversalPaymentID, "nothing to book")
	require.Equal(t, billing.NetworkMastercard, unmatched.Network)
	require.Equal(t, billing.DisputeFraud, unmatched.Reason)
	subscriptionState(t, a, sub.ID, "ended")
	require.Equal(t, catalog.Decimal("1"), standing(t, a, billing.ProgramMastercardECP, a.clock.Now()).Count, "the unmatched chargeback counts")
}

// Program standings are read from the records, so an archive carries no
// count: a restored book's standings, read from its restored payments and
// cases, are the source's.
func disputeStandingsRestore(t *testing.T) {
	s := newSales(t)
	first, second := s.buy(t, "restore-first"), s.buy(t, "restore-second")
	s.chargeback(t, first.ID, "dp_restore")
	ch := s.charges[second.ID]
	body := stripeNotice(t, "evt_restore_efw", "radar.early_fraud_warning.created", stripemock.Object{"id": "issfr_restore", "object": "radar.early_fraud_warning",
		"charge": ch[0], "payment_intent": ch[1], "fraud_type": "misc", "actionable": false, "created": s.a.clock.Now().Unix()})
	status, raw := callback(t, s.a, "acct_e2e", body, stripeSignature(body, "whsec_critical_fixture"))
	require.Equal(t, http.StatusOK, status, raw)

	at := s.a.clock.Now()
	figures := func(c *openrails.Client) map[billing.DisputeProgram][2]int64 {
		t.Helper()
		page, err := invoke[*billing.ListPage[billing.DisputeStanding]](t.Context(), c, "ListDisputePrograms", billing.DisputeProgramListParams{At: &at})
		require.NoError(t, err)
		out := map[billing.DisputeProgram][2]int64{}
		for _, st := range page.Items {
			scale := 0
			if st.Program == billing.ProgramMastercardEFM {
				scale = 6
			}
			f := out[st.Program]
			out[st.Program] = [2]int64{f[0] + parseDec(t, st.Count, scale), f[1] + parseDec(t, st.Denominator, scale)}
		}
		return out
	}
	source := figures(s.a.alpha)
	require.Equal(t, [2]int64{2, 2}, source[billing.ProgramVisaVAMP], "the chargeback and the fraud warning of two sales")
	archive := archiveBytes(t, s.a.alpha)
	_, target := archiveTarget(t, s.a.world)
	_, err := importArchive(t.Context(), target, bytes.NewReader(archive))
	require.NoError(t, err)
	require.Equal(t, source, figures(target), "the restored records give the source's standings")
}

// waiting is the open incident that a dispute response waits, if any.
func waiting(t *testing.T, a *authorityWorld) *billing.Incident {
	t.Helper()
	for _, f := range incidentsOf(t, a.alpha, incidents.DisputesReview, "responses", "") {
		if f.Subject == "responses" {
			return &f
		}
	}
	return nil
}

// setPosture stores the merchant's writes as fixture setup: it wakes nothing.
func setPosture(t *testing.T, a *authorityWorld, mode string) {
	t.Helper()
	setWritePosture(t, a.world, mode, a.alpha.MerchantID())
}

// changePosture changes the merchant's writes as an operator does: the change
// wakes what waits for it.
func changePosture(t *testing.T, a *authorityWorld, mode ops.ProviderWrites) {
	t.Helper()
	_, err := invoke[*ops.MerchantControls](t.Context(), a.alpha, "UpdateMerchantControls", ops.UpdateMerchantControlsParams{Writes: catalog.Value(mode), Reason: "critical: the operator changes the writes"})
	require.NoError(t, err)
}

// armMerchant arms the merchant's destructive actions as an operator does.
func armMerchant(t *testing.T, a *authorityWorld) {
	t.Helper()
	_, err := invoke[*ops.MerchantControls](t.Context(), a.alpha, "UpdateMerchantControls", ops.UpdateMerchantControlsParams{DestructiveArmed: catalog.Value(true), Reason: "critical: the operator arms destructive actions"})
	require.NoError(t, err)
}

// absorbedRefund is the provider refund a prevented dispute took as its own.
func absorbedRefund(t *testing.T, a *authorityWorld, dispute string) string {
	t.Helper()
	var ref *string
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT absorbed_refund_ref FROM "+pgx.Identifier{a.schema, "disputes"}.Sanitize()+
		" WHERE merchant_id = $1 AND provider_ref = $2", a.alpha.MerchantID().UUID(), dispute).Scan(&ref))
	if ref == nil {
		return ""
	}
	return *ref
}

func disputeNMIAttach(t *testing.T) {
	a, p, sub := nmiEngineMembership(t, behindWall(time.Second, "the host CLI stamps the attach's revocation with its own wall clock"))
	paid, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
	require.NoError(t, err)
	require.Len(t, paid.Items, 1)
	payment := paid.Items[0]
	input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: *sub.PriceID}}, ExpectedTotal: ptr(decUSD(10_000_000)), Reusable: ptr(true),
		Payment: &billing.PaymentParams{Token: p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), BillingDetails: billedTo("US", "10001")}}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.bobToken, input, map[string]string{"Idempotency-Key": "bob-membership"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoice(t, a, raw)
	require.Equal(t, billing.InvoicePaid, invoice.Status)
	otherPayment := *invoice.Payment.PaymentID
	otherSubscription := *invoice.Lines[0].SubscriptionID
	startFleet(t, a.world)
	entry := map[string]any{"event_type": "chargeback.batch.complete", "event_body": map[string]any{
		"merchant": map[string]string{"id": "critical-gateway"}, "count": 1,
		"chargebacks": []map[string]string{{"id": "cb-ambiguous", "date": payment.CreatedAt.UTC().Format(time.DateOnly), "cc_number": "************4242", "amount": "10.00", "reason_code": "10.4", "reason": "Fraud"}}}}
	entry["event_id"] = "ambiguous-first"
	status, body := nmiSignedDelivery(t, a, entry, "ambiguous-first")
	require.Equal(t, http.StatusOK, status, body)
	waitDisputeJobs(t, a)
	cases, err := invoke[*billing.ListPage[billing.Dispute]](t.Context(), a.alpha, "ListDisputes", billing.DisputeListParams{})
	require.NoError(t, err)
	require.Len(t, cases.Items, 1)
	dispute := cases.Items[0]
	require.Nil(t, dispute.PaymentID)
	require.Nil(t, dispute.ReversalPaymentID)
	findings, err := invoke[*billing.ListPage[billing.Incident]](t.Context(), a.alpha, "ListIncidents", billing.IncidentListParams{Type: incidents.LedgerUnbooked})
	require.NoError(t, err)
	require.Len(t, findings.Items, 1)
	unbooked := findings.Items[0]
	require.Equal(t, "high", unbooked.Severity)
	require.Equal(t, "nmi:chargeback_unmatched:chargeback:cb-ambiguous:"+payment.PSPID.UUID().String(), unbooked.ItemKey)
	require.Contains(t, *unbooked.Action, "openrails disputes attach")
	require.Contains(t, *unbooked.Action, dispute.ID.String())
	require.Contains(t, *unbooked.Action, "ambiguous")
	require.Contains(t, *unbooked.Action, "No payment or subscription was identified.")
	entry["event_id"] = "ambiguous-redelivered"
	status, body = nmiSignedDelivery(t, a, entry, "ambiguous-redelivered")
	require.Equal(t, http.StatusOK, status, body)
	findings, err = invoke[*billing.ListPage[billing.Incident]](t.Context(), a.alpha, "ListIncidents", billing.IncidentListParams{Type: incidents.LedgerUnbooked})
	require.NoError(t, err)
	require.Len(t, findings.Items, 1)
	require.Equal(t, unbooked.ID, findings.Items[0].ID, "redelivery sees the same incident")
	require.EqualValues(t, 1, findings.Items[0].OpenItems, "and the same item")
	access := func(customer billing.CustomerID, want bool) {
		t.Helper()
		read, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{"nmi:engine"}})
		require.NoError(t, err)
		require.Equal(t, want, read.Entitlements["nmi:engine"])
	}
	untouched := func(id billing.PaymentID, subscription billing.SubscriptionID, customer billing.CustomerID) {
		t.Helper()
		read, err := a.alpha.Payments().Get(t.Context(), id)
		require.NoError(t, err)
		require.Empty(t, read.Refunds)
		require.Equal(t, catalog.Decimal("0"), read.AmountRefunded)
		subscriptionState(t, a, subscription, "active")
		access(customer, true)
	}
	untouched(payment.ID, sub.ID, sub.CustomerID)
	otherCustomer := billing.CustomerID(uuid.MustParse(a.bob.ID))
	untouched(otherPayment, otherSubscription, otherCustomer)

	args := []string{"disputes", "attach", "--merchant", "id:" + a.alpha.MerchantID().String(),
		"--dispute", dispute.ID.String(), "--actor", "operator", "--reason", "Identified the charge in NMI"}
	output, err := hostCLIResult(t, a.world, append(args, "--transaction-id", dispute.ProviderRef)...)
	require.Error(t, err)
	require.Contains(t, output, "no NMI sale on the dispute's PSP matches the original transaction ID")
	output, err = hostCLIResult(t, a.world, append(args, "--transaction-id", payment.TransactionID, "--payment", payment.ID.String())...)
	require.Error(t, err)
	require.Contains(t, output, "specify exactly one of --payment or --transaction-id")
	output = hostCLI(t, a.world, append(args, "--transaction-id", payment.TransactionID)...)
	require.Contains(t, output, `"payment": "`+payment.ID.String()+`"`)

	a.clock.Advance(time.Since(a.clock.Now()))
	waitDisputeJobs(t, a)
	linked, err := invoke[*billing.Dispute](t.Context(), a.alpha, "GetDispute", dispute.ID)
	require.NoError(t, err)
	require.Equal(t, billing.NetworkVisa, linked.Network)
	require.Equal(t, payment.ID, *linked.PaymentID)
	require.Equal(t, sub.CustomerID, *linked.CustomerID)
	require.EqualValues(t, payment.Amount, *linked.Amount)
	require.Equal(t, payment.Currency, *linked.Currency)
	require.NotNil(t, linked.ReversalPaymentID)
	read, err := a.alpha.Payments().Get(t.Context(), payment.ID)
	require.NoError(t, err)
	require.Equal(t, payment.Amount, read.AmountRefunded)
	require.Len(t, read.Refunds, 1)
	require.Equal(t, billing.PaymentChargeback, read.Refunds[0].Kind)
	require.Equal(t, *linked.ReversalPaymentID, read.Refunds[0].ID)
	canceled := subscriptionState(t, a, sub.ID, "ended")
	require.Equal(t, billing.EndReasonChargeback, *canceled.EndReason)
	access(sub.CustomerID, false)
	require.Contains(t, cardStatuses(t, a, sub.CustomerID), "disputed")
	untouched(otherPayment, otherSubscription, otherCustomer)
	require.NotContains(t, cardStatuses(t, a, otherCustomer), "disputed")
	findings, err = invoke[*billing.ListPage[billing.Incident]](t.Context(), a.alpha, "ListIncidents", billing.IncidentListParams{Type: incidents.LedgerUnbooked, Status: billing.IncidentResolved})
	require.NoError(t, err)
	require.Len(t, findings.Items, 1)
	require.Equal(t, unbooked.ID, findings.Items[0].ID)
	require.Equal(t, "operator", *findings.Items[0].ResolvedBy)
	require.Equal(t, "Identified the charge in NMI", *findings.Items[0].Reason)
	output, err = hostCLIResult(t, a.world, append(args, "--payment", otherPayment.String())...)
	require.Error(t, err)
	require.Contains(t, output, "dispute is already attached")
	output = hostCLI(t, a.world, append(args, "--payment", payment.ID.String())...)
	require.Contains(t, output, `"reversal": "`+linked.ReversalPaymentID.String()+`"`)
	after, err := a.alpha.Payments().Get(t.Context(), payment.ID)
	require.NoError(t, err)
	same(t, read, after)
	again, err := invoke[*billing.Dispute](t.Context(), a.alpha, "GetDispute", dispute.ID)
	require.NoError(t, err)
	same(t, linked, again)
	untouched(otherPayment, otherSubscription, otherCustomer)
	entry["event_id"] = "ambiguous-after-attach"
	status, body = nmiSignedDelivery(t, a, entry, "ambiguous-after-attach")
	require.Equal(t, http.StatusOK, status, body)
	waitDisputeJobs(t, a)
	after, err = a.alpha.Payments().Get(t.Context(), payment.ID)
	require.NoError(t, err)
	same(t, read, after)
	findings, err = invoke[*billing.ListPage[billing.Incident]](t.Context(), a.alpha, "ListIncidents", billing.IncidentListParams{Type: incidents.LedgerUnbooked})
	require.NoError(t, err)
	require.Empty(t, findings.Items)
	findings, err = invoke[*billing.ListPage[billing.Incident]](t.Context(), a.alpha, "ListIncidents", billing.IncidentListParams{Type: incidents.LedgerUnbooked, Status: billing.IncidentResolved})
	require.NoError(t, err)
	require.Len(t, findings.Items, 1)
	require.Equal(t, unbooked.ID, findings.Items[0].ID)
	require.Equal(t, billing.IncidentResolved, findings.Items[0].Status)
	untouched(otherPayment, otherSubscription, otherCustomer)

	status, body = nmiSignedDelivery(t, a, map[string]any{"event_id": "partial-chargeback", "event_type": "chargeback.batch.complete", "event_body": map[string]any{
		"merchant": map[string]string{"id": "critical-gateway"}, "count": 1,
		"chargebacks": []map[string]string{{"id": "cb-partial", "date": payment.CreatedAt.UTC().Format(time.DateOnly), "cc_number": "************4242", "amount": "4.00", "reason_code": "10.4", "reason": "Fraud"}}}}, "partial-chargeback")
	require.Equal(t, http.StatusOK, status, body)
	waitDisputeJobs(t, a)
	cases, err = invoke[*billing.ListPage[billing.Dispute]](t.Context(), a.alpha, "ListDisputes", billing.DisputeListParams{})
	require.NoError(t, err)
	require.Len(t, cases.Items, 2)
	index := slices.IndexFunc(cases.Items, func(c billing.Dispute) bool { return c.ProviderRef == "cb-partial" })
	require.NotEqual(t, -1, index)
	partial := cases.Items[index]
	require.Nil(t, partial.PaymentID)
	untouched(otherPayment, otherSubscription, otherCustomer)
	partialArgs := []string{"disputes", "attach", "--merchant", "id:" + a.alpha.MerchantID().String(), "--dispute", partial.ID.String(),
		"--actor", "operator", "--reason", "Identified the charge in NMI", "--payment", otherPayment.String()}
	output = hostCLI(t, a.world, partialArgs...)
	require.Contains(t, output, `"payment": "`+otherPayment.String()+`"`)
	a.clock.Advance(time.Since(a.clock.Now()))
	waitDisputeJobs(t, a)
	booked, err := invoke[*billing.Dispute](t.Context(), a.alpha, "GetDispute", partial.ID)
	require.NoError(t, err)
	require.Equal(t, otherPayment, *booked.PaymentID)
	require.Equal(t, decUSD(4_000_000), *booked.Amount)
	require.NotNil(t, booked.ReversalPaymentID)
	read, err = a.alpha.Payments().Get(t.Context(), otherPayment)
	require.NoError(t, err)
	require.Equal(t, decUSD(4_000_000), read.AmountRefunded)
	require.Len(t, read.Refunds, 1)
	require.Equal(t, billing.PaymentChargeback, read.Refunds[0].Kind)
	require.Equal(t, *booked.ReversalPaymentID, read.Refunds[0].ID)
	canceled = subscriptionState(t, a, otherSubscription, "ended")
	require.Equal(t, billing.EndReasonChargeback, *canceled.EndReason)
	access(otherCustomer, false)
	require.Contains(t, cardStatuses(t, a, otherCustomer), "disputed")
	findings, err = invoke[*billing.ListPage[billing.Incident]](t.Context(), a.alpha, "ListIncidents", billing.IncidentListParams{Type: incidents.LedgerUnbooked})
	require.NoError(t, err)
	require.Empty(t, findings.Items)
}

// A settled remainder identifies the charge. An operator can identify a
// larger debit up to the original amount. Both end access and block the card.
func disputeNMIRemainder(t *testing.T) {
	for _, tc := range []struct {
		amount       string
		debit        int64
		match, valid bool
	}{
		{"7.00", 7_000_000, true, true},
		{"8.00", 8_000_000, false, true},
		{"10.00", 10_000_000, false, true},
		{"10.01", 0, false, false},
	} {
		t.Run(tc.amount, func(t *testing.T) {
			a, _, sub := nmiEngineMembership(t, behindWall(time.Second, "the host CLI stamps the attach's revocation with its own wall clock"))
			paid, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
			require.NoError(t, err)
			require.Len(t, paid.Items, 1)
			payment := paid.Items[0]
			armDestructive(t, a, true)
			refund, err := a.alpha.Payments().Refund(t.Context(), payment.ID, billing.RefundPaymentParams{Amount: decUSD(3_000_000), Reason: "Part of the order"}, openrails.WithIdempotencyKey("part"))
			require.NoError(t, err)
			require.Equal(t, billing.PaymentSucceeded, refund.Status)
			startFleet(t, a.world)
			date := payment.CreatedAt
			if tc.amount == "10.00" {
				date = date.AddDate(0, 0, -30)
			}
			d := reportNMIChargeback(t, a, "remainder", tc.amount, "", date, "4242")
			waitDisputeJobs(t, a)
			if !tc.match {
				require.Nil(t, d.PaymentID)
				require.True(t, entitledTo(t, a.alpha, sub.CustomerID, "nmi:engine"))
				require.NotContains(t, cardStatuses(t, a, sub.CustomerID), "disputed")
				output, err := hostCLIResult(t, a.world, "disputes", "attach", "--merchant", "id:"+a.alpha.MerchantID().String(), "--dispute", d.ID.String(),
					"--actor", "operator", "--reason", "Identified the charge in NMI", "--payment", payment.ID.String())
				if !tc.valid {
					require.Error(t, err)
					require.Contains(t, output, "chargeback of 10.01 exceeds original charge")
					read, err := a.alpha.Payments().Get(t.Context(), payment.ID)
					require.NoError(t, err)
					require.Len(t, read.Refunds, 1)
					require.Len(t, incidentsOf(t, a.alpha, incidents.LedgerUnbooked, "", ""), 1)
					return
				}
				require.NoError(t, err, output)
				require.Contains(t, output, `"payment": "`+payment.ID.String()+`"`)
				a.clock.Advance(time.Since(a.clock.Now()))
				waitDisputeJobs(t, a)
			}
			attached, err := invoke[*billing.Dispute](t.Context(), a.alpha, "GetDispute", d.ID)
			require.NoError(t, err)
			require.Equal(t, &payment.ID, attached.PaymentID)
			require.NotNil(t, attached.ReversalPaymentID)
			read, err := a.alpha.Payments().Get(t.Context(), payment.ID)
			require.NoError(t, err)
			require.Equal(t, decUSD(3_000_000+tc.debit), read.AmountRefunded)
			require.Len(t, read.Refunds, 2)
			debit, err := a.alpha.Payments().Get(t.Context(), *attached.ReversalPaymentID)
			require.NoError(t, err)
			require.Equal(t, billing.PaymentChargeback, debit.Kind)
			require.Equal(t, decUSD(-tc.debit), debit.Amount)
			canceled := subscriptionState(t, a, sub.ID, "ended")
			require.Equal(t, billing.EndReasonChargeback, *canceled.EndReason)
			require.False(t, entitledTo(t, a.alpha, sub.CustomerID, "nmi:engine"))
			require.Contains(t, cardStatuses(t, a, sub.CustomerID), "disputed")
			require.Empty(t, incidentsOf(t, a.alpha, incidents.LedgerUnbooked, "", ""))
		})
	}
}

// Attaching a partial NMI chargeback counts only kept reversals and releases
// held refunds to make room; the released refund is never sent to NMI.
func disputeNMIHeldRefund(t *testing.T) {
	a, p, sub := nmiEngineMembership(t, behindWall(time.Second, "the host CLI stamps the attach's revocation with its own wall clock"))
	paid, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
	require.NoError(t, err)
	require.Len(t, paid.Items, 1)
	payment := paid.Items[0]
	armDestructive(t, a, true)
	setWritePosture(t, a.world, "readonly", a.alpha.MerchantID())
	refund, err := a.alpha.Payments().Refund(t.Context(), payment.ID, billing.RefundPaymentParams{Amount: decUSD(3_000_000), Reason: "Customer asked"}, openrails.WithIdempotencyKey("held"))
	require.NoError(t, err)
	require.Equal(t, billing.PaymentPending, refund.Status)
	startFleet(t, a.world)
	chargeback := func(id, amount string, date time.Time) billing.Dispute {
		t.Helper()
		status, body := nmiSignedDelivery(t, a, map[string]any{"event_id": id, "event_type": "chargeback.batch.complete", "event_body": map[string]any{
			"merchant": map[string]string{"id": "critical-gateway"}, "count": 1,
			"chargebacks": []map[string]string{{"id": id, "date": date.UTC().Format(time.DateOnly), "cc_number": "************4242", "amount": amount, "reason_code": "10.4", "reason": "Fraud"}}}}, id)
		require.Equal(t, http.StatusOK, status, body)
		waitDisputeJobs(t, a)
		cases, err := invoke[*billing.ListPage[billing.Dispute]](t.Context(), a.alpha, "ListDisputes", billing.DisputeListParams{})
		require.NoError(t, err)
		index := slices.IndexFunc(cases.Items, func(c billing.Dispute) bool { return c.ProviderRef == id })
		require.NotEqual(t, -1, index)
		return cases.Items[index]
	}

	cb := chargeback("cb-held", "8.00", payment.CreatedAt)
	require.Nil(t, cb.PaymentID)
	hostCLI(t, a.world, "disputes", "attach", "--merchant", "id:"+a.alpha.MerchantID().String(), "--dispute", cb.ID.String(),
		"--actor", "operator", "--reason", "Identified the charge in NMI", "--payment", payment.ID.String())
	a.clock.Advance(time.Since(a.clock.Now()))

	attached, err := invoke[*billing.Dispute](t.Context(), a.alpha, "GetDispute", cb.ID)
	require.NoError(t, err)
	require.NotNil(t, attached.PaymentID)
	require.Equal(t, payment.ID, *attached.PaymentID)
	require.Equal(t, decUSD(8_000_000), *attached.Amount)
	require.NotNil(t, attached.ReversalPaymentID)
	released, err := a.alpha.Payments().Get(t.Context(), refund.ID)
	require.NoError(t, err)
	require.Equal(t, billing.PaymentFailed, released.Status)
	read, err := a.alpha.Payments().Get(t.Context(), payment.ID)
	require.NoError(t, err)
	require.Equal(t, decUSD(8_000_000), read.AmountRefunded)
	require.False(t, entitledTo(t, a.alpha, sub.CustomerID, "nmi:engine"))

	changePosture(t, a, ops.ProviderWritesFull)
	eventually(t, func() bool { return slices.Contains(cardStatuses(t, a, sub.CustomerID), "disputed") }, 20*time.Second, 50*time.Millisecond, "restoring writes runs the held card block")
	var refunded int64
	for _, entry := range p.core.Ledger("") {
		refunded += entry.RefundedCents
	}
	require.Zero(t, refunded)
}

func disputeNMIClosest(t *testing.T) {
	a, p, sub := nmiEngineMembership(t)
	paid, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
	require.NoError(t, err)
	require.Len(t, paid.Items, 1)
	payment := paid.Items[0]
	a.clock.Advance(2 * 24 * time.Hour)
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "nmi-other-purchase", DisplayName: "NMI other purchase"})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "nmi-other-purchase", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000)}})
	require.NoError(t, err)
	input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(decUSD(10_000_000)), Reusable: ptr(true),
		Payment: &billing.PaymentParams{Token: p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), BillingDetails: billedTo("US", "10001")}}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "alice-other-purchase"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoice(t, a, raw)
	require.Equal(t, billing.InvoicePaid, invoice.Status)
	require.NotNil(t, invoice.Payment.PaymentID)
	otherPayment := *invoice.Payment.PaymentID
	require.NotEqual(t, payment.ID, otherPayment)
	startFleet(t, a.world)
	status, body := nmiSignedDelivery(t, a, map[string]any{"event_id": "closest-chargeback", "event_type": "chargeback.batch.complete", "event_body": map[string]any{
		"merchant": map[string]string{"id": "critical-gateway"}, "count": 1,
		"chargebacks": []map[string]string{{"id": "cb-closest", "date": payment.CreatedAt.UTC().Format(time.DateOnly), "cc_number": "************4242", "amount": "10.00", "reason_code": "10.4", "reason": "Fraud"}}}}, "closest-chargeback")
	require.Equal(t, http.StatusOK, status, body)
	waitDisputeJobs(t, a)
	cases, err := invoke[*billing.ListPage[billing.Dispute]](t.Context(), a.alpha, "ListDisputes", billing.DisputeListParams{})
	require.NoError(t, err)
	require.Len(t, cases.Items, 1)
	dispute := cases.Items[0]
	require.NotNil(t, dispute.PaymentID)
	require.Equal(t, payment.ID, *dispute.PaymentID)
	require.NotNil(t, dispute.ReversalPaymentID)
	read, err := a.alpha.Payments().Get(t.Context(), payment.ID)
	require.NoError(t, err)
	require.Equal(t, decUSD(10_000_000), read.AmountRefunded)
	require.Len(t, read.Refunds, 1)
	require.Equal(t, billing.PaymentChargeback, read.Refunds[0].Kind)
	require.Equal(t, *dispute.ReversalPaymentID, read.Refunds[0].ID)
	canceled := subscriptionState(t, a, sub.ID, "ended")
	require.Equal(t, billing.EndReasonChargeback, *canceled.EndReason)
	require.False(t, entitledTo(t, a.alpha, sub.CustomerID, "nmi:engine"))
	require.Contains(t, cardStatuses(t, a, sub.CustomerID), "disputed")
	other, err := a.alpha.Payments().Get(t.Context(), otherPayment)
	require.NoError(t, err)
	require.Equal(t, catalog.Decimal("0"), other.AmountRefunded)
	require.Empty(t, other.Refunds)
	findings, err := invoke[*billing.ListPage[billing.Incident]](t.Context(), a.alpha, "ListIncidents", billing.IncidentListParams{Type: incidents.LedgerUnbooked})
	require.NoError(t, err)
	require.Empty(t, findings.Items)
}

func disputeNMISameDay(t *testing.T) {
	for _, name := range []string{"afternoon", "refunded-duplicate", "two-kept"} {
		t.Run(name, func(t *testing.T) {
			a, p := newNMIWorld(t)
			if name == "afternoon" {
				a.clock.Advance(15 * time.Hour)
			}
			var payments [2]billing.PaymentID
			for i, key := range []string{"purchase-a", "purchase-b"} {
				if i == 1 {
					if name == "afternoon" {
						a.clock.Advance(24 * time.Hour)
					} else {
						a.clock.Advance(time.Hour)
					}
				}
				// One product each: a customer owns a one-off product once.
				product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "nmi-same-day-" + key, DisplayName: "NMI same day " + key})
				require.NoError(t, err)
				price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "nmi-same-day-" + key, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(7_000_000)}})
				require.NoError(t, err)
				input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(decUSD(7_000_000)), Reusable: ptr(true),
					Payment: &billing.PaymentParams{Token: p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), BillingDetails: billedTo("US", "10001")}}
				status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": key})
				require.Equal(t, http.StatusCreated, status, string(raw))
				invoice := paidCheckoutInvoice(t, a, raw)
				require.Equal(t, billing.InvoicePaid, invoice.Status)
				require.NotNil(t, invoice.Payment.PaymentID)
				payments[i] = *invoice.Payment.PaymentID
			}
			require.NotEqual(t, payments[0], payments[1])
			var refundID billing.PaymentID
			if name == "refunded-duplicate" {
				armDestructive(t, a, true)
				refund, err := a.alpha.Payments().Refund(t.Context(), payments[0], billing.RefundPaymentParams{Full: true, Reason: "Customer requested a refund"}, openrails.WithIdempotencyKey("staff-refund-a"))
				require.NoError(t, err)
				require.Equal(t, billing.PaymentSucceeded, refund.Status)
				refundID = refund.ID
			}
			paymentB, err := a.alpha.Payments().Get(t.Context(), payments[1])
			require.NoError(t, err)
			startFleet(t, a.world)
			status, body := nmiSignedDelivery(t, a, map[string]any{"event_id": "same-day-chargeback", "event_type": "chargeback.batch.complete", "event_body": map[string]any{
				"merchant": map[string]string{"id": "critical-gateway"}, "count": 1,
				"chargebacks": []map[string]string{{"id": "cb-same-day", "date": paymentB.CreatedAt.UTC().Format(time.DateOnly), "cc_number": "************4242", "amount": "7.00", "reason_code": "10.4", "reason": "Fraud"}}}}, "same-day-chargeback")
			require.Equal(t, http.StatusOK, status, body)
			waitDisputeJobs(t, a)
			cases, err := invoke[*billing.ListPage[billing.Dispute]](t.Context(), a.alpha, "ListDisputes", billing.DisputeListParams{})
			require.NoError(t, err)
			require.Len(t, cases.Items, 1)
			dispute := cases.Items[0]
			paymentA, err := a.alpha.Payments().Get(t.Context(), payments[0])
			require.NoError(t, err)
			paymentB, err = a.alpha.Payments().Get(t.Context(), payments[1])
			require.NoError(t, err)
			if name == "refunded-duplicate" {
				require.Equal(t, decUSD(7_000_000), paymentA.AmountRefunded)
				require.Len(t, paymentA.Refunds, 1)
				require.Equal(t, refundID, paymentA.Refunds[0].ID)
				require.Equal(t, billing.PaymentRefund, paymentA.Refunds[0].Kind)
				require.Equal(t, billing.PaymentSucceeded, paymentA.Refunds[0].Status)
			} else {
				require.Equal(t, catalog.Decimal("0"), paymentA.AmountRefunded)
				require.Empty(t, paymentA.Refunds)
			}
			findings, err := invoke[*billing.ListPage[billing.Incident]](t.Context(), a.alpha, "ListIncidents", billing.IncidentListParams{Type: incidents.LedgerUnbooked})
			require.NoError(t, err)
			// Two charges inside the day are ambiguous, even when one was
			// refunded: a refunded charge is disputed too.
			if name != "afternoon" {
				require.Nil(t, dispute.PaymentID)
				require.Nil(t, dispute.ReversalPaymentID)
				require.Equal(t, catalog.Decimal("0"), paymentB.AmountRefunded)
				require.Empty(t, paymentB.Refunds)
				require.Len(t, findings.Items, 1)
				require.Contains(t, *findings.Items[0].Action, "ambiguous")
				require.Contains(t, *findings.Items[0].Action, "openrails disputes attach")
			} else {
				require.NotNil(t, dispute.PaymentID)
				require.Equal(t, payments[1], *dispute.PaymentID)
				require.NotNil(t, dispute.ReversalPaymentID)
				require.Equal(t, decUSD(7_000_000), paymentB.AmountRefunded)
				require.Len(t, paymentB.Refunds, 1)
				require.Equal(t, billing.PaymentChargeback, paymentB.Refunds[0].Kind)
				require.Equal(t, *dispute.ReversalPaymentID, paymentB.Refunds[0].ID)
				require.Empty(t, findings.Items)
			}
		})
	}
}

// disputeNMINotByNearness: a chargeback dated outside every one of a
// customer's identical charges is matched only when they are all one
// subscription's charges; nearness alone matches nothing.
func disputeNMINotByNearness(t *testing.T) {
	t.Run("one-offs-around-its-day", func(t *testing.T) {
		a, p := newNMIWorld(t)
		var payments [2]billing.Payment
		for i, key := range []string{"near-a", "near-b"} {
			if i == 1 {
				a.clock.Advance(4 * 24 * time.Hour)
			}
			product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "nmi-" + key, DisplayName: "NMI " + key})
			require.NoError(t, err)
			price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "nmi-" + key, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(9_990_000)}})
			require.NoError(t, err)
			input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(decUSD(9_990_000)), Reusable: ptr(true),
				Payment: &billing.PaymentParams{Token: p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), BillingDetails: billedTo("US", "10001")}}
			status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": key})
			require.Equal(t, http.StatusCreated, status, string(raw))
			invoice := paidCheckoutInvoice(t, a, raw)
			require.Equal(t, billing.InvoicePaid, invoice.Status)
			require.NotNil(t, invoice.Payment.PaymentID)
			payment, err := a.alpha.Payments().Get(t.Context(), *invoice.Payment.PaymentID)
			require.NoError(t, err)
			payments[i] = *payment
		}
		startFleet(t, a.world)
		// Three days after A, the day before B's: B is nearer, which proves nothing.
		day := payments[0].CreatedAt.UTC().AddDate(0, 0, 3).Format(time.DateOnly)
		status, body := nmiSignedDelivery(t, a, map[string]any{"event_id": "near-chargeback", "event_type": "chargeback.batch.complete", "event_body": map[string]any{
			"merchant": map[string]string{"id": "critical-gateway"}, "count": 1,
			"chargebacks": []map[string]string{{"id": "cb-near", "date": day, "cc_number": "************4242", "amount": "9.99", "reason_code": "10.4", "reason": "Fraud"}}}}, "near-chargeback")
		require.Equal(t, http.StatusOK, status, body)
		waitDisputeJobs(t, a)
		cases, err := invoke[*billing.ListPage[billing.Dispute]](t.Context(), a.alpha, "ListDisputes", billing.DisputeListParams{})
		require.NoError(t, err)
		require.Len(t, cases.Items, 1)
		require.Nil(t, cases.Items[0].PaymentID, "no charge is guessed")
		require.Nil(t, cases.Items[0].ReversalPaymentID)
		for _, payment := range payments {
			read, err := a.alpha.Payments().Get(t.Context(), payment.ID)
			require.NoError(t, err)
			require.Equal(t, catalog.Decimal("0"), read.AmountRefunded)
			require.Empty(t, read.Refunds)
		}
		require.NotContains(t, cardStatuses(t, a, payments[0].CustomerID), "disputed")
		findings, err := invoke[*billing.ListPage[billing.Incident]](t.Context(), a.alpha, "ListIncidents", billing.IncidentListParams{Type: incidents.LedgerUnbooked})
		require.NoError(t, err)
		require.Len(t, findings.Items, 1)
		require.Contains(t, *findings.Items[0].Action, "openrails disputes attach")
	})
	t.Run("one-membership-around-its-day", func(t *testing.T) {
		a, _, sub := nmiEngineMembership(t)
		due := *sub.CurrentPeriodEndsAt
		a.clock.advanceTo(due)
		runRegistered(t, startFleet(t, a.world), "openrails.billing_pass", 1)
		eventually(t, func() bool {
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && current.CurrentPeriodStartsAt.Equal(due)
		}, 20*time.Second, 20*time.Millisecond)
		charges, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID, Kind: billing.PaymentCharge})
		require.NoError(t, err)
		require.Len(t, charges.Items, 2)
		// Both candidates identify the membership to end. Neither identifies
		// which weekly charge the issuer debited.
		first := charges.Items[1]
		day := first.CreatedAt.UTC().AddDate(0, 0, 3).Format(time.DateOnly)
		status, body := nmiSignedDelivery(t, a, map[string]any{"event_id": "membership-chargeback", "event_type": "chargeback.batch.complete", "event_body": map[string]any{
			"merchant": map[string]string{"id": "critical-gateway"}, "count": 1,
			"chargebacks": []map[string]string{{"id": "cb-membership", "date": day, "cc_number": "************4242", "amount": "10.00", "reason_code": "10.4", "reason": "Fraud"}}}}, "membership-chargeback")
		require.Equal(t, http.StatusOK, status, body)
		waitDisputeJobs(t, a)
		cases, err := invoke[*billing.ListPage[billing.Dispute]](t.Context(), a.alpha, "ListDisputes", billing.DisputeListParams{})
		require.NoError(t, err)
		require.Len(t, cases.Items, 1)
		require.Nil(t, cases.Items[0].PaymentID)
		require.Nil(t, cases.Items[0].ReversalPaymentID)
		for _, charge := range charges.Items {
			read, err := a.alpha.Payments().Get(t.Context(), charge.ID)
			require.NoError(t, err)
			require.Empty(t, read.Refunds, "neither renewal was identified for booking")
		}
		findings := incidentsOf(t, a.alpha, incidents.LedgerUnbooked, "", billing.IncidentOpen)
		require.Len(t, findings, 1)
		require.Contains(t, *findings[0].Action, "openrails disputes attach")
		canceled := subscriptionState(t, a, sub.ID, "ended")
		require.Equal(t, billing.EndReasonChargeback, *canceled.EndReason)
	})
}

// nmiTwoCharges is a membership's NMI charge and, two days later, the same
// customer's one-off charge of the same amount on the same card.
func nmiTwoCharges(t *testing.T, configure ...func(*world)) (*authorityWorld, billing.Payment, billing.PaymentID) {
	t.Helper()
	a, p, sub := nmiEngineMembership(t, configure...)
	paid, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
	require.NoError(t, err)
	require.Len(t, paid.Items, 1)
	a.clock.Advance(2 * 24 * time.Hour)
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "nmi-reprocessed-purchase", DisplayName: "NMI reprocessed purchase"})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "nmi-reprocessed-purchase", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000)}})
	require.NoError(t, err)
	input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(decUSD(10_000_000)), Reusable: ptr(true),
		Payment: &billing.PaymentParams{Token: p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), BillingDetails: billedTo("US", "10001")}}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "alice-reprocessed-purchase"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoice(t, a, raw)
	require.Equal(t, billing.InvoicePaid, invoice.Status)
	require.NotNil(t, invoice.Payment.PaymentID)
	return a, paid.Items[0], *invoice.Payment.PaymentID
}

// nmiReprocessedBatch is a batch whose first entry has no id and matches
// payment; its second, cb-fault, matches no charge.
func nmiReprocessedBatch(payment billing.Payment) map[string]any {
	return map[string]any{"event_id": "reprocessed-chargeback", "event_type": "chargeback.batch.complete", "event_body": map[string]any{
		"merchant": map[string]string{"id": "critical-gateway"}, "count": 2,
		"chargebacks": []map[string]string{
			{"date": payment.CreatedAt.UTC().Format(time.DateOnly), "customer_name": "Alice", "cc_number": "************4242", "amount": "10.00", "reason_code": "10.4", "reason": "Fraud"},
			{"id": "cb-fault", "date": payment.CreatedAt.UTC().Format(time.DateOnly), "cc_number": "************9999", "amount": "25.00", "reason_code": "10.4", "reason": "Fraud"},
		}}}
}

// nmiEntryCases is every case but cb-fault's.
func nmiEntryCases(t *testing.T, a *authorityWorld) []billing.Dispute {
	t.Helper()
	cases, err := invoke[*billing.ListPage[billing.Dispute]](t.Context(), a.alpha, "ListDisputes", billing.DisputeListParams{})
	require.NoError(t, err)
	var out []billing.Dispute
	for _, c := range cases.Items {
		if c.ProviderRef != "cb-fault" {
			out = append(out, c)
		}
	}
	return out
}

// requireBookedOnce checks the entry is one case, charged back once against
// payment, and the customer's other charge is untouched.
func requireBookedOnce(t *testing.T, a *authorityWorld, payment billing.Payment, otherPayment billing.PaymentID) billing.Dispute {
	t.Helper()
	cases := nmiEntryCases(t, a)
	require.Len(t, cases, 1, "the entry is one case")
	booked := cases[0]
	require.NotNil(t, booked.PaymentID)
	require.Equal(t, payment.ID, *booked.PaymentID)
	require.NotNil(t, booked.ReversalPaymentID)
	read, err := a.alpha.Payments().Get(t.Context(), payment.ID)
	require.NoError(t, err)
	require.Equal(t, decUSD(10_000_000), read.AmountRefunded)
	require.Len(t, read.Refunds, 1)
	require.Equal(t, *booked.ReversalPaymentID, read.Refunds[0].ID)
	other, err := a.alpha.Payments().Get(t.Context(), otherPayment)
	require.NoError(t, err)
	require.Equal(t, catalog.Decimal("0"), other.AmountRefunded, "the customer's other charge is not charged back")
	require.Empty(t, other.Refunds)
	findings, err := invoke[*billing.ListPage[billing.Incident]](t.Context(), a.alpha, "ListIncidents", billing.IncidentListParams{Type: incidents.LedgerUnbooked})
	require.NoError(t, err)
	require.Len(t, findings.Items, 1, "only the unmatched entry needs a person")
	require.Contains(t, findings.Items[0].ItemKey, "cb-fault")
	return booked
}

// An NMI entry without an id is its case by its own fields, never by the charge
// it matched: a batch that fails after booking it and is delivered again finds
// that case, and the customer's other charge, now the closer unreversed one,
// is never reversed.
func disputeNMIReprocessed(t *testing.T) {
	a, payment, otherPayment := nmiTwoCharges(t)
	startFleet(t, a.world)

	// The second entry's incident item cannot be stored, so the batch fails
	// after the first entry is booked and NMI delivers it again.
	fn, table := pgx.Identifier{a.schema, "critical_refuse_cb_fault"}.Sanitize(), pgx.Identifier{a.schema, "incident_items"}.Sanitize()
	_, err := a.pool.Exec(t.Context(), "CREATE FUNCTION "+fn+"() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'critical incident storage fault'; END $$; "+
		"CREATE TRIGGER critical_refuse_cb_fault BEFORE INSERT ON "+table+" FOR EACH ROW WHEN (NEW.key LIKE '%cb-fault%') EXECUTE FUNCTION "+fn+"()")
	require.NoError(t, err)
	remove := func(ctx context.Context) error {
		_, err := a.pool.Exec(ctx, "DROP TRIGGER IF EXISTS critical_refuse_cb_fault ON "+table+"; DROP FUNCTION IF EXISTS "+fn+"()")
		return err
	}
	t.Cleanup(func() { require.NoError(t, remove(context.Background())) })
	batch := nmiReprocessedBatch(payment)
	status, body := nmiSignedDelivery(t, a, batch, "reprocessed-chargeback")
	require.Equal(t, http.StatusInternalServerError, status, body)
	cases := nmiEntryCases(t, a)
	require.Len(t, cases, 1)
	first := cases[0]
	require.NotNil(t, first.PaymentID)
	require.Equal(t, payment.ID, *first.PaymentID)
	require.NotNil(t, first.ReversalPaymentID)

	require.NoError(t, remove(t.Context()))
	status, body = nmiSignedDelivery(t, a, batch, "reprocessed-chargeback")
	require.Equal(t, http.StatusOK, status, body)
	waitDisputeJobs(t, a)
	again := requireBookedOnce(t, a, payment, otherPayment)
	require.Equal(t, first.ID, again.ID)
	require.Equal(t, first.ReversalPaymentID, again.ReversalPaymentID)
}

// A match that fails answers retryable and records nothing, never success with
// the entry dropped; NMI's next delivery books it once.
func disputeNMIMatchFails(t *testing.T) {
	logs := &capturedLogs{}
	a, payment, otherPayment := nmiTwoCharges(t, func(w *world) { w.deps.Logger = slog.New(slog.NewJSONHandler(logs, nil)) })

	// The match reads a subscription charge's card, its customer's default
	// among them, and no SQL function a fault could replace: with the column
	// renamed every statement naming it fails until restored. Nothing else
	// runs meanwhile, and the logged failure is the match's.
	customers := pgx.Identifier{a.schema, "customers"}.Sanitize()
	_, err := a.pool.Exec(t.Context(), "ALTER TABLE "+customers+" RENAME COLUMN default_payment_method_id TO critical_match_fault")
	require.NoError(t, err)
	restored := false
	restore := func(ctx context.Context) error {
		if restored {
			return nil
		}
		restored = true
		_, err := a.pool.Exec(ctx, "ALTER TABLE "+customers+" RENAME COLUMN critical_match_fault TO default_payment_method_id")
		return err
	}
	t.Cleanup(func() { require.NoError(t, restore(context.Background())) })
	batch := nmiReprocessedBatch(payment)
	status, body := nmiSignedDelivery(t, a, batch, "reprocessed-chargeback")
	require.Equal(t, http.StatusInternalServerError, status, "a failed match is retried, not answered: %s", body)
	require.Empty(t, nmiEntryCases(t, a), "nothing is recorded from a failed match")
	failed := logged(t, logs, "merchant webhook processing failed")
	require.NotEmpty(t, failed, logs.text())
	for _, record := range failed {
		require.Equal(t, "nmi", record["source"])
		require.Contains(t, record["error"], "match NMI chargeback", "the chargeback match is what failed")
	}

	require.NoError(t, restore(t.Context()))
	startFleet(t, a.world)
	status, body = nmiSignedDelivery(t, a, batch, "reprocessed-chargeback")
	require.Equal(t, http.StatusOK, status, body)
	waitDisputeJobs(t, a)
	requireBookedOnce(t, a, payment, otherPayment)
}

func disputeNMIRefunded(t *testing.T) {
	for _, refunded := range []bool{true, false} {
		t.Run(map[bool]string{true: "already-refunded", false: "not-refunded"}[refunded], func(t *testing.T) {
			a, _, sub := nmiEngineMembership(t)
			paid, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
			require.NoError(t, err)
			require.Len(t, paid.Items, 1)
			payment := paid.Items[0]
			if refunded {
				armDestructive(t, a, true)
				refund, err := a.alpha.Payments().Refund(t.Context(), payment.ID, billing.RefundPaymentParams{Full: true, Reason: "Customer requested a refund"}, openrails.WithIdempotencyKey("staff-refund"))
				require.NoError(t, err)
				require.Equal(t, billing.PaymentSucceeded, refund.Status)
			}
			status, raw := nmiSignedDelivery(t, a, map[string]any{"event_id": "refunded-chargeback", "event_type": "chargeback.batch.complete", "event_body": map[string]any{
				"merchant": map[string]string{"id": "critical-gateway"}, "count": 1,
				"chargebacks": []map[string]string{{"id": "cb-refunded", "date": payment.CreatedAt.UTC().Format(time.DateOnly), "cc_number": "************4242", "amount": "10.00", "reason_code": "10.4", "reason": "Fraud"}}}}, "refunded-chargeback")
			require.Equal(t, http.StatusOK, status, raw)
			startFleet(t, a.world)
			waitDisputeJobs(t, a)
			after, err := a.alpha.Payments().Get(t.Context(), payment.ID)
			require.NoError(t, err)
			findings, err := invoke[*billing.ListPage[billing.Incident]](t.Context(), a.alpha, "ListIncidents", billing.IncidentListParams{Type: incidents.LedgerUnbooked})
			require.NoError(t, err)
			reviews := customerReviews(t, a.alpha)
			require.Len(t, reviews, 1)
			action := *reviews[0].Action
			require.NotContains(t, action, "block further purchases")
			if refunded {
				require.Equal(t, decUSD(20_000_000), after.AmountRefunded)
				require.Len(t, after.Refunds, 2)
				require.Empty(t, findings.Items)
				cases, err := invoke[*billing.ListPage[billing.Dispute]](t.Context(), a.alpha, "ListDisputes", billing.DisputeListParams{})
				require.NoError(t, err)
				require.Len(t, cases.Items, 1)
				require.NotNil(t, cases.Items[0].PaymentID)
				require.Equal(t, payment.ID, *cases.Items[0].PaymentID)
				require.NotNil(t, cases.Items[0].ReversalPaymentID)
				canceled := subscriptionState(t, a, sub.ID, "ended")
				require.Equal(t, billing.EndReasonChargeback, *canceled.EndReason)
				require.False(t, entitledTo(t, a.alpha, sub.CustomerID, "nmi:engine"))
				require.Contains(t, action, "The charge was already refunded (10.00 USD of 10.00 USD)")
				require.Contains(t, action, "contest the chargeback with your processor and cite the refund")
			} else {
				require.EqualValues(t, payment.Amount, after.AmountRefunded)
				require.Empty(t, findings.Items)
				require.Contains(t, action, "OpenRails does not block customers")
				require.Contains(t, action, "suspend their account in your application")
				require.NotContains(t, action, "The charge was already refunded")
			}
		})
	}
}

// An overlarge Stripe debit stays unbooked across each notice of the case.
func disputeUnbookableOnce(t *testing.T) {
	m := newDisputedMembership(t)
	body := stripeNotice(t, "evt_unbookable_refund", "refund.created", stripemock.Object{"id": "re_unbookable", "object": "refund", "amount": int64(1000), "currency": "usd",
		"charge": m.charge, "payment_intent": m.intent, "status": "succeeded", "reason": "requested_by_customer", "created": m.a.clock.Now().Unix(), "metadata": map[string]string{}})
	status, raw := callback(t, m.a, "acct_e2e", body, stripeSignature(body, "whsec_critical_fixture"))
	require.Equal(t, http.StatusOK, status, raw)
	require.Len(t, m.reversals(t), 1)

	d := m.dispute("dp_unbookable", "needs_response", "chargeback", "fraudulent")
	d["amount"] = int64(1001)
	m.notice(t, "evt_unbookable_created", "charge.dispute.created", d)
	d["status"] = "under_review"
	m.notice(t, "evt_unbookable_updated", "charge.dispute.updated", d)
	m.notice(t, "evt_unbookable_withdrawn", "charge.dispute.funds_withdrawn", d)

	require.Len(t, m.reversals(t), 1, "the debit exceeds the original charge")
	require.False(t, m.entitled(t), "the chargeback still ends access")
	findings, err := invoke[*billing.ListPage[billing.Incident]](t.Context(), m.a.alpha, "ListIncidents", billing.IncidentListParams{Type: incidents.LedgerUnbooked})
	require.NoError(t, err)
	require.Len(t, findings.Items, 1)
	require.EqualValues(t, 1, findings.Items[0].OpenItems, "one loss, one item to book it")
	require.Contains(t, findings.Items[0].ItemKey, "dp_unbookable")
	advice := *findings.Items[0].Action
	require.Contains(t, advice, "was not booked to the ledger")
	require.Contains(t, advice, "amount 10010000 must be positive and at most 10000000")

	d["status"] = "lost"
	m.notice(t, "evt_unbookable_lost", "charge.dispute.closed", d)
	findings, err = invoke[*billing.ListPage[billing.Incident]](t.Context(), m.a.alpha, "ListIncidents", billing.IncidentListParams{Type: incidents.LedgerUnbooked})
	require.NoError(t, err)
	require.Len(t, findings.Items, 1)
	require.EqualValues(t, 1, findings.Items[0].OpenItems, "the lost case is the same loss")
	advice = *findings.Items[0].Action
	require.Contains(t, advice, "amount 10010000 must be positive and at most 10000000")
}

func disputeStripeCashMovements(t *testing.T) {
	for _, split := range []bool{true, false} {
		t.Run(map[bool]string{true: "partial-credit-while-lost", false: "full-win-before-withdrawal-notice"}[split], func(t *testing.T) {
			s := newSalesAtPrice(t, 100_000_000)
			a := s.a
			payment := s.buy(t, "disputed-sale")
			paymentID := payment.ID
			refs := s.charges[paymentID]
			m := &disputedMembership{a: a, payment: paymentID, charge: refs[0], intent: refs[1]}
			key := fmt.Sprintf("cash-%t", split)
			now := a.clock.Now().Unix()
			m.notice(t, "evt_refund_"+key, "refund.created", stripemock.Object{
				"id": "re_" + key, "object": "refund", "amount": 3000, "currency": "usd", "charge": refs[0], "payment_intent": refs[1],
				"status": "succeeded", "reason": "requested_by_customer", "created": now})
			d := m.dispute("dp_"+key, "needs_response", "chargeback", "fraudulent")
			d["amount"] = 10000
			debit := stripemock.Object{"id": "txn_debit_" + key, "amount": -10000, "currency": "usd", "created": now, "reporting_category": "dispute"}
			first := stripemock.Object{"id": "txn_credit_" + key, "amount": 10000, "currency": "usd", "created": now + 1, "reporting_category": "dispute_reversal"}
			if split {
				d["balance_transactions"] = []stripemock.Object{debit}
				m.notice(t, "evt_withdraw_"+key, "charge.dispute.funds_withdrawn", d)
				read, err := a.alpha.Payments().Get(t.Context(), paymentID)
				require.NoError(t, err)
				require.Equal(t, decUSD(130_000_000), read.AmountRefunded)
				require.Equal(t, billing.PaymentRefunded, read.Status)
				require.Len(t, read.Refunds, 2)
				first["amount"] = 3000
				d["status"] = "lost"
				d["balance_transactions"] = []stripemock.Object{first, debit}
				m.notice(t, "evt_partial_"+key, "charge.dispute.funds_reinstated", d)
				read, err = a.alpha.Payments().Get(t.Context(), paymentID)
				require.NoError(t, err)
				require.Equal(t, decUSD(100_000_000), read.AmountRefunded)
				require.Len(t, read.Refunds, 3)
				require.Equal(t, billing.DisputeLost, disputeOf(t, a, paymentID).Status)
			}
			d["status"] = "won"
			d["balance_transactions"] = []stripemock.Object{first, debit}
			if split {
				d["status"] = "lost"
				d["balance_transactions"] = []stripemock.Object{first, debit, {"id": "txn_second_" + key, "amount": 7000, "currency": "usd", "created": now + 2, "reporting_category": "dispute_reversal"}}
			}
			m.notice(t, "evt_won_"+key, "charge.dispute.closed", d)
			d["status"] = "needs_response"
			d["balance_transactions"] = []stripemock.Object{debit}
			m.notice(t, "evt_replay_"+key, "charge.dispute.funds_withdrawn", d)
			read, err := a.alpha.Payments().Get(t.Context(), paymentID)
			require.NoError(t, err)
			require.Equal(t, decUSD(30_000_000), read.AmountRefunded)
			require.Len(t, read.Refunds, map[bool]int{true: 4, false: 3}[split])
			caseRecord := disputeOf(t, a, paymentID)
			require.NotNil(t, caseRecord.ReversalPaymentID)
			require.Equal(t, decUSD(70_000_000), *read.RefundableAmount)
			credits := 0
			for _, r := range read.Refunds {
				if r.Kind == billing.PaymentDisputeReversal {
					credits++
					require.Equal(t, caseRecord.ReversalPaymentID, r.ChargebackPaymentID)
					require.Equal(t, &paymentID, r.RefundedPaymentID)
				}
			}
			require.Equal(t, map[bool]int{true: 2, false: 1}[split], credits)
			require.Equal(t, map[bool]billing.DisputeStatus{true: billing.DisputeLost, false: billing.DisputeWon}[split], disputeOf(t, a, paymentID).Status)
			d["balance_transactions"] = []stripemock.Object{debit, {"id": "txn_excess_" + key, "amount": 100, "currency": "usd", "created": now + 3, "reporting_category": "dispute_reversal"}}
			m.notice(t, "evt_excess_credit_"+key, "charge.dispute.funds_reinstated", d)
			require.Len(t, m.reversals(t), len(read.Refunds), "issuer credits cannot exceed their debit")
			require.Len(t, incidentsOf(t, a.alpha, incidents.LedgerUnbooked, "", ""), 1)

			contradiction := stripemock.Object{"id": "txn_debit_" + key, "amount": -9900, "currency": "usd", "created": now, "reporting_category": "dispute"}
			d["balance_transactions"] = []stripemock.Object{contradiction}
			m.notice(t, "evt_changed_debit_"+key, "charge.dispute.updated", d)
			d["balance_transactions"] = []stripemock.Object{debit}
			m.notice(t, "evt_original_debit_"+key, "charge.dispute.updated", d)
			var found bool
			for _, finding := range incidentsOf(t, a.alpha, incidents.LedgerUnbooked, "", "") {
				if strings.HasSuffix(finding.ItemKey, ":changed:txn_debit_"+key) {
					found = true
				}
			}
			require.True(t, found, "an exact replay leaves the contradictory receipt visible")

		})
	}
}

func disputeNMIPartialRefund(t *testing.T) {
	a, p := newNMIWorld(t)
	sub := nmiEngineMembershipAtPrice(t, a, p, 7*24, 100_000_000)
	page, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	sale := page.Items[0]
	armDestructive(t, a, true)
	refund, err := a.alpha.Payments().Refund(t.Context(), sale.ID, billing.RefundPaymentParams{Amount: decUSD(30_000_000), Reason: "Part of the order"}, openrails.WithIdempotencyKey("partial-before-debit"))
	require.NoError(t, err)
	require.Equal(t, billing.PaymentSucceeded, refund.Status)
	d := reportNMIChargeback(t, a, "full-debit", "100.00", sale.TransactionID, sale.CreatedAt, "4242")
	require.Equal(t, &sale.ID, d.PaymentID)
	require.NotNil(t, d.ReversalPaymentID)
	require.Nil(t, d.RecoveryPaymentID)
	assertOverlappingDebit(t, a, sale.ID, *d.ReversalPaymentID)
}

func disputeDuplicateDebit(t *testing.T) {
	s := newSalesAtPrice(t, 100_000_000)
	sale := s.buy(t, "duplicate-debit")
	refs := s.charges[sale.ID]
	m := &disputedMembership{a: s.a, payment: sale.ID, charge: refs[0], intent: refs[1]}
	d := m.dispute("dp_duplicate_debit", "needs_response", "chargeback", "fraudulent")
	d["amount"] = 10000
	debit := stripemock.Object{"id": "txn_first_debit", "amount": -10000, "currency": "usd", "created": s.a.clock.Now().Unix(), "reporting_category": "dispute"}
	d["balance_transactions"] = []stripemock.Object{debit}
	m.notice(t, "evt_first_debit", "charge.dispute.funds_withdrawn", d)
	first := m.reversals(t)
	require.Len(t, first, 1)
	require.Equal(t, billing.PaymentChargeback, first[0].Kind)
	require.Equal(t, decUSD(-100_000_000), first[0].Amount)

	debit["id"] = "txn_duplicate_debit"
	m.notice(t, "evt_duplicate_debit", "charge.dispute.funds_withdrawn", d)
	rows := m.reversals(t)
	require.Len(t, rows, 1)
	require.Equal(t, first[0].ID, rows[0].ID)
	findings := incidentsOf(t, s.a.alpha, incidents.LedgerUnbooked, "", "")
	require.Len(t, findings, 1)
	require.Contains(t, findings[0].ItemKey, "txn_duplicate_debit")
	require.Contains(t, *findings[0].Action, "cumulative chargeback exposure would exceed the charge")
}

func disputeProviderRefundAfterDebit(t *testing.T) {
	s := newSalesAtPrice(t, 100_000_000)
	sale := s.buy(t, "refund-after-debit")
	refs := s.charges[sale.ID]
	m := &disputedMembership{a: s.a, payment: sale.ID, charge: refs[0], intent: refs[1]}
	now := s.a.clock.Now().Unix()
	d := m.dispute("dp_before_refund", "needs_response", "chargeback", "fraudulent")
	d["amount"] = 10000
	d["balance_transactions"] = []stripemock.Object{{"id": "txn_before_refund", "amount": -10000, "currency": "usd", "created": now, "reporting_category": "dispute"}}
	m.notice(t, "evt_debit_before_refund", "charge.dispute.funds_withdrawn", d)
	caseRecord := disputeOf(t, s.a, sale.ID)
	require.NotNil(t, caseRecord.ReversalPaymentID)
	_, err := s.a.alpha.Payments().Refund(t.Context(), sale.ID, billing.RefundPaymentParams{Amount: decUSD(1_000_000), Reason: "Customer asked"}, openrails.WithIdempotencyKey("staff-refund-after-debit"))
	requireCode(t, err, billing.CodePaymentNotRefundable)

	refund := stripemock.Object{"id": "re_after_debit", "object": "refund", "amount": 3000, "currency": "usd", "charge": refs[0], "payment_intent": refs[1], "status": "succeeded", "reason": "requested_by_customer", "created": now + 1}
	m.notice(t, "evt_refund_after_debit", "refund.created", refund)
	assertOverlappingDebit(t, s.a, sale.ID, *caseRecord.ReversalPaymentID)
	customer, err := s.a.alpha.Customers().Get(t.Context(), sale.CustomerID)
	require.NoError(t, err)
	require.Len(t, customer.PaymentSummaries, 1)
	require.Equal(t, decUSD(-30_000_000), customer.PaymentSummaries[0].NetPaidAmount)
	require.Empty(t, incidentsOf(t, s.a.alpha, incidents.LedgerUnbooked, "", ""))

	refund["id"], refund["amount"] = "re_above_refund_cap", 7100
	m.notice(t, "evt_above_refund_cap", "refund.created", refund)
	assertOverlappingDebit(t, s.a, sale.ID, *caseRecord.ReversalPaymentID)
	findings := incidentsOf(t, s.a.alpha, incidents.LedgerUnbooked, "", "")
	require.Len(t, findings, 1)
	require.Contains(t, findings[0].ItemKey, "re_above_refund_cap")
}

func assertOverlappingDebit(t *testing.T, a *authorityWorld, saleID, debitID billing.PaymentID) {
	t.Helper()
	read, err := a.alpha.Payments().Get(t.Context(), saleID)
	require.NoError(t, err)
	require.Equal(t, decUSD(100_000_000), read.Amount)
	require.Equal(t, decUSD(130_000_000), read.AmountRefunded)
	require.Equal(t, billing.PaymentRefunded, read.Status)
	require.Equal(t, ptr(decUSD(0)), read.RefundableAmount)
	require.Len(t, read.Refunds, 2)
	debit, err := a.alpha.Payments().Get(t.Context(), debitID)
	require.NoError(t, err)
	require.Equal(t, billing.PaymentChargeback, debit.Kind)
	require.Equal(t, decUSD(-100_000_000), debit.Amount)
	require.Equal(t, &saleID, debit.RefundedPaymentID)
	require.Equal(t, read.PSPID, debit.PSPID)
	require.Equal(t, read.Currency, debit.Currency)
	page, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: read.CustomerID, Status: billing.PaymentRefunded})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Equal(t, read.ID, page.Items[0].ID)
	require.Equal(t, read.AmountRefunded, page.Items[0].AmountRefunded)
}
