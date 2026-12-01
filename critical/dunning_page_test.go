//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
)

// dunningPlan reads the merchant's resumed backlog as staff do.
func dunningPlan(t *testing.T, n *nmiEnds) (perDay int, cases []planCase) {
	t.Helper()
	status, raw := n.a.request(t, http.MethodGet, "/v1/admin/subscriptions/dunning-plan", n.a.alphaKey.Secret, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var plan struct {
		AttemptsPerDay int        `json:"attempts_per_day"`
		Cases          []planCase `json:"cases"`
	}
	require.NoError(t, json.Unmarshal(raw, &plan))
	return plan.AttemptsPerDay, plan.Cases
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
		status, raw := n.a.request(t, http.MethodPost, "/v1/admin/subscriptions/"+n.sub.ID.String()+"/cancel", n.a.alphaKey.Secret,
			map[string]any{"reason": "audited backlog", "stop_dunning": true})
		require.Equal(t, http.StatusOK, status, string(raw))
		ended := subscriptionState(t, n.a, n.sub.ID, "canceled")
		require.Equal(t, billing.CancelTypeExpired, *ended.CancelType, "a stopped case ends as a failed payment")
		require.False(t, entitled(t, n.a.alpha, n.sub.CustomerID, "nmi:member"), "access ends now")
		require.Empty(t, n.p.charges(), "nothing more is charged")
		require.True(t, n.p.core.ScheduleLive(n.schedule), "disarmed, NMI's schedule stop waits")
	})

	t.Run("OR-J16-S86/the-dunning-plan-shows-the-resumed-backlog-before-collection-runs", func(t *testing.T) {
		t.Run("planned", func(t *testing.T) {
			n := newResumedEnds(t)
			_, err := n.a.alpha.UpdateMerchantConfiguration(t.Context(), billing.UpdateMerchantConfigurationParams{MerchantSettings: &billing.MerchantSettings{ResumedAttemptsPerDay: ptr(1)}})
			require.NoError(t, err)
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
	})
}
