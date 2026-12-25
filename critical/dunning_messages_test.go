//go:build integration

package critical_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
)

// declinedRenewal is alice's weekly membership on a merchant that emails her,
// its purchase's messages sent and its renewal declined with code, the
// decline's message sent.
func declinedRenewal(t *testing.T, code string) (*authorityWorld, *providerLedger, *billing.Subscription, *alertMailbox, func(...func())) {
	t.Helper()
	mail := &alertMailbox{}
	a, p, sub := purchasedMembershipWith(t, 7*24, withDirectEmail(t, mail), alphaProfile)
	enableLifecycleMaintenance(t, a)
	fleet, held := heldFleet(t, a.world)
	held.send(t, fleet) // the purchase's messages end on the test PSP
	p.core.SetDecline("4242", code)
	a.clock.advanceTo(*sub.CurrentPeriodEndsAt)
	runRegistered(t, fleet, "openrails.billing_pass", 2)
	subscriptionState(t, a, sub.ID, "past_due")
	// The first failure's message is sent when it happens: held until the
	// case resolves, its job could run after the resolution's, which
	// withdraws it unsent.
	liveMoney(t, a.world)
	held.send(t, fleet)
	eventually(t, func() bool { return len(ofCategory(mail.to(a.alice.Email), "payment_method_failed")) > 0 },
		30*time.Second, 20*time.Millisecond, "the first failure's message is sent")
	// retry runs the case's next retry, declined with each code, then sends
	// the case's messages.
	retry := func(codes ...func()) {
		for _, set := range codes {
			set()
			cur, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			require.NoError(t, err)
			require.NotNil(t, cur.Dunning)
			require.NotNil(t, cur.Dunning.NextRetryAt)
			a.clock.advanceTo(*cur.Dunning.NextRetryAt)
			runRegistered(t, fleet, "openrails.billing_pass", 2)
			eventually(t, func() bool {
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
			subscriptionState(t, a, sub.ID, "ended")
			failed := sentAbout(t, a, mail, "payment_method_failed", "Your payment to Alpha didn't go through")
			require.Contains(t, mailText(failed), "We couldn't take your payment of 10.00 USD for Membership.")
			require.Contains(t, mailText(failed), "We'll try again on ", "the first failure says when it is retried")
			require.Contains(t, mailText(failed), "update your payment method")
			ended := sentAbout(t, a, mail, "subscription_ended", "Your subscription to Alpha has ended")
			require.Contains(t, mailText(ended), "We couldn't take your renewal payment of 10.00 USD, so your subscription to Membership has ended.")
			require.Len(t, mail.to(a.alice.Email), 2, "the first failure and the end: no email on a retry")
		})
		t.Run("a-retry-that-needs-a-new-card-sends-nothing-more", func(t *testing.T) {
			a, p, sub, mail, retry := declinedRenewal(t, "insufficient_funds")
			retry(func() { p.core.SetDecline("4242", "lost_card") })
			subscriptionSubState(t, a, sub.ID, "past_due", "awaiting_method")
			sentAbout(t, a, mail, "payment_method_failed", "Your payment to Alpha didn't go through")
			require.Empty(t, ofCategory(mail.to(a.alice.Email), "payment_method_update_required"), "the case's first failure asked for a card already")
			require.Len(t, mail.to(a.alice.Email), 1)
		})
	})
}
