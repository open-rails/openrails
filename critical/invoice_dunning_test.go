//go:build integration

package critical_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/ccbillmock"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/solanafake"
	"github.com/open-rails/openrails/internal/stripemock"
)

// A bill OpenRails collects on a schedule carries its dunning case: a usage
// invoice, a renewal OpenRails charges, or the cycle bill of an NMI schedule
// OpenRails duns. These scenarios read the case where it is stored.

// invoiceCase is an invoice's collection and dunning columns as stored.
type invoiceCase struct {
	status, source, owner                       string
	periodStart, next, endsAt, resumed, advised *time.Time
	declines, transient                         *int
	wait, retryReason, scheduledWindow          *string
}

func readInvoiceCase(ctx context.Context, w *world, id uuid.UUID) (invoiceCase, error) {
	var c invoiceCase
	var source *string
	err := w.pool.QueryRow(ctx, "SELECT status, source_kind, collection_owner, period_starts_at, next_collection_attempt_at, dunning_ends_at, dunning_resumed_at,"+
		" dunning_advised_at, dunning_declines, dunning_transient_declines, dunning_wait, dunning_retry_reason, dunning_scheduled_window FROM "+pgx.Identifier{w.schema, "invoices"}.Sanitize()+" WHERE id = $1", id).
		Scan(&c.status, &source, &c.owner, &c.periodStart, &c.next, &c.endsAt, &c.resumed, &c.advised, &c.declines, &c.transient, &c.wait, &c.retryReason, &c.scheduledWindow)
	if source != nil {
		c.source = *source
	}
	return c, err
}

func mustInvoiceCase(t *testing.T, w *world, id uuid.UUID) invoiceCase {
	t.Helper()
	c, err := readInvoiceCase(t.Context(), w, id)
	require.NoError(t, err)
	return c
}

// cycleBills counts the subscription's renewal invoices of the period due
// at due, and those an accepted renewal minted beside its case's.
func cycleBills(t *testing.T, w *world, id billing.SubscriptionID, due time.Time) (all, accepted int) {
	t.Helper()
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*), count(*) FILTER (WHERE source_kind = 'accepted_renewal') FROM "+pgx.Identifier{w.schema, "invoices"}.Sanitize()+
		" WHERE subscription_id = $1 AND origin = 'subscription' AND subscription_bill_kind = 'renewal' AND period_starts_at = $2", id.UUID(), due).Scan(&all, &accepted))
	return all, accepted
}

