//go:build integration

package critical_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/nmimock"
)

// newResumedEnds is newNMIEnds whose world takes configure.
func newResumedEnds(t *testing.T, configure ...func(*world)) *nmiEnds {
	t.Helper()
	a, p := newNMIWorld(t, configure...)
	sub := nmiMembershipOn(t, a, p, catalog.Field[int]{})
	armDestructive(t, a, true)
	schedule := *sub.RailSubscriptionID
	return &nmiEnds{a: a, p: p, sub: sub, schedule: schedule, vault: p.core.Schedule(schedule).Vault, due: *sub.CurrentPeriodEndsAt}
}

// resumedBudget declares alpha's resumed dunning attempts a day.
func resumedBudget(perDay int) func(*world) {
	return func(w *world) {
		m := cfgMerchant(w.cfg, "alpha")
		m.ResumedAttemptsPerDay = &perDay
		setCfgMerchant(&w.cfg, "alpha", m)
	}
}

// pause is OpenRails collecting nothing from the schedule's renewal on, for
// weeks more, while NMI's schedule declines each renewal with code. It
// returns the renewal NMI's schedule is in when collection resumes.
func (n *nmiEnds) pause(t *testing.T, weeks int, code string) time.Time {
	t.Helper()
	n.p.core.EditVault(n.vault, func(v *nmimock.Vault) { v.Card.Decline = code })
	n.a.clock.advanceTo(n.due.Add(time.Duration(weeks)*7*24*time.Hour + 25*time.Hour))
	require.Len(t, n.p.core.RunDue(), weeks+1, "NMI declines every renewal of the pause")
	require.NoError(t, n.p.persist(t.Context()))
	return n.p.core.Schedule(n.schedule).NextBilling.Add(-7 * 24 * time.Hour)
}

// reads is how many reads NMI has served.
func (n *nmiEnds) reads() int {
	total := 0
	for _, count := range n.p.core.Reads() {
		total += count
	}
	return total
}

// card sets what the card answers OpenRails' next attempt: "" approves.
func (n *nmiEnds) card(code string) {
	n.p.core.EditVault(n.vault, func(v *nmimock.Vault) { v.Card.Decline = code })
}

// importBob lands bob's weekly NMI schedule on alice's price, paid once now,
// as a host's book NMI's read settles, and returns it and its vault.
func (n *nmiEnds) importBob(t *testing.T) (*billing.Subscription, string) {
	t.Helper()
	a, p := n.a, n.p
	customer := billing.CustomerID(uuid.MustParse(a.bob.ID))
	book := billing.DeclaredBilling{AsOf: a.clock.Now(), DefaultPSP: billing.PSPRef{Key: "nmi"}}
	schedule, _ := nmiMember(t, p, &book, *n.sub.PriceID, customer, "bob-nmi-membership")
	imported, err := a.alpha.Merchant().Import(t.Context(), book)
	require.NoError(t, err)
	require.Empty(t, imported.Blocked, "%+v", imported.Reasons)
	require.Contains(t, imported.Imported, "bob-nmi-membership")
	settleImport(t, a.world)
	sub := onlySubscription(t, a.alpha, customer)
	require.Equal(t, billing.SubscriptionActive, sub.Status, "NMI's read settles bob's schedule")
	return &sub, p.core.Schedule(schedule).Vault
}

// rebills counts the subscription's dunning attempts OpenRails admitted.
func (n *nmiEnds) rebills(t *testing.T, id billing.SubscriptionID) int {
	t.Helper()
	var count int
	require.NoError(t, n.a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{n.a.schema, "actions"}.Sanitize()+
		" WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = 'manual_rebill'", n.a.alpha.MerchantID().UUID(), id.UUID()).Scan(&count))
	return count
}

