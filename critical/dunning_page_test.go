//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
)

// dunningPlan reads the merchant's resumed backlog as staff do.
func dunningPlan(t *testing.T, n *nmiEnds) (perDay int, cases []planCase) {
	t.Helper()
	status, raw := n.a.request(t, http.MethodGet, "/v1/subscriptions/dunning-plan", n.a.alphaKey.Secret, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var plan struct {
		AttemptsPerDay int        `json:"attempts_per_day"`
		Cases          []planCase `json:"cases"`
	}
	require.NoError(t, json.Unmarshal(raw, &plan))
	return plan.AttemptsPerDay, plan.Cases
}

func staffSubscriptionPage(t *testing.T, a *authorityWorld, query string) billing.ListPage[billing.Subscription] {
	t.Helper()
	status, raw := a.request(t, http.MethodGet, "/v1/subscriptions?"+query, a.alphaKey.Secret, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var page billing.ListPage[billing.Subscription]
	require.NoError(t, json.Unmarshal(raw, &page))
	return page
}

type planCase struct {
	SubscriptionID billing.SubscriptionID `json:"subscription_id"`
	Day            *int                   `json:"day"`
	AwaitingRead   bool                   `json:"awaiting_read"`
	EndsUnpaid     bool                   `json:"ends_unpaid"`
}

func TestDunningPage(t *testing.T) {
	t.Run("OR-J16-S85/staff-stop-a-dunning-case-as-a-failed-payment", func(t *testing.T) {
		n := newResumedEnds(t)
		n.pause(t, 4, "202")
		fleet := startFleet(t, n.a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		subscriptionState(t, n.a, n.sub.ID, "past_due")
		armDestructive(t, n.a, false)
		status, raw := n.a.request(t, http.MethodPost, "/v1/subscriptions/"+n.sub.ID.String()+"/cancel", n.a.alphaKey.Secret,
			map[string]any{"reason": "audited backlog", "stop_dunning": true})
		require.Equal(t, http.StatusOK, status, string(raw))
		ended := subscriptionState(t, n.a, n.sub.ID, "ended")
		require.Equal(t, billing.EndReasonDunningExhausted, *ended.EndReason, "a stopped case ends as a failed payment")
		require.False(t, entitled(t, n.a.alpha, n.sub.CustomerID, "nmi:member"), "access ends now")
		require.Empty(t, n.p.charges(), "nothing more is charged")
		require.True(t, n.p.core.ScheduleLive(n.schedule), "disarmed, NMI's schedule stop waits")
	})

	t.Run("OR-J16-S86/the-dunning-plan-shows-the-resumed-backlog-before-collection-runs", func(t *testing.T) {
		t.Run("planned", func(t *testing.T) {
			n := newResumedEnds(t, resumedBudget(1))
			n.pause(t, 4, "202")
			perDay, cases := dunningPlan(t, n)
			require.Equal(t, 1, perDay)
			require.Len(t, cases, 1)
			require.Equal(t, n.sub.ID, cases[0].SubscriptionID)
			require.True(t, cases[0].AwaitingRead, "no read has settled the overdue renewal")
			require.False(t, cases[0].EndsUnpaid)
			require.NotNil(t, cases[0].Day)
			require.Zero(t, *cases[0].Day, "the first day collection runs")
			require.Empty(t, n.p.charges())
		})
		t.Run("past-the-cutoff", func(t *testing.T) {
			n := newResumedEnds(t)
			n.pause(t, 27, "202")
			_, cases := dunningPlan(t, n)
			require.Len(t, cases, 1)
			require.True(t, cases[0].EndsUnpaid, "last paid over six months ago: its read ends it unpaid")
			require.Nil(t, cases[0].Day)
		})
		t.Run("awaiting-payment-method", func(t *testing.T) {
			n := newResumedEnds(t)
			n.pause(t, 4, "202")
			fleet := quietFleet(t, n.a.world)
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			resumed := subscriptionSubState(t, n.a, n.sub.ID, "past_due", "resumed_backlog")
			require.Empty(t, staffSubscriptionPage(t, n.a, "view=awaiting_method&limit=1").Items, "a retryable decline keeps retrying")

			// Record a newer pre-resume decline for the same renewal. The case
			// remains resumed_backlog, but the latest decline needs a new card.
			_, err := n.a.pool.Exec(t.Context(), "INSERT INTO "+booksTable(n.a.world, "payment_attempts")+` (
				merchant_id, customer_id, subscription_id, psp_id, rail, kind, owner, card_entry, source, observed_via,
				amount, currency, attempted_at, renewal_due_at, step, outcome, decline_cause, reason, action)
				VALUES ($1, $2, $3, $4, 'nmi', 'rebill', 'nmi_schedule', 'saved', 'provider_schedule', 'pull',
				10000000, 'USD', $5, $6, '', 'declined', 'customer', 'expired_card', 'fix_payment_method')`,
				n.a.alpha.MerchantID().UUID(), resumed.CustomerID.UUID(), resumed.ID.UUID(), resumed.PSPID.UUID(),
				n.a.clock.Now().Add(-time.Microsecond), *resumed.CurrentPeriodEndsAt)
			require.NoError(t, err)
			page := staffSubscriptionPage(t, n.a, "view=awaiting_method&limit=1")
			require.Len(t, page.Items, 1)
			require.Equal(t, resumed.ID, page.Items[0].ID)
			require.Equal(t, "resumed_backlog", string(*page.Items[0].DunningState))
			require.True(t, page.Items[0].Dunning.WaitingForNewCard)
			require.Empty(t, page.Next)
		})
	})
}
