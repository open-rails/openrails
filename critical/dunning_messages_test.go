//go:build integration

package critical_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
)

// declinedRenewal is alice's weekly membership on a merchant that emails her,
// its purchase's messages sent and its renewal declined with code.
func declinedRenewal(t *testing.T, code string) (*authorityWorld, *providerLedger, *billing.Subscription, *alertMailbox, func(...func())) {
	t.Helper()
	mail := &alertMailbox{}
	a, p, sub := purchasedMembershipWith(t, 7*24, func(w *world) { w.deps.Email = mail; alphaProfile(w) })
	enableLifecycleMaintenance(t, a)
	fleet, held := heldFleet(t, a.world)
	held.send(t, fleet) // the purchase's messages end on the test PSP
	p.core.SetDecline("4242", code)
	a.clock.Advance(sub.CurrentPeriodEndsAt.Sub(a.clock.Now()))
	runRegistered(t, fleet, "openrails.billing_pass", 2)
	subscriptionState(t, a, sub.ID, "past_due")
	// retry runs the case's next retry, declined with each code, then sends
	// the case's messages.
	retry := func(codes ...func()) {
		for _, set := range codes {
			set()
			cur, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			require.NoError(t, err)
			require.NotNil(t, cur.Dunning)
			require.NotNil(t, cur.Dunning.NextRetryAt)
			a.clock.Advance(cur.Dunning.NextRetryAt.Sub(a.clock.Now()))
			runRegistered(t, fleet, "openrails.billing_pass", 2)
			require.Eventually(t, func() bool {
				next, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
				return err == nil && (next.Status != billing.SubscriptionPastDue || next.Dunning != nil && next.Dunning.Attempts > cur.Dunning.Attempts)
			}, 20*time.Second, 20*time.Millisecond, "the retry is counted")
		}
		liveMoney(t, a.world)
		held.send(t, fleet)
	}
	return a, p, sub, mail, retry
}

func TestDunningMessages(t *testing.T) {
	t.Run("OR-J39-S29/a-dunning-case-sends-its-member-two-emails-at-most", func(t *testing.T) {
		t.Run("retries-then-the-end", func(t *testing.T) {
			a, p, sub, mail, retry := declinedRenewal(t, "insufficient_funds")
			declined := func() { p.core.SetDecline("4242", "insufficient_funds") }
			retry(declined, declined)
			subscriptionState(t, a, sub.ID, "canceled")
			failed := sentAbout(t, a, mail, "payment_method_failed", "Your payment to Alpha didn't go through")
			require.Contains(t, failed.Text, "We couldn't take your payment of 10.00 USD for Membership.")
			require.Contains(t, failed.Text, "We'll try again on ", "the first failure says when it is retried")
			require.Contains(t, failed.Text, "update your payment method")
			ended := sentAbout(t, a, mail, "premium_ended", "Your subscription to Alpha has ended")
			require.Contains(t, ended.Text, "We couldn't take your renewal payment of 10.00 USD, so your subscription to Membership has ended.")
			require.Len(t, mail.to(a.alice.Email), 2, "the first failure and the end: no email on a retry")
		})
		t.Run("a-retry-that-needs-a-new-card-sends-nothing-more", func(t *testing.T) {
			a, p, sub, mail, retry := declinedRenewal(t, "insufficient_funds")
			retry(func() { p.core.SetDecline("4242", "lost_card") })
			subscriptionState(t, a, sub.ID, "awaiting_method")
			sentAbout(t, a, mail, "payment_method_failed", "Your payment to Alpha didn't go through")
			log, err := customerMessages(t, a.alpha, customerOf(a.alice))
			require.NoError(t, err)
			require.Empty(t, ofType(log, "payment_method_update_required"), "the case's first failure asked for a card already")
			require.Len(t, mail.to(a.alice.Email), 1)
		})
	})
}