func TestResumedCollection(t *testing.T) {
	t.Run("OR-J16-S80/a-renewal-declined-during-a-pause-is-dunned-from-the-first-own-attempt", func(t *testing.T) {
		n := newResumedEnds(t)
		current := n.pause(t, 4, "202")
		read := n.reads()
		fleet := startFleet(t, n.a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		resumed := subscriptionState(t, n.a, n.sub.ID, "past_due")
		require.Greater(t, n.reads(), read, "NMI is read first")
		require.Empty(t, n.p.charges(), "nothing is charged on the record from before the pause")
		sameInstant(t, current, *resumed.CurrentPeriodEndsAt, "the weeks missed are passed over: the case collects NMI's current renewal")
		require.NotNil(t, resumed.Dunning)
		require.Zero(t, resumed.Dunning.Attempts, "the declines before the pause spend none of the case")
		require.True(t, entitled(t, n.a.alpha, n.sub.CustomerID, "nmi:member"), "the member keeps access while the case runs")

		// OpenRails' own attempts: the first, then the weekly schedule's
		// retries a day and two days after it, then the end.
		first := n.a.clock.Now()
		n.dunToEnd(t, fleet)
		ended, err := n.a.alpha.Subscriptions().Get(t.Context(), n.sub.ID)
		require.NoError(t, err)
		require.Equal(t, 3, n.intents(t, "manual_rebill", ""), "the first own attempt and the schedule's two retries")
		require.Len(t, n.p.charges(), 3)
		require.False(t, ended.EndedAt.Before(first.Add(48*time.Hour)), "the case's window ran from the first own attempt")
		require.Equal(t, billing.EndReasonDunningExhausted, *ended.EndReason)
		require.Equal(t, 1, n.intents(t, "provider_cancel", ""), "the failed case stops NMI's schedule")
	})

	t.Run("OR-J16-S229/a-fresh-decline-restarts-budgeted-retries-after-discard", func(t *testing.T) {
		n := newResumedEnds(t)
		n.pause(t, 4, "202")
		a := n.a
		limited := ops.ProviderWritesLimited
		setMerchantControls(t, a, &limited, nil, "stage the resumed retry")
		fleet := quietFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		first := subscriptionState(t, a, n.sub.ID, "past_due")
		require.NotNil(t, first.Dunning)
		require.NotNil(t, first.Dunning.NextRetryAt)
		if first.Dunning.NextRetryAt.After(a.clock.Now()) {
			a.clock.advanceTo(first.Dunning.NextRetryAt.Add(time.Minute))
		}
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		settleOperations(t, fleet)
		pending := opsOf(t, a.world, "manual_rebill")
		require.Len(t, pending, 1)
		require.Equal(t, "pending", pending[0].Status)

		// Hold the rows a staff cancellation locks first. A concurrent
		// discard must wait without locking the action the cancel supersedes.
		tx, err := a.pool.Begin(t.Context())
		require.NoError(t, err)
		defer tx.Rollback(t.Context())
		var pid int32
		require.NoError(t, tx.QueryRow(t.Context(), "SELECT pg_backend_pid()").Scan(&pid))
		for _, row := range []struct {
			table string
			id    uuid.UUID
		}{{"customers", n.sub.CustomerID.UUID()}, {"subscriptions", n.sub.ID.UUID()}} {
			_, err := tx.Exec(t.Context(), "SELECT id FROM "+pgx.Identifier{a.schema, row.table}.Sanitize()+
				" WHERE merchant_id = $1 AND id = $2 FOR NO KEY UPDATE", a.alpha.MerchantID().UUID(), row.id)
			require.NoError(t, err)
		}
		discarded := make(chan error, 1)
		go func() {
			result, err := a.alpha.Merchant().DiscardPendingActions(t.Context(), billing.DiscardPendingActionsParams{
				Items:  []billing.PendingActionRef{{ID: pending[0].ID.String(), Source: billing.PendingActionSourceAction}},
				Reason: "discard the resumed retry",
			})
			if err == nil && len(result.Discarded) != 1 {
				err = fmt.Errorf("discarded %d actions, want 1", len(result.Discarded))
			}
			discarded <- err
		}()
		eventually(t, func() bool {
			var waiting bool
			require.NoError(t, a.pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
				WHERE $1 = ANY(pg_blocking_pids(pid)) AND (query LIKE '%LockActionCustomers%' OR query LIKE '%StallDiscardedRenewals%'))`, pid).Scan(&waiting))
			return waiting
		}, 5*time.Second, 20*time.Millisecond, "the discard waits for the staff cancel's locks")
		_, err = tx.Exec(t.Context(), "SELECT id FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
			" WHERE merchant_id = $1 AND id = $2 FOR NO KEY UPDATE NOWAIT", a.alpha.MerchantID().UUID(), pending[0].ID)
		require.NoError(t, err, "staff cancellation can acquire the pending action")
		require.NoError(t, tx.Commit(t.Context()))
		select {
		case err := <-discarded:
			require.NoError(t, err)
		case <-time.After(10 * time.Second):
			t.Fatal("discard stayed blocked after the locks were released")
		}
		stalled := subscriptionState(t, a, n.sub.ID, "past_due")
		require.NotNil(t, stalled.Dunning)
		require.Nil(t, stalled.Dunning.NextRetryAt)

		full := ops.ProviderWritesFull
		setMerchantControls(t, a, &full, nil, "enable recovery")
		a.clock.Advance(time.Minute)
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+n.sub.ID.String()+"/retry-now",
			a.aliceToken, billing.RetrySubscriptionNowParams{}, map[string]string{"Idempotency-Key": "retry-after-discard"})
		require.Equal(t, http.StatusPaymentRequired, status, string(raw))
		recovered := subscriptionState(t, a, n.sub.ID, "past_due")
		require.NotNil(t, recovered.Dunning)
		require.NotNil(t, recovered.Dunning.NextRetryAt)
		a.clock.advanceTo(recovered.Dunning.NextRetryAt.Add(time.Minute))
		n.card("")
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		wakeOperations(t, fleet)
		settleOperations(t, fleet)
		subscriptionState(t, a, n.sub.ID, "active")
		require.Equal(t, 3, n.rebills(t, n.sub.ID), "discarded, customer-initiated, and budgeted retry")
	})

	t.Run("OR-J16-S81/a-do-not-retry-answer-ends-a-resumed-case-at-once", func(t *testing.T) {
		n := newResumedEnds(t)
		n.pause(t, 4, "202")
		fleet := startFleet(t, n.a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		subscriptionState(t, n.a, n.sub.ID, "past_due")
		n.card("252") // stolen
		n.a.clock.Advance(time.Minute)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		wakeOperations(t, fleet)
		ended := subscriptionState(t, n.a, n.sub.ID, "ended")
		require.Equal(t, billing.EndReasonDunningExhausted, *ended.EndReason)
		require.Equal(t, 1, n.intents(t, "manual_rebill", ""), "a stolen card is never tried again")
		require.Equal(t, 1, n.intents(t, "provider_cancel", ""))
	})

	t.Run("OR-J16-S82/a-resumed-case-charges-only-the-current-period", func(t *testing.T) {
		n := newResumedEnds(t)
		current := n.pause(t, 4, "202")
		fleet := startFleet(t, n.a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		subscriptionState(t, n.a, n.sub.ID, "past_due")
		n.card("")
		n.a.clock.Advance(time.Minute)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		wakeOperations(t, fleet)
		paid := subscriptionState(t, n.a, n.sub.ID, "active")
		sameInstant(t, current, *paid.CurrentPeriodStartsAt, "the charge pays NMI's current period")
		sameInstant(t, n.p.core.Schedule(n.schedule).NextBilling, *paid.CurrentPeriodEndsAt, "it ends where NMI charges the next one")
		n.p.money(t, 2, 2000) // the import's sale and one charge for all the weeks missed
		require.Equal(t, 1, n.intents(t, "manual_rebill", ""))
		require.True(t, entitled(t, n.a.alpha, n.sub.CustomerID, "nmi:member"))
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), n.a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: n.sub.CustomerID})
		require.NoError(t, err)
		require.Len(t, payments.Items, 2)
	})

	t.Run("OR-J16-S83/a-subscription-unpaid-past-the-cutoff-ends-without-a-charge", func(t *testing.T) {
		n := newResumedEnds(t)
		n.pause(t, 27, "202") // last paid over six months before collection resumes
		fleet := startFleet(t, n.a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		ended := subscriptionState(t, n.a, n.sub.ID, "ended")
		require.Empty(t, n.p.charges(), "a charge so long after the last is never made")
		require.Equal(t, billing.EndReasonUnpaidCutoff, *ended.EndReason)
		require.Equal(t, "unpaid_past_resume_cutoff", cancelReason(t, n.a.world, n.a.alpha.MerchantID().UUID(), n.sub.ID.UUID()))
		require.Equal(t, 1, n.intents(t, "provider_cancel", ""), "NMI's schedule is stopped")
		eventually(t, func() bool { return n.intents(t, "provider_cancel", "succeeded") == 1 }, 20*time.Second, 50*time.Millisecond, "NMI confirms the stop")
		confirmed := subscriptionState(t, n.a, n.sub.ID, "ended")
		require.Equal(t, billing.EndReasonUnpaidCutoff, *confirmed.EndReason)
		require.Equal(t, "unpaid_past_resume_cutoff", cancelReason(t, n.a.world, n.a.alpha.MerchantID().UUID(), n.sub.ID.UUID()))
		require.False(t, entitled(t, n.a.alpha, n.sub.CustomerID, "nmi:member"))
		n.p.money(t, 1, 1000)
	})

	t.Run("OR-J16-S84/a-resumed-backlog-drains-under-the-daily-budget-most-recently-paid-first", func(t *testing.T) {
		// A 27-day cycle leaves room for three attempts per case before NMI's
		// 72-hour cutoff, even when the cases compete for the daily budget.
		const cycleDays = 27
		a, p := newNMIWorld(t, resumedBudget(1))
		p.core.AddPlan(nmimock.Plan{ID: "27-day", Name: "27 days", Amount: "10.00", Days: cycleDays})
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "nmi-membership", DisplayName: "NMI membership", Entitlements: []string{"nmi:member"}})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "nmi-27-day", PSP: "nmi", PlanID: "27-day", Currency: "USD"})
		require.NoError(t, err)
		armDestructive(t, a, true)

		start := a.clock.Now() // UTC midnight
		member := func(customer billing.CustomerID, source string) (billing.Subscription, string, string) {
			started := a.clock.Now()
			book := billing.DeclaredBilling{AsOf: started, DefaultPSP: billing.PSPRef{Key: "nmi"}}
			sched, _ := nmiMember(t, p, &book, price.ID, customer, source, func(s *nmimock.Schedule) {
				s.Plan = "27-day"
				s.Days = cycleDays
				s.NextBilling = started.Add(cycleDays * 24 * time.Hour)
			})
			imported, err := a.alpha.Merchant().Import(t.Context(), book)
			require.NoError(t, err)
			require.Empty(t, imported.Blocked, "%+v", imported.Reasons)
			settleImport(t, a.world)
			sub := onlySubscription(t, a.alpha, customer)
			require.Equal(t, billing.SubscriptionActive, sub.Status)
			return sub, sched, p.core.Schedule(sched).Vault
		}

		aliceSub, aliceSched, aliceVault := member(billing.CustomerID(uuid.MustParse(a.alice.ID)), "alice-nmi-membership")
		n := &nmiEnds{a: a, p: p, sub: &aliceSub, schedule: aliceSched, vault: aliceVault, due: *aliceSub.CurrentPeriodEndsAt}
		a.clock.Advance(5 * 24 * time.Hour)
		bobSub, _, bobVault := member(billing.CustomerID(uuid.MustParse(a.bob.ID)), "bob-nmi-membership") // paid five days after alice
		bob := &bobSub

		n.card("202")
		p.core.EditVault(bobVault, func(v *nmimock.Vault) { v.Card.Decline = "202" })
		a.clock.advanceTo(start.Add((2*cycleDays+6)*24*time.Hour + time.Hour))
		require.Len(t, p.core.RunDue(), 4, "NMI declines both schedules through the pause")
		require.NoError(t, p.persist(t.Context()))
		fleet := quietFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		subscriptionState(t, a, n.sub.ID, "past_due")
		subscriptionState(t, a, bob.ID, "past_due")

		// Both cases are due. Bob was paid more recently. On subsequent days
		// only a case whose smart retry is due can spend the budget.
		a.clock.Advance(time.Hour)
		cases := []struct {
			id       billing.SubscriptionID
			next     time.Time
			attempts int
		}{{id: bob.ID, next: a.clock.Now()}, {id: n.sub.ID, next: a.clock.Now()}}
		var aliceFirst time.Time
		for attempt := range 6 {
			winner := &cases[0]
			if winner.attempts == 3 || winner.next.After(a.clock.Now()) {
				winner = &cases[1]
			}
			require.Less(t, winner.attempts, 3)
			require.False(t, winner.next.After(a.clock.Now()))
			if winner.id == n.sub.ID && winner.attempts == 0 {
				aliceFirst = a.clock.Now()
			}
			winner.attempts++
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			settleOperations(t, fleet)
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			for _, c := range cases {
				require.Equal(t, c.attempts, n.rebills(t, c.id), "only the due case with priority charges on %s", a.clock.Now())
			}
			if winner.attempts < 3 {
				winner.next = scheduledRenewalRetry(t, a, winner.id, winner.attempts)
			}
			if attempt == 5 {
				break
			}
			var next time.Time
			for _, c := range cases {
				if c.attempts < 3 && (next.IsZero() || c.next.Before(next)) {
					next = c.next
				}
			}
			tomorrow := a.clock.nextLocalMidnight(time.UTC)
			if next.Before(tomorrow) {
				next = tomorrow
			}
			a.clock.advanceTo(next)
		}
		subscriptionState(t, a, bob.ID, "ended")
		subscriptionState(t, a, n.sub.ID, "ended")
		n.finishDelete(t, fleet)
		ended := subscriptionState(t, a, n.sub.ID, "ended")
		require.NotNil(t, ended.EndedAt)
		require.False(t, ended.EndedAt.Before(aliceFirst.Add(48*time.Hour)), "Alice's two retries were spaced from her first attempt (first %s, ended %s)", aliceFirst, ended.EndedAt)
		require.NotNil(t, ended.EndReason)
		require.Equal(t, billing.EndReasonDunningExhausted, *ended.EndReason)
		require.Len(t, p.charges(), 6, "six attempts on separate UTC days")
	})

	t.Run("OR-J16-S91/a-dunning-quote-owns-only-the-pending-change-it-quoted", func(t *testing.T) {
		n := newResumedEnds(t)
		n.pause(t, 4, "202")
		fleet := startFleet(t, n.a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		subscriptionState(t, n.a, n.sub.ID, "past_due")
		// A change to its own price, written as the pending columns are, is
		// due when the case's attempts are quoted.
		mid, id := n.a.alpha.MerchantID().UUID(), n.sub.ID.UUID()
		pend := func() {
			t.Helper()
			_, err := n.a.pool.Exec(t.Context(), "UPDATE "+booksTable(n.a.world, "subscriptions")+" SET pending_from_price_id = price_id, pending_price_id = price_id,"+
				" pending_effective_at = $3, pending_at = $3 WHERE merchant_id = $1 AND id = $2", mid, id, n.a.clock.Now())
			require.NoError(t, err)
		}
		owned := func() error {
			t.Helper()
			database, err := producerDB(n.a.pool, n.a.schema)
			require.NoError(t, err)
			return database.MerchantTx(merchant.WithID(t.Context(), n.a.alpha.MerchantID()), func(ctx context.Context, tx pgx.Tx) error {
				d := database.NewWithPgxTx(tx)
				sub, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, id)
				if err != nil {
					return err
				}
				return subscriptions.RefuseOwnedRebillTerms(ctx, d, sub)
			})
		}
		pend()
		n.a.clock.Advance(time.Minute)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		wakeOperations(t, fleet)
		eventually(t, func() bool {
			cur, err := n.a.alpha.Subscriptions().Get(t.Context(), n.sub.ID)
			return err == nil && cur.Dunning != nil && cur.Dunning.Attempts == 1
		}, 20*time.Second, 20*time.Millisecond, "the first own attempt declines")
		require.ErrorIs(t, owned(), subscriptions.ErrRebillTermsCommitted, "the declined quote owns the change it quoted")

		n.card("")
		declined, err := n.a.alpha.Subscriptions().Get(t.Context(), n.sub.ID)
		require.NoError(t, err)
		n.a.clock.advanceTo(declined.Dunning.NextRetryAt.Add(time.Minute))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		wakeOperations(t, fleet)
		paid := subscriptionState(t, n.a, n.sub.ID, "active")
		require.Nil(t, paid.ScheduledChange, "the paid retry applied the change")
		require.Equal(t, 1, n.intents(t, "manual_rebill", "succeeded"))
		var quoted int
		require.NoError(t, n.a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+booksTable(n.a.world, "actions")+
			" WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = 'manual_rebill' AND payload->'renewal' ? 'scheduled_change_at'", mid, id).Scan(&quoted))
		require.Equal(t, 2, quoted, "both attempts quoted the change")

		// The same change scheduled later is another: no quote owns it.
		n.a.clock.Advance(time.Minute)
		pend()
		require.NoError(t, owned(), "a quote of an applied change locks no later one")
	})

	t.Run("OR-J16-S92/an-nmi-dunning-attempt-within-three-days-of-the-next-rebill-waits-for-nmi-without-a-paid-period", func(t *testing.T) {
		n := newResumedEnds(t)
		comp, err := n.a.alpha.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{
			CustomerID: n.sub.CustomerID, ProductID: n.sub.ProductID, Hours: ptr(14 * 24), Reason: billing.GrantReasonComp,
		}}, openrails.WithIdempotencyKey("comp-over-the-missed-renewal"))
		require.NoError(t, err)
		require.Len(t, comp, 1)
		nextDue := n.pause(t, 4, "202").Add(7 * 24 * time.Hour)
		fleet := startFleet(t, n.a.world)
		// First let overdueRenewals + psp_reads observe the missed renewal and enter past_due.
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		before := subscriptionState(t, n.a, n.sub.ID, "past_due")
		require.NotNil(t, before.CurrentPeriodEndsAt)
		periodEnd := *before.CurrentPeriodEndsAt

		// Now advance inside the 72h proximity cutoff (2 days before NMI's next scheduled rebill).
		n.a.clock.advanceTo(nextDue.Add(-48 * time.Hour))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		settleOperations(t, fleet)

		sub := subscriptionState(t, n.a, n.sub.ID, "past_due")
		require.NotNil(t, sub.CurrentPeriodEndsAt)
		sameInstant(t, periodEnd, *sub.CurrentPeriodEndsAt)
		require.Zero(t, n.rebills(t, n.sub.ID), "no manual_rebill inside 72h of next scheduled rebill")
		require.Empty(t, n.p.charges(), "no NMI charge sent inside 72h cutoff")
		require.Zero(t, n.intents(t, "provider_cancel", ""), "NMI schedule must not be canceled on proximity pass-over")
		require.True(t, entitled(t, n.a.alpha, n.sub.CustomerID, "nmi:member"), "customer keeps access while awaiting NMI's imminent rebill")
		grants, err := invoke[*billing.ListPage[billing.EntitlementGrant]](t.Context(), n.a.alpha, "ListEntitlementGrants",
			billing.EntitlementGrantListParams{IDs: []billing.EntitlementGrantID{comp[0].ID}})
		require.NoError(t, err)
		require.Len(t, grants.Items, 1)
		sameInstant(t, comp[0].StartsAt, grants.Items[0].StartsAt)
		require.NotNil(t, grants.Items[0].EndsAt)
		sameInstant(t, *comp[0].EndsAt, *grants.Items[0].EndsAt)
	})

	t.Run("OR-J16-S226/under-suspend-a-passed-over-nmi-renewal-grants-no-access", func(t *testing.T) {
		n := newResumedEnds(t, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.MerchantSettings.DunningPolicy = &billing.DunningPolicy{AccessDuringDunning: billing.DunningAccessSuspend}
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		nextDue := n.pause(t, 4, "202").Add(7 * 24 * time.Hour)
		fleet := startFleet(t, n.a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		subscriptionState(t, n.a, n.sub.ID, "past_due")

		n.a.clock.advanceTo(nextDue.Add(-48 * time.Hour))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		settleOperations(t, fleet)

		subscriptionState(t, n.a, n.sub.ID, "past_due")
		require.False(t, entitled(t, n.a.alpha, n.sub.CustomerID, "nmi:member"), "access stays suspended while awaiting NMI's rebill")
		require.Zero(t, n.rebills(t, n.sub.ID), "no manual_rebill inside 72h of next scheduled rebill")
		require.Empty(t, n.p.charges(), "no NMI charge sent inside 72h cutoff")

		n.card("")
		// Let the provider wait expire so the billing pass reads the rebill.
		n.a.clock.advanceTo(nextDue.Add(49 * time.Hour))
		sales := n.p.core.RunDue()
		require.Len(t, sales, 1)
		require.Empty(t, sales[0].Declined)
		require.NoError(t, n.p.persist(t.Context()))
		runRegistered(t, fleet, "openrails.billing_pass", 1)

		paid := subscriptionState(t, n.a, n.sub.ID, "active")
		require.NotNil(t, paid.CurrentPeriodStartsAt)
		sameInstant(t, nextDue, *paid.CurrentPeriodStartsAt)
		require.True(t, entitled(t, n.a.alpha, n.sub.CustomerID, "nmi:member"), "NMI's approved rebill restores access")
	})

	t.Run("OR-J16-S228/keep-grace-ends-when-the-final-retry-declines-even-with-the-stop-disarmed", func(t *testing.T) {
		n := newResumedEnds(t)
		n.pause(t, 4, "202")
		fleet := quietFleet(t, n.a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		subscriptionState(t, n.a, n.sub.ID, "past_due")
		// Run through all retries before the final one (2 retries on a weekly
		// cycle: attempt 1 -> retry 1, attempt 2 -> final retry 2).
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		n.a.clock.advanceTo(scheduledRenewalRetry(t, n.a, n.sub.ID, 1))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		final := scheduledRenewalRetry(t, n.a, n.sub.ID, 2)
		armDestructive(t, n.a, false)
		hold := n.p.core.Hold(func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, "/transact.php") }, nmimock.HoldRequest)
		defer hold.Release()
		// The smart retry can be one minute before NMI's next-rebill cutoff.
		n.a.clock.advanceTo(final)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		select {
		case <-hold.Arrived():
		case <-time.After(20 * time.Second):
			t.Fatal("the final retry never reached NMI")
		}
		require.True(t, entitled(t, n.a.alpha, n.sub.CustomerID, "nmi:member"), "the due date alone leaves grace in place")
		hold.Release()
		settleOperations(t, fleet)

		ended := subscriptionState(t, n.a, n.sub.ID, "ended")
		require.Nil(t, ended.Dunning)
		require.NotNil(t, ended.EndReason)
		require.Equal(t, billing.EndReasonDunningExhausted, *ended.EndReason)
		require.Len(t, n.p.charges(), 3, "the final retry actually ran")
		require.False(t, entitled(t, n.a.alpha, n.sub.CustomerID, "nmi:member"), "confirmed exhaustion ends grace")
		require.Equal(t, 1, n.intents(t, "provider_cancel", ""), "ending queues the provider stop")
		n.a.clock.Advance(8 * 24 * time.Hour)
		wakeOperations(t, fleet)
		eventually(t, func() bool {
			return allHeld(t, n.a.world, n.a.alpha, "provider_cancel", 1, incidents.HoldControls, incidents.ControlDisarmed)
		}, 20*time.Second, 20*time.Millisecond, "only the provider stop waits on arming")
		require.True(t, n.p.core.ScheduleLive(n.schedule))

		armDestructive(t, n.a, true)
		wakeOperations(t, fleet)
		eventually(t, func() bool { return n.intents(t, "provider_cancel", "succeeded") == 1 },
			20*time.Second, 20*time.Millisecond, "arming releases the provider stop")
		require.Equal(t, 1, n.intents(t, "provider_cancel", ""), "arming releases the existing stop")
		require.False(t, n.p.core.ScheduleLive(n.schedule))
		require.Len(t, n.p.charges(), 3, "arming never retries the exhausted charge")
	})
}