func TestInvoiceDunning(t *testing.T) {
	t.Run("OR-J26-S80/a-usage-invoice-and-a-renewal-are-dunned-by-one-engine-and-collected-by-one-pass", func(t *testing.T) {
		a, p, customer := usageBillingWorld(t, false)
		nyLoc, err := time.LoadLocation("America/New_York")
		require.NoError(t, err)
		// alice also holds a weekly membership OpenRails renews on NMI.
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "engine-membership", DisplayName: "Engine membership", Entitlements: []string{"engine:member"}})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "engine-weekly", Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(7 * 24), AccessDurationHours: ptr(7 * 24)}})
		require.NoError(t, err)
		input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(decUSD(10_000_000)), Reusable: ptr(true),
			Payment: &billing.PaymentParams{Token: p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), BillingDetails: billedTo("US", "10001")}}
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "engine-membership"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		bought := paidCheckoutInvoice(t, a, raw)
		require.NotNil(t, bought.Lines[0].SubscriptionID)
		sub, err := a.alpha.Subscriptions().Get(t.Context(), *bought.Lines[0].SubscriptionID)
		require.NoError(t, err)
		require.Equal(t, "engine", string(sub.CollectionPolicy))
		due := *sub.CurrentPeriodEndsAt

		// At the renewal, usage reaches the credit line: both bills are due on
		// one pass, and the issuer answers both "re-enter transaction" (ISO 19)
		// behind NMI's catch-all 200, which only the Query API names.
		a.clock.advanceTo(due)
		oneUsage(t, a.alpha, usageInput(customer, "at-the-renewal", 3))
		a.clock.Advance(time.Second)
		p.core.SetDecline("4242", "200")
		p.core.SetIssuerCode("4242", "19")
		fleet := startFleet(t, a.world)
		cases := func(ctx context.Context) (renewal, usage invoiceCase, err error) {
			var rid, uid uuid.UUID
			invoices := pgx.Identifier{a.schema, "invoices"}.Sanitize()
			if err = a.pool.QueryRow(ctx, "SELECT id FROM "+invoices+" WHERE subscription_id = $1 AND origin = 'subscription' AND subscription_bill_kind = 'renewal' AND period_starts_at = $2",
				sub.ID.UUID(), due).Scan(&rid); err != nil {
				return renewal, usage, err
			}
			if err = a.pool.QueryRow(ctx, "SELECT id FROM "+invoices+" WHERE customer_id = $1 AND origin = 'usage'", customer.UUID()).Scan(&uid); err != nil {
				return renewal, usage, err
			}
			if renewal, err = readInvoiceCase(ctx, a.world, rid); err != nil {
				return renewal, usage, err
			}
			usage, err = readInvoiceCase(ctx, a.world, uid)
			return renewal, usage, err
		}
		// pass runs one billing pass at now and returns both cases once each
		// has taken its answer: transient try-again answers and charged
		// declines.
		pass := func(transient, declines int, what string) (invoiceCase, invoiceCase) {
			t.Helper()
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			var renewal, usage invoiceCase
			eventually(t, func() bool {
				var err error
				renewal, usage, err = cases(context.Background())
				return err == nil && renewal.transient != nil && usage.transient != nil && *renewal.transient == transient && *usage.transient == transient &&
					*renewal.declines == declines && *usage.declines == declines && renewal.next != nil && usage.next != nil
			}, 20*time.Second, 20*time.Millisecond, what)
			return renewal, usage
		}
		answered := a.clock.Now()
		renewal, usage := pass(1, 0, "one pass charges both and both take the smart outage backoff step")
		for _, c := range []invoiceCase{renewal, usage} {
			gap := c.next.Sub(answered)
			require.GreaterOrEqual(t, gap, time.Hour, "the built-in smart transient ladder's first step is 1h + jitter")
			require.Less(t, gap, time.Hour+15*time.Minute)
			require.NotNil(t, c.retryReason)
			require.Equal(t, string(billing.DunningRetryReasonIssuerOutageBackoff), *c.retryReason)
			require.Nil(t, c.wait)
		}

		// The retry is declined outright: both charge one decline against the
		// budget and schedule a smart retry.
		later := *renewal.next
		if usage.next.After(later) {
			later = *usage.next
		}
		a.clock.advanceTo(later)
		p.core.SetDecline("4242", "202")
		p.core.SetIssuerCode("4242", "")
		declined := a.clock.Now()
		renewal, usage = pass(1, 1, "one pass retries both and both charge the decline")
		for _, c := range []*invoiceCase{&renewal, &usage} {
			require.False(t, c.next.Before(declined.Add(24*time.Hour)), "smart retry must wait at least 24h")
			require.NotNil(t, c.scheduledWindow)
			switch {
			case isPaydayMorning(c.next.In(nyLoc)):
				require.Equal(t, ptr(string(billing.DunningRetryReasonPaydayWindow)), c.retryReason)
				require.Contains(t, *c.scheduledWindow, "(payday)")
			case c == &usage && c.next.Equal(answered.Add(48*time.Hour)):
				// The weekly usage retry schedule reserves the last day for the second retry.
				require.Nil(t, c.retryReason)
				require.Contains(t, *c.scheduledWindow, "(deadline)")
			default:
				require.Equal(t, ptr(string(billing.DunningRetryReasonBusinessHoursShift)), c.retryReason)
				require.Contains(t, *c.scheduledWindow, "(business_hours)")
			}
		}
		subscriptionState(t, a, sub.ID, "past_due")

		// The next retry is paid: one pass collects both.
		payAt := *renewal.next
		if usage.next.After(payAt) {
			payAt = *usage.next
		}
		a.clock.advanceTo(payAt)
		p.core.SetDecline("4242", "")
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		eventually(t, func() bool {
			renewal, usage, err := cases(context.Background())
			return err == nil && renewal.status == "paid" && usage.status == "paid"
		}, 20*time.Second, 20*time.Millisecond, "the paid retry settles both bills")
		renewed := subscriptionState(t, a, sub.ID, "active")
		require.True(t, renewed.CurrentPeriodStartsAt.Equal(due))
	})

	t.Run("OR-J16-S204/an-nmi-schedules-case-is-its-cycle-invoice-and-the-paid-retry-pays-it", func(t *testing.T) {
		n := newNMIEnds(t)
		fleet := startFleet(t, n.a.world)
		n.declineRenewal(t, fleet, "202")
		dunned := subscriptionState(t, n.a, n.sub.ID, "past_due")
		require.NotNil(t, dunned.Dunning)
		require.NotNil(t, dunned.Dunning.InvoiceID, "the case names its invoice")
		invoice := dunned.Dunning.InvoiceID.UUID()
		// NMI's decline opened the case on the bill of the cycle it declined.
		c := mustInvoiceCase(t, n.a.world, invoice)
		require.Equal(t, "open", c.status)
		require.Equal(t, "provider_cycle", c.source)
		require.Equal(t, "nmi_schedule", c.owner)
		require.True(t, c.periodStart.Equal(n.due), "the cycle due at %s, not %s", n.due, c.periodStart)
		require.GreaterOrEqual(t, *c.declines, 1, "NMI's own decline is charged against the case")
		require.NotNil(t, c.next)
		require.True(t, c.next.Equal(*dunned.Dunning.NextRetryAt))

		// OpenRails' retry is that invoice's collection, and paid, pays it.
		n.card("")
		if wait := c.next.Sub(n.a.clock.Now()); wait > 0 {
			n.a.clock.Advance(wait)
		}
		n.a.clock.Advance(time.Minute)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		wakeOperations(t, fleet)
		renewed := subscriptionState(t, n.a, n.sub.ID, "active")
		require.True(t, renewed.CurrentPeriodStartsAt.Equal(n.due), "the retry pays the cycle NMI declined")
		require.Equal(t, 1, n.intents(t, "manual_rebill", "succeeded"))
		paid := mustInvoiceCase(t, n.a.world, invoice)
		require.Equal(t, "paid", paid.status)
		require.Nil(t, paid.next, "a closed bill schedules nothing")
		require.GreaterOrEqual(t, *paid.declines, 1, "the counts stay as evidence")
		var payments int
		var total int64
		require.NoError(t, n.a.pool.QueryRow(t.Context(), "SELECT count(*), COALESCE(sum(amount), 0) FROM "+pgx.Identifier{n.a.schema, "payments"}.Sanitize()+
			" WHERE invoice_id = $1 AND reversal_kind IS NULL", invoice).Scan(&payments, &total))
		require.Equal(t, 1, payments, "the retry's payment pays the cycle's own invoice")
		require.EqualValues(t, 10_000_000, total, "at the terms in force")
		all, accepted := cycleBills(t, n.a.world, n.sub.ID, n.due)
		require.Equal(t, 1, all, "no second invoice bills the cycle")
		require.Zero(t, accepted)
	})

	t.Run("OR-J16-S205/a-skipped-and-a-resumed-nmi-renewal-open-their-cycle-invoice", func(t *testing.T) {
		t.Run("skipped", func(t *testing.T) {
			a, p, sub := nmiMembership(t)
			due := *sub.CurrentPeriodEndsAt
			// NMI moves on without charging the cycle.
			p.core.EditSchedule(*sub.RailSubscriptionID, func(s *nmimock.Schedule) { s.NextBilling = due.Add(7 * 24 * time.Hour) })
			a.clock.advanceTo(due.Add(25 * time.Hour))
			fleet := startFleet(t, a.world)
			runRegistered(t, fleet, "openrails.billing_pass", 2)
			eventually(t, func() bool { return renewalMiss(t, a, sub.ID) == "provider_skipped" }, 20*time.Second, 20*time.Millisecond)
			collecting := subscriptionState(t, a, sub.ID, "past_due")
			require.NotNil(t, collecting.Dunning)
			require.NotNil(t, collecting.Dunning.InvoiceID)
			invoice := collecting.Dunning.InvoiceID.UUID()
			c := mustInvoiceCase(t, a.world, invoice)
			require.Equal(t, "open", c.status)
			require.Equal(t, "provider_cycle", c.source, "the skipped cycle's own bill")
			require.True(t, c.periodStart.Equal(due))
			require.NotNil(t, c.next, "its collection is scheduled on it")
			runRegistered(t, fleet, "openrails.billing_pass", 2)
			nmiRenewalReadback(t, a, p, sub)
			require.Equal(t, "paid", mustInvoiceCase(t, a.world, invoice).status)
			all, accepted := cycleBills(t, a.world, sub.ID, due)
			require.Equal(t, 1, all)
			require.Zero(t, accepted)
		})
		t.Run("resumed-under-the-daily-budget", func(t *testing.T) {
			n := newResumedEnds(t, resumedBudget(1))
			start := n.a.clock.Now() // UTC midnight
			n.a.clock.Advance(5 * 24 * time.Hour)
			bob, bobVault := n.importBob(t) // paid five days after alice
			n.card("202")
			n.p.core.EditVault(bobVault, func(v *nmimock.Vault) { v.Card.Decline = "202" })
			n.a.clock.advanceTo(start.Add(36*24*time.Hour + time.Hour))
			require.Len(t, n.p.core.RunDue(), 9, "NMI declines both schedules through the pause")
			require.NoError(t, n.p.persist(t.Context()))
			fleet := startFleet(t, n.a.world)
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			caseOf := func(id billing.SubscriptionID) (*billing.Subscription, invoiceCase) {
				resumed := subscriptionState(t, n.a, id, "past_due")
				require.NotNil(t, resumed.Dunning)
				require.NotNil(t, resumed.Dunning.InvoiceID)
				c := mustInvoiceCase(t, n.a.world, resumed.Dunning.InvoiceID.UUID())
				require.Equal(t, "open", c.status)
				require.Equal(t, "provider_cycle", c.source, "the resumed cycle's own bill")
				require.True(t, c.periodStart.Equal(*resumed.CurrentPeriodEndsAt))
				require.NotNil(t, c.resumed, "a resumed case runs from its first own attempt")
				require.Zero(t, *c.declines, "declines before the pause spend none of it")
				return resumed, c
			}
			caseOf(n.sub.ID)
			caseOf(bob.ID)
			// One resumed attempt a day: bob, paid more recently, goes first;
			// alice's first attempt and her window's start move to the next
			// budget day together.
			n.a.clock.advanceTo(start.Add(36*24*time.Hour + 2*time.Hour))
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			wakeOperations(t, fleet)
			eventually(t, func() bool { return n.rebills(t, bob.ID) == 1 }, 20*time.Second, 20*time.Millisecond, "bob's attempt runs")
			require.Zero(t, n.rebills(t, n.sub.ID))
			_, deferred := caseOf(n.sub.ID)
			require.NotNil(t, deferred.next)
			require.True(t, deferred.next.After(n.a.clock.Now()), "alice's attempt waits for the next budget day")
			require.True(t, deferred.resumed.Equal(*deferred.next), "her window starts at that attempt: %s, %s", deferred.resumed, deferred.next)
		})
	})

	t.Run("OR-J16-S206/a-ccbill-past-due-row-is-asked-by-id-once-its-provider-grace-passes", func(t *testing.T) {
		var feed *callbackEvidenceFeed
		var paid time.Time
		// CCBill's subscription management answers the read by id.
		sms := ccbillmock.New()
		t.Cleanup(sms.Close)
		asks := func() int {
			n := 0
			for _, call := range sms.Calls() {
				if call.Form.Get("action") == "viewSubscriptionStatus" {
					n++
				}
			}
			return n
		}
		a := ccbillWebhookWorld(t, func(w *world) {
			w.posture = "full"
			now := w.clock.Now().UTC().Truncate(time.Second)
			paid = now.Add(24 * time.Hour)
			signup, nextRebill := paid.Add(-720*time.Hour), paid.Add(720*time.Hour)
			// DataLink lists the member active through CCBill's next rebill, and
			// its record by id says the same, under either form of its number.
			feed = newCallbackEvidenceFeed(t, ccbillProvider, true, signup, nextRebill)
			for _, id := range []string{ccbillStored, ccbillProvider} {
				sms.SetStatus(ccbillmock.Status{SubscriptionID: id, Status: 2, Recurring: true, Signup: signup, Expires: nextRebill})
			}
			datalink := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/utils/subscriptionManagement.cgi" {
					sms.ServeHTTP(out, r)
					return
				}
				feed.Config.Handler.ServeHTTP(out, r)
			}))
			t.Cleanup(datalink.Close)
			declareCCBillAccount(w, "945280", datalink.URL)
			w.deps.ProviderEndpoints.CCBillWebhookSources = []string{"127.0.0.1/32"}
		})
		price := ccbillMemberPrice(t, a.alpha)
		alice := customerOf(a.alice)
		importLegacyCCBill(t, a, a.clock.Now().UTC().Truncate(time.Second))(legacyCCBillMember(alice, price, ccbillStored, "0812233445566778801", paid))
		feed.addRebill("0812233445566778801", paid.Add(-720*time.Hour))
		armDestructive(t, a, true)
		fleet := quietFleet(t, a.world)
		// The import's roster read can stamp provider_read_at and settle a queued read.
		eventually(t, func() bool {
			jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.ccbill_history").States(rivertype.JobStateCompleted).First(1))
			require.NoError(t, err)
			return len(jobs.Jobs) > 0
		}, 20*time.Second, 20*time.Millisecond, "the import's CCBill history read settles before the decline")
		readsIdle(t, fleet)

		// CCBill declines the rebill and retries it on its own dates.
		a.clock.advanceTo(ccbillPaidThrough(paid).Add(time.Hour))
		status, body := ccbillNoticeTo(t, a, "945280", "0001", "RenewalFailure", map[string]any{"subscriptionId": ccbillStored, "transactionId": "0912233445566779911",
			"failureReason": "Insufficient funds", "failureCode": "BE-140", "renewalDate": paid.Format(time.DateOnly), "nextRetryDate": paid.Add(72 * time.Hour).Format(time.DateOnly)})
		require.Equal(t, http.StatusOK, status, body)
		sub := subscriptionState(t, a, onlySubscription(t, a.alpha, alice).ID, "past_due")
		require.Equal(t, "verified", subscriptionReadState(t, a.world, sub.ID))
		readsIdle(t, fleet)
		var scheduled int
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "invoices"}.Sanitize()+
			" WHERE subscription_id = $1 AND (next_collection_attempt_at IS NOT NULL OR dunning_wait IS NOT NULL)", sub.ID.UUID()).Scan(&scheduled))
		require.Zero(t, scheduled, "CCBill runs its own retries: OpenRails schedules none")

		// Its grace is 48 hours past its period's end or its last read.
		var grace *time.Time
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT GREATEST(current_period_ends_at, COALESCE(provider_read_at, current_period_ends_at)) + interval '48 hours' FROM "+
			pgx.Identifier{a.schema, "subscriptions"}.Sanitize()+" WHERE id = $1", sub.ID.UUID()).Scan(&grace))
		require.NotNil(t, grace)
		// Leave the post-grace read unanswered so access is checked in that state.
		sms.RequireCredentials("unavailable", "", false)
		asked := asks()
		a.clock.advanceTo(grace.Add(time.Minute))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		eventually(t, func() bool { return asks() > asked }, 20*time.Second, 20*time.Millisecond,
			"a grace that ended with no word from CCBill is a question to it, by id")
		eventually(t, func() bool {
			return subscriptionReadState(t, a.world, sub.ID) != "verified"
		}, 20*time.Second, 20*time.Millisecond, "the due pass moved it out of verified dunning")
		require.True(t, entitled(t, a.alpha, alice, "ccbill:member"), "an unanswered grace keeps access")
	})

	t.Run("OR-J16-S207/a-declined-solana-pull-is-dunned-on-its-renewal-invoice-and-the-retry-pull-pays-it", func(t *testing.T) {
		s := newSolanaWorld(t, true)
		_, sub := s.subscribe(t)
		due := *sub.CurrentPeriodEndsAt
		usdc := solanago.MustPublicKeyFromBase58(solanafake.DevnetUSDCMint)
		fleet := startFleet(t, s.world)
		settleOperations(t, fleet)
		// The wallet is empty when the period's pull is due: the chain refuses
		// the transfer, a decline the subscriber can fix.
		s.node.Fund(s.payer.PublicKey(), usdc, 0)
		s.clock.advanceTo(due.Add(pullMargin))
		wakeOperations(t, fleet)
		dunned := subscriptionState(t, s.authorityWorld, sub.ID, "past_due")
		require.NotNil(t, dunned.Dunning)
		require.NotNil(t, dunned.Dunning.InvoiceID, "the case is on the renewal invoice")
		require.NotNil(t, dunned.Dunning.NextRetryAt)
		invoice := dunned.Dunning.InvoiceID.UUID()
		c := mustInvoiceCase(t, s.world, invoice)
		require.Equal(t, "open", c.status)
		require.True(t, c.periodStart.Equal(due), "the declined period's bill: %s", c.periodStart)
		require.Equal(t, 1, *c.declines)
		require.NotNil(t, c.next)
		require.True(t, c.next.Equal(*dunned.Dunning.NextRetryAt))
		settleOperations(t, fleet)

		// The next pull is that retry.
		var nextPull time.Time
		require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT next_attempt_at FROM "+pgx.Identifier{s.schema, "actions"}.Sanitize()+
			" WHERE subscription_id = $1 AND intent_type = 'solana_pull' AND status = 'pending'", sub.ID.UUID()).Scan(&nextPull))
		require.True(t, nextPull.Equal(c.next.Add(pullMargin)), "the pull is due at the case's retry: %s, %s", nextPull, c.next)

		// Funded again, the retry pulls and pays the period's invoice.
		s.node.Fund(s.payer.PublicKey(), usdc, 90_000_000)
		s.clock.advanceTo(nextPull)
		wakeOperations(t, fleet)
		eventually(t, func() bool {
			current, err := s.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && current.Status == billing.SubscriptionActive && current.CurrentPeriodEndsAt.After(due)
		}, 20*time.Second, 20*time.Millisecond, "the retry pull renews the member")
		settleOperations(t, fleet)
		require.Equal(t, "paid", mustInvoiceCase(t, s.world, invoice).status, "the pull that pays the period settles its dunned invoice")
		require.EqualValues(t, 20_000_000, s.node.Balance(s.treasury.PublicKey(), usdc), "the subscribe payment and one renewal")
	})

	t.Run("OR-J16-S208/a-renewals-wait-ends-on-its-invoice", func(t *testing.T) {
		// A held outcome's wait and its end once armed: OR-J16-S56.
		t.Run("payment-method", func(t *testing.T) {
			a, p, sub := purchasedMembership(t, 7*24)
			enableLifecycleMaintenance(t, a)
			due := *sub.CurrentPeriodEndsAt
			p.core.SetDecline("4242", "lost_card")
			a.clock.advanceTo(due)
			fleet := startFleet(t, a.world)
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			waiting := subscriptionSubState(t, a, sub.ID, "past_due", "awaiting_method")
			require.NotNil(t, waiting.Dunning)
			require.NotNil(t, waiting.Dunning.InvoiceID)
			invoice := waiting.Dunning.InvoiceID.UUID()
			c := mustInvoiceCase(t, a.world, invoice)
			require.NotNil(t, c.wait)
			require.Equal(t, "payment_method", *c.wait)
			require.Nil(t, c.next, "a wait schedules no retry")
			require.NotNil(t, c.endsAt)
			require.True(t, c.endsAt.Equal(*waiting.Dunning.FinalRetryAt), "the invoice holds the deadline the member is shown")
			a.clock.advanceTo(c.endsAt.Add(-time.Microsecond))
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			subscriptionSubState(t, a, sub.ID, "past_due", "awaiting_method")
			a.clock.Advance(time.Microsecond)
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			subscriptionState(t, a, sub.ID, "ended")
			ended := mustInvoiceCase(t, a.world, invoice)
			require.Nil(t, ended.wait, "the ended case waits for nothing")
			require.Nil(t, ended.endsAt)
			require.Len(t, p.effects(t), 1)
		})
		t.Run("advice", func(t *testing.T) {
			a, p, sub := purchasedMembership(t, 7*24)
			enableLifecycleMaintenance(t, a)
			due := *sub.CurrentPeriodEndsAt
			renewal := due.Add(7 * 24 * time.Hour)
			p.core.SetDecline("4242", "insufficient_funds")
			// Ten days, past the weekly renewal: no retry may run before it.
			p.core.SetAdvice("4242", stripemock.Advice{NetworkAdviceCode: "30", NetworkDeclineCode: "51"})
			a.clock.advanceTo(due)
			fleet := startFleet(t, a.world)
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			awaitAttempt(t, a, sub.ID, "rebill")
			deferred := subscriptionState(t, a, sub.ID, "past_due")
			require.NotNil(t, deferred.Dunning)
			require.NotNil(t, deferred.Dunning.InvoiceID)
			invoice := deferred.Dunning.InvoiceID.UUID()
			c := mustInvoiceCase(t, a.world, invoice)
			require.NotNil(t, c.wait)
			require.Equal(t, "advice", *c.wait)
			require.Nil(t, c.next)
			require.NotNil(t, c.advised, "the advice that deferred it")
			require.NotNil(t, c.endsAt)
			require.True(t, c.endsAt.Equal(renewal), "the wait ends at the next renewal")
			awaitDeferredToRenewal(t, a, fleet, sub.ID, renewal, 0)
			ended := mustInvoiceCase(t, a.world, invoice)
			require.Nil(t, ended.wait)
			require.Nil(t, ended.endsAt)
		})
	})

	t.Run("OR-J16-S209/a-policy-edit-moves-dunned-members-access-onto-its-access-during-dunning", func(t *testing.T) {
		a, p, sub := purchasedMembershipWith(t, 7*24)
		p.core.SetDecline("4242", "insufficient_funds")
		a.clock.advanceTo(*sub.CurrentPeriodEndsAt)
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		subscriptionState(t, a, sub.ID, "past_due")
		require.True(t, entitled(t, a.alpha, sub.CustomerID, "membership:paid"), "the built-in policy keeps access while dunning")
		set := func(access billing.DunningAccess) {
			t.Helper()
			policy := billing.DunningPolicy{AccessDuringDunning: access}
			redeclare(t, a.world, "alpha", func(m *billing.MerchantDeclaration) { m.DunningPolicy = &policy })
			followed(t, fleet)
		}
		// Suspended: the open case's member loses its dunning access at once.
		set(billing.DunningAccessSuspend)
		eventually(t, func() bool { return !entitled(t, a.alpha, sub.CustomerID, "membership:paid") }, 20*time.Second, 20*time.Millisecond,
			"suspend ends a dunned member's access")
		subscriptionState(t, a, sub.ID, "past_due")
		// Kept again: it is granted back.
		set(billing.DunningAccessKeep)
		eventually(t, func() bool { return entitled(t, a.alpha, sub.CustomerID, "membership:paid") }, 20*time.Second, 20*time.Millisecond,
			"keep grants it back")
		require.Len(t, p.effects(t), 1, "a policy edit charges nothing")
	})

	t.Run("OR-J16-S220/a-held-renewal-policy-edit-to-suspend-ends-held-members-access-at-the-allowance", func(t *testing.T) {
		a, p, sub := purchasedMembershipWith(t, 7*24)
		due := *sub.CurrentPeriodEndsAt
		fleet := startFleet(t, a.world)
		settle(t, fleet, "openrails.customer_converge")
		policy := billing.DunningPolicy{AccessWhileRenewalHeld: billing.DunningAccessSuspend}
		redeclare(t, a.world, "alpha", func(m *billing.MerchantDeclaration) { m.DunningPolicy = &policy })
		followed(t, fleet)

		_, err := a.alpha.Merchant().UpdateControls(t.Context(), ops.UpdateMerchantControlsParams{Writes: catalog.Value(ops.ProviderWritesLimited), Reason: "hold the renewal"})
		require.NoError(t, err)
		// The weekly membership's allowance lasts 16h48m past due.
		a.clock.advanceTo(due.Add(2 * time.Hour))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		require.True(t, entitled(t, a.alpha, sub.CustomerID, "membership:paid"), "access holds within the allowance")
		a.clock.advanceTo(due.Add(48 * time.Hour))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		require.False(t, entitled(t, a.alpha, sub.CustomerID, "membership:paid"), "access ends after the allowance")
		require.Len(t, p.effects(t), 1, "the held renewal never charges")
	})

	t.Run("OR-J16-S221/a-held-renewal-policy-edit-to-keep-restores-held-members-access", func(t *testing.T) {
		a, p, sub := purchasedMembershipWith(t, 7*24, suspendHeld)
		due := *sub.CurrentPeriodEndsAt
		fleet := startFleet(t, a.world)
		_, err := a.alpha.Merchant().UpdateControls(t.Context(), ops.UpdateMerchantControlsParams{Writes: catalog.Value(ops.ProviderWritesLimited), Reason: "hold the renewal"})
		require.NoError(t, err)
		a.clock.advanceTo(due.Add(48 * time.Hour))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		require.False(t, entitled(t, a.alpha, sub.CustomerID, "membership:paid"), "access has ended after the allowance")

		settle(t, fleet, "openrails.customer_converge")
		policy := billing.DunningPolicy{AccessWhileRenewalHeld: billing.DunningAccessKeep}
		redeclare(t, a.world, "alpha", func(m *billing.MerchantDeclaration) { m.DunningPolicy = &policy })
		followed(t, fleet)
		eventually(t, func() bool { return entitled(t, a.alpha, sub.CustomerID, "membership:paid") }, 20*time.Second, 20*time.Millisecond,
			"keep restores the held member's access")
		require.Len(t, p.effects(t), 1, "the held renewal never charges")
	})

	t.Run("OR-J16-S222/a-held-renewal-policy-edit-leaves-a-renewing-member-untouched", func(t *testing.T) {
		a, p, sub := purchasedMembershipWith(t, 7*24)
		due := *sub.CurrentPeriodEndsAt
		fleet := startFleet(t, a.world)
		settle(t, fleet, "openrails.customer_converge")
		policy := billing.DunningPolicy{AccessWhileRenewalHeld: billing.DunningAccessSuspend}
		redeclare(t, a.world, "alpha", func(m *billing.MerchantDeclaration) { m.DunningPolicy = &policy })
		followed(t, fleet)
		require.True(t, entitled(t, a.alpha, sub.CustomerID, "membership:paid"), "the edit preserves access mid-period")

		a.clock.advanceTo(nextHour(due))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		renewalSettled(t, a, p, sub, due)
		require.True(t, entitled(t, a.alpha, sub.CustomerID, "membership:paid"), "access continues after renewal")
	})

	t.Run("OR-J26-S92/smart-dunning-snaps-soft-declines-to-payday-and-local-morning-windows-and-recovers", func(t *testing.T) {
		a, p, customer := usageBillingWorld(t, false)
		nyLoc, err := time.LoadLocation("America/New_York")
		require.NoError(t, err)
		// Put the decline at noon on a Monday or Tuesday the 23rd. The 25th's
		// local morning fits even the shorter threshold invoice's retry window.
		local := a.clock.Now().In(nyLoc)
		declineDay := time.Date(local.Year(), local.Month()+2, 23, 12, 0, 0, 0, nyLoc)
		for declineDay.Weekday() != time.Monday && declineDay.Weekday() != time.Tuesday {
			declineDay = declineDay.AddDate(0, 1, 0)
		}
		a.clock.advanceTo(declineDay.Add(-30 * 24 * time.Hour))
		// alice holds a monthly engine membership on NMI with a NYC billing ZIP (10001 -> America/New_York).
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "smart-monthly-membership", DisplayName: "Smart monthly membership", Entitlements: []string{"smart:member"},
		})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: product.ID, Key: "smart-monthly", Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(30 * 24), AccessDurationHours: ptr(30 * 24)},
		})
		require.NoError(t, err)
		input := billing.CreateMyCheckoutSessionParams{
			Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(decUSD(10_000_000)), Reusable: ptr(true),
			Payment: &billing.PaymentParams{Token: p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), BillingDetails: billedTo("US", "10001")},
		}
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "smart-monthly-membership"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		bought := paidCheckoutInvoice(t, a, raw)
		require.NotNil(t, bought.Lines[0].SubscriptionID)
		sub, err := a.alpha.Subscriptions().Get(t.Context(), *bought.Lines[0].SubscriptionID)
		require.NoError(t, err)
		due := *sub.CurrentPeriodEndsAt

		// Advance to renewal due, trigger usage threshold invoice as well, and decline both with insufficient_funds (NMI 202).
		p.core.SetDecline("4242", "202")
		a.clock.advanceTo(due)
		settleUsage(t, a.alpha, streamMintedAt(a.clock.Now()), usageInput(customer, "smart-payday-usage", 3))
		a.clock.Advance(time.Second)
		fleet := quietFleet(t, a.world)

		var rid, uid uuid.UUID
		cases := func(ctx context.Context) (renewal, usageInv invoiceCase, err error) {
			invoicesTbl := pgx.Identifier{a.schema, "invoices"}.Sanitize()
			if err = a.pool.QueryRow(ctx, "SELECT id FROM "+invoicesTbl+" WHERE subscription_id = $1 AND origin = 'subscription' AND subscription_bill_kind = 'renewal' AND period_starts_at = $2",
				sub.ID.UUID(), due).Scan(&rid); err != nil {
				return renewal, usageInv, err
			}
			if err = a.pool.QueryRow(ctx, "SELECT id FROM "+invoicesTbl+" WHERE customer_id = $1 AND origin = 'usage'", customer.UUID()).Scan(&uid); err != nil {
				return renewal, usageInv, err
			}
			if renewal, err = readInvoiceCase(ctx, a.world, rid); err != nil {
				return renewal, usageInv, err
			}
			usageInv, err = readInvoiceCase(ctx, a.world, uid)
			return renewal, usageInv, err
		}

		declinedAt := a.clock.Now()
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		var renewal, usageInv invoiceCase
		eventually(t, func() bool {
			var cerr error
			renewal, usageInv, cerr = cases(context.Background())
			return cerr == nil && renewal.declines != nil && usageInv.declines != nil &&
				*renewal.declines == 1 && *usageInv.declines == 1 &&
				renewal.next != nil && usageInv.next != nil
		}, 20*time.Second, 20*time.Millisecond, "both renewal and usage invoice record smart payday retry")

		for _, c := range []invoiceCase{renewal, usageInv} {
			require.NotNil(t, c.retryReason)
			require.Equal(t, string(billing.DunningRetryReasonPaydayWindow), *c.retryReason)
			require.NotNil(t, c.scheduledWindow)
			require.Contains(t, *c.scheduledWindow, "America/New_York")
			require.Contains(t, *c.scheduledWindow, "(payday)")
			require.True(t, c.next.Sub(declinedAt) > 24*time.Hour, "smart payday retry must stay >24h after decline")

			retry := c.next.In(nyLoc)
			require.Equal(t, declineDay.AddDate(0, 0, 2).Format(time.DateOnly), retry.Format(time.DateOnly), "the retry lands on the 25th payday")
			require.GreaterOrEqual(t, retry.Hour(), 7)
			require.Less(t, retry.Hour(), 10)
		}

		// Public read models expose retry_reason and scheduled_window on subscription dunning and usage invoice.
		subView, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionPastDue, subView.Status)
		require.NotNil(t, subView.Dunning)
		require.NotNil(t, subView.Dunning.RetryReason)
		require.Equal(t, billing.DunningRetryReasonPaydayWindow, *subView.Dunning.RetryReason)
		require.NotNil(t, subView.Dunning.ScheduledWindow)
		require.Contains(t, *subView.Dunning.ScheduledWindow, "(payday)")

		invView, err := a.alpha.Invoices().Get(t.Context(), billing.InvoiceID(uid))
		require.NoError(t, err)
		require.NotNil(t, invView.Usage)
		require.NotNil(t, invView.Usage.RetryReason)
		require.Equal(t, billing.DunningRetryReasonPaydayWindow, *invView.Usage.RetryReason)
		require.NotNil(t, invView.Usage.ScheduledWindow)
		require.Contains(t, *invView.Usage.ScheduledWindow, "(payday)")

		// Advance past both payday morning retries, clear decline, and verify both settle.
		later := *renewal.next
		if usageInv.next.After(later) {
			later = *usageInv.next
		}
		a.clock.advanceTo(later.Add(time.Minute))
		p.core.SetDecline("4242", "")
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		eventually(t, func() bool {
			r, u, cerr := cases(context.Background())
			return cerr == nil && r.status == "paid" && u.status == "paid"
		}, 20*time.Second, 20*time.Millisecond, "both bills settle on the smart payday retry")
		subscriptionState(t, a, sub.ID, "active")

		t.Run("weekend-morning-retry-is-labelled-on-the-invoice", func(t *testing.T) {
			a, p, customer := usageBillingWorld(t, false)
			local := a.clock.Now().In(nyLoc)
			friday := time.Date(local.Year(), local.Month(), local.Day(), 12, 0, 0, 0, nyLoc)
			for !friday.After(local) || friday.Weekday() != time.Friday {
				friday = friday.AddDate(0, 0, 1)
			}
			a.clock.advanceTo(friday)
			p.core.SetDecline("4242", "202")
			oneUsage(t, a.alpha, usageInput(customer, "weekend-morning-usage", 3))
			a.clock.Advance(time.Second)
			fleet := quietFleet(t, a.world)
			runUsageDue(t, fleet)
			invoice := oneUsageInvoice(t, a, customer)
			var c invoiceCase
			eventually(t, func() bool {
				var err error
				c, err = readInvoiceCase(t.Context(), a.world, invoice.ID.UUID())
				return err == nil && c.next != nil && c.declines != nil && *c.declines == 1
			}, 20*time.Second, 20*time.Millisecond, "the decline schedules a retry")
			retry := c.next.In(nyLoc)
			require.Equal(t, time.Sunday, retry.Weekday())
			require.GreaterOrEqual(t, retry.Hour(), 7)
			require.Less(t, retry.Hour(), 10)
			invoice = oneUsageInvoice(t, a, customer)
			require.NotNil(t, invoice.Usage.ScheduledWindow)
			require.Contains(t, *invoice.Usage.ScheduledWindow, "(weekend_morning)")
			require.Nil(t, invoice.Usage.RetryReason)
		})

		t.Run("transient-stripe-refusal-honors-mac-25", func(t *testing.T) {
			a, p, customer, _ := stripeUsageBillingWorld(t)
			p.core.SetDecline("4242", "processing_error")
			p.core.SetAdvice("4242", stripemock.Advice{NetworkAdviceCode: "25"})
			oneUsage(t, a.alpha, usageInput(customer, "usage-outage-mac-25", 3))
			a.clock.Advance(time.Second)
			declinedAt := a.clock.Now()
			fleet := quietFleet(t, a.world)
			runUsageDue(t, fleet)
			invoice := oneUsageInvoice(t, a, customer)
			var attempts *billing.ListPage[billing.PaymentAttempt]
			eventually(t, func() bool {
				var err error
				attempts, err = invoke[*billing.ListPage[billing.PaymentAttempt]](t.Context(), a.alpha, "ListPaymentAttempts", billing.PaymentAttemptListParams{InvoiceID: invoice.ID})
				return err == nil && len(attempts.Items) > 0
			}, 20*time.Second, 50*time.Millisecond, "the first usage collection must record the Stripe refusal")
			require.Len(t, attempts.Items, 1)
			require.Equal(t, billing.DeclineProcessingError, attempts.Items[0].Reason)
			require.Equal(t, "25", attempts.Items[0].NetworkAdviceCode)
			invoice = oneUsageInvoice(t, a, customer)
			require.NotNil(t, invoice.Usage.NextCollectionAttemptAt)
			require.GreaterOrEqual(t, invoice.Usage.NextCollectionAttemptAt.Sub(attempts.Items[0].AttemptedAt), 24*time.Hour)
			a.clock.advanceTo(declinedAt.Add(2 * time.Hour))
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			settleOperations(t, fleet)
			require.Len(t, p.core.Submitted("/v1/payment_intents"), 1)
		})
	})

	t.Run("OR-J26-S93/smart-dunning-uses-exponential-issuer-outage-backoff-while-hard-declines-stop-immediately", func(t *testing.T) {
		a, p, _ := usageBillingWorld(t, false)
		enableLifecycleMaintenance(t, a)
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "smart-outage-membership", DisplayName: "Smart outage membership", Entitlements: []string{"smart:outage"},
		})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: product.ID, Key: "smart-outage-monthly", Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(30 * 24), AccessDurationHours: ptr(30 * 24)},
		})
		require.NoError(t, err)
		input := billing.CreateMyCheckoutSessionParams{
			Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(decUSD(10_000_000)), Reusable: ptr(true),
			Payment: &billing.PaymentParams{Token: p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), BillingDetails: billedTo("US", "10001")},
		}
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "smart-outage-membership"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		bought := paidCheckoutInvoice(t, a, raw)
		require.NotNil(t, bought.Lines[0].SubscriptionID)
		sub, err := a.alpha.Subscriptions().Get(t.Context(), *bought.Lines[0].SubscriptionID)
		require.NoError(t, err)
		due := *sub.CurrentPeriodEndsAt
		method := chargedCard(t, a, sub)

		a.clock.advanceTo(due)
		// NMI 200 + ISO issuer code 19 ("re-enter transaction" / try_again_later -> Transient=true).
		p.core.SetDecline("4242", "200")
		p.core.SetIssuerCode("4242", "19")
		fleet := startFleet(t, a.world)

		readRenewal := func(ctx context.Context) (invoiceCase, error) {
			var rid uuid.UUID
			invoicesTbl := pgx.Identifier{a.schema, "invoices"}.Sanitize()
			if err := a.pool.QueryRow(ctx, "SELECT id FROM "+invoicesTbl+" WHERE subscription_id = $1 AND origin = 'subscription' AND subscription_bill_kind = 'renewal' AND period_starts_at = $2",
				sub.ID.UUID(), due).Scan(&rid); err != nil {
				return invoiceCase{}, err
			}
			return readInvoiceCase(ctx, a.world, rid)
		}

		// Smart transient backoff ladder: 1h -> 4h -> 12h (+ [0,15)m deterministic jitter), consuming 0 declines.
		for stepIdx, wantMin := range []time.Duration{1 * time.Hour, 4 * time.Hour, 12 * time.Hour} {
			stepAt := a.clock.Now()
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			var c invoiceCase
			eventually(t, func() bool {
				var cerr error
				c, cerr = readRenewal(context.Background())
				return cerr == nil && c.transient != nil && *c.transient == stepIdx+1 && c.declines != nil && *c.declines == 0 && c.next != nil
			}, 20*time.Second, 20*time.Millisecond, "smart issuer outage backoff step")

			if stepIdx == 1 {
				sameInstant(t, due.Add(24*time.Hour), *c.next)
				require.Nil(t, c.retryReason)
				a.clock.advanceTo(c.next.Add(time.Second))
				continue
			}
			require.NotNil(t, c.retryReason)
			require.Equal(t, string(billing.DunningRetryReasonIssuerOutageBackoff), *c.retryReason)
			require.NotNil(t, c.scheduledWindow)
			require.Contains(t, *c.scheduledWindow, "(issuer_outage)")

			gap := c.next.Sub(stepAt)
			require.GreaterOrEqual(t, gap, wantMin-time.Minute, "step %d gap %v below %v", stepIdx+1, gap, wantMin)
			require.LessOrEqual(t, gap, wantMin+16*time.Minute, "step %d gap %v above %v+15m jitter", stepIdx+1, gap, wantMin)

			if stepIdx == 0 {
				var bill uuid.UUID
				require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT id FROM "+pgx.Identifier{a.schema, "invoices"}.Sanitize()+
					" WHERE merchant_id=$1 AND subscription_id=$2 AND period_starts_at=$3",
					a.alpha.MerchantID().UUID(), sub.ID.UUID(), due).Scan(&bill))
				for range 8 {
					seedInvoiceAuthorization(t, a.world, billing.InvoiceID(bill), method, sub.PSPID, billing.RailNMI, due, map[string]any{"declined": true})
				}
			}
			a.clock.advanceTo(c.next.Add(time.Second))
		}

		// Hard non-recoverable decline (NMI 252 stolen_card) terminates immediately with zero retries scheduled.
		p.core.SetDecline("4242", "252")
		p.core.SetIssuerCode("4242", "")
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		eventually(t, func() bool {
			got, gerr := a.alpha.Subscriptions().Get(context.Background(), sub.ID)
			return gerr == nil && got.Status == billing.SubscriptionEnded
		}, 20*time.Second, 20*time.Millisecond, "hard decline stops smart retries immediately")
		finalCase, err := readRenewal(t.Context())
		require.NoError(t, err)
		require.Nil(t, finalCase.next)
		require.Nil(t, finalCase.retryReason)
		require.Nil(t, finalCase.scheduledWindow)
	})
}
