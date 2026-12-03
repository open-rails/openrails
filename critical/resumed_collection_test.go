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
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/nmimock"
)

// newResumedEnds is newNMIEnds on a clock far enough back that a pause of
// months still ends in the past: PostgreSQL refuses a payment dated ahead.
func newResumedEnds(t *testing.T, configure ...func(*world)) *nmiEnds {
	t.Helper()
	a, p := newNMIWorld(t, append([]func(*world){func(w *world) { w.clock.Advance(-210 * 24 * time.Hour) }}, configure...)...)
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
	n.a.clock.Advance(n.due.Add(time.Duration(weeks)*7*24*time.Hour + 25*time.Hour).Sub(n.a.clock.Now()))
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
	require.NoError(t, n.a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{n.a.schema, "provider_intents"}.Sanitize()+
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
		require.Equal(t, current, *resumed.CurrentPeriodEndsAt, "the weeks missed are passed over: the case collects NMI's current renewal")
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
		require.Equal(t, billing.CancelTypeExpired, *ended.CancelType)
		require.Equal(t, 1, n.intents(t, "nmi_delete_subscription", ""), "the failed case stops NMI's schedule")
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
		ended := subscriptionState(t, n.a, n.sub.ID, "canceled")
		require.Equal(t, billing.CancelTypeExpired, *ended.CancelType)
		require.Equal(t, 1, n.intents(t, "manual_rebill", ""), "a stolen card is never tried again")
		require.Equal(t, 1, n.intents(t, "nmi_delete_subscription", ""))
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
		require.Equal(t, current, *paid.CurrentPeriodStartsAt, "the charge pays NMI's current period")
		require.Equal(t, n.p.core.Schedule(n.schedule).NextBilling, *paid.CurrentPeriodEndsAt, "it ends where NMI charges the next one")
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
		ended := subscriptionState(t, n.a, n.sub.ID, "canceled")
		require.Empty(t, n.p.charges(), "a charge so long after the last is never made")
		require.Equal(t, billing.CancelTypeExpired, *ended.CancelType)
		require.Equal(t, "unpaid_past_resume_cutoff", cancelReason(t, n.a.world, n.a.alpha.MerchantID().UUID(), n.sub.ID.UUID()))
		require.Equal(t, 1, n.intents(t, "nmi_delete_subscription", ""), "NMI's schedule is stopped")
		require.False(t, entitled(t, n.a.alpha, n.sub.CustomerID, "nmi:member"))
		n.p.money(t, 1, 1000)
	})

	t.Run("OR-J16-S84/a-resumed-backlog-drains-under-the-daily-budget-most-recently-paid-first", func(t *testing.T) {
		n := newResumedEnds(t, resumedBudget(1))
		start := n.a.clock.Now() // UTC midnight
		n.a.clock.Advance(5 * 24 * time.Hour)
		bob, bobVault := n.importBob(t) // paid five days after alice
		n.card("202")
		n.p.core.EditVault(bobVault, func(v *nmimock.Vault) { v.Card.Decline = "202" })
		n.a.clock.Advance(start.Add(36*24*time.Hour + time.Hour).Sub(n.a.clock.Now()))
		require.Len(t, n.p.core.RunDue(), 9, "NMI declines both schedules through the pause")
		require.NoError(t, n.p.persist(t.Context()))
		fleet := startFleet(t, n.a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		subscriptionState(t, n.a, n.sub.ID, "past_due")
		subscriptionState(t, n.a, bob.ID, "past_due")

		// One resumed attempt a day: bob, paid more recently, first; his
		// retries keep their days ahead of alice's first attempt, which waits
		// and then gets her whole schedule from it.
		want := [][2]int{{0, 1}, {0, 2}, {0, 3}, {1, 3}, {2, 3}, {3, 3}}
		for day, counts := range want {
			n.a.clock.Advance(start.Add(time.Duration(36+day)*24*time.Hour + 2*time.Hour).Sub(n.a.clock.Now()))
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			wakeOperations(t, fleet)
			require.Eventually(t, func() bool {
				return n.rebills(t, n.sub.ID) == counts[0] && n.rebills(t, bob.ID) == counts[1]
			}, 20*time.Second, 20*time.Millisecond, "day %d: alice %d, bob %d attempts", day, counts[0], counts[1])
			settleOperations(t, fleet)
		}
		subscriptionState(t, n.a, bob.ID, "canceled")
		ended := subscriptionState(t, n.a, n.sub.ID, "canceled")
		require.False(t, ended.EndedAt.Before(start.Add(41*24*time.Hour+2*time.Hour)), "alice's case ran its whole schedule from her first attempt")
		require.Len(t, n.p.charges(), 6, "one attempt a day, never more")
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
		require.Eventually(t, func() bool {
			cur, err := n.a.alpha.Subscriptions().Get(t.Context(), n.sub.ID)
			return err == nil && cur.Dunning != nil && cur.Dunning.Attempts == 1
		}, 20*time.Second, 20*time.Millisecond, "the first own attempt declines")
		require.ErrorIs(t, owned(), subscriptions.ErrRebillTermsCommitted, "the declined quote owns the change it quoted")

		n.card("")
		declined, err := n.a.alpha.Subscriptions().Get(t.Context(), n.sub.ID)
		require.NoError(t, err)
		n.a.clock.Advance(declined.Dunning.NextRetryAt.Sub(n.a.clock.Now()) + time.Minute)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		wakeOperations(t, fleet)
		paid := subscriptionState(t, n.a, n.sub.ID, "active")
		require.Nil(t, paid.ScheduledChange, "the paid retry applied the change")
		require.Equal(t, 1, n.intents(t, "manual_rebill", "succeeded"))
		var quoted int
		require.NoError(t, n.a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+booksTable(n.a.world, "provider_intents")+
			" WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = 'manual_rebill' AND payload->'renewal' ? 'scheduled_change_at'", mid, id).Scan(&quoted))
		require.Equal(t, 2, quoted, "both attempts quoted the change")

		// The same change scheduled later is another: no quote owns it.
		n.a.clock.Advance(time.Minute)
		pend()
		require.NoError(t, owned(), "a quote of an applied change locks no later one")
	})
}
