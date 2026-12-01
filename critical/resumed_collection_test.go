//go:build integration

package critical_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/nmimock"
)

// newResumedEnds is newNMIEnds on a clock far enough back that a pause of
// months still ends in the past: PostgreSQL refuses a payment dated ahead.
func newResumedEnds(t *testing.T) *nmiEnds {
	t.Helper()
	a, p := newNMIWorld(t, func(w *world) { w.clock.Advance(-210 * 24 * time.Hour) })
	sub := nmiMembershipOn(t, a, p, catalog.Field[int]{})
	armDestructive(t, a, true)
	schedule := *sub.RailSubscriptionID
	return &nmiEnds{a: a, p: p, sub: sub, schedule: schedule, vault: p.core.Schedule(schedule).Vault, due: *sub.CurrentPeriodEndsAt}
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
		ended, err := n.a.alpha.GetSubscription(t.Context(), n.sub.ID)
		require.NoError(t, err)
		require.Equal(t, 3, n.intents(t, "manual_rebill", ""), "the first own attempt and the schedule's two retries")
		require.Len(t, n.p.charges(), 3)
		require.False(t, ended.EndedAt.Before(first.Add(48*time.Hour)), "the case's window ran from the first own attempt")
		require.Equal(t, "expired", *ended.CancelType)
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
		require.Equal(t, "expired", *ended.CancelType)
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
		payments, err := n.a.alpha.ListPayments(t.Context(), billing.PaymentListParams{CustomerID: n.sub.CustomerID})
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
		require.Equal(t, "expired", *ended.CancelType)
		require.Equal(t, "unpaid_past_resume_cutoff", *ended.CancelFeedback)
		require.Equal(t, 1, n.intents(t, "nmi_delete_subscription", ""), "NMI's schedule is stopped")
		require.False(t, entitled(t, n.a.alpha, n.sub.CustomerID, "nmi:member"))
		n.p.money(t, 1, 1000)
	})
}
