//go:build integration

package critical_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/nmimock"
)

func TestRosterGaps(t *testing.T) {
	t.Run("OR-J15-S28/a-live-schedule-the-book-lacks-lands-on-its-vaults-customer-and-one-on-an-unknown-vault-is-unattributed", func(t *testing.T) {
		c := newClaimWorld(t)
		held := c.schedule(t, c.now.Add(-20*claimDay), c.now.Add(2*claimDay))
		// A member whose card the book holds, billed by a schedule it lacks.
		member := billing.CustomerID(uuid.New())
		vault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "5100"})
		start := c.now.Add(-9 * claimDay)
		gap := c.p.core.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "weekly", Amount: "10.00", Days: 7, Created: start, NextBilling: c.now.Add(5 * claimDay), Order: "gap-" + vault})
		sales := []nmimock.Sale{c.p.core.AddScheduleSale(gap, start), c.p.core.AddScheduleSale(gap, start.Add(7*claimDay))}
		// A schedule on a vault no customer holds.
		stray := c.p.core.AddSchedule(nmimock.Schedule{Vault: c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "0005"}), Plan: "weekly", Amount: "10.00", Days: 7,
			Created: start, NextBilling: c.now.Add(5 * claimDay), Order: "stray"})
		res := c.post(t, billing.DeclaredBilling{
			Customers:      []billing.DeclaredCustomer{{Customer: held.customer}, {Customer: member}},
			PaymentMethods: []billing.DeclaredPaymentMethod{{SourceID: "card-member", Customer: member, Rail: "nmi", RailCustomerRef: vault, RailMethodRef: c.p.core.Vault(vault).BillingID}},
			Subscriptions:  []billing.DeclaredSubscription{c.subscription(held, "legacy-held", nil)},
		})
		require.Empty(t, res.Blocked, "%v", res.Reasons)

		fleet := quietFleet(t, c.a.world)
		wakeJobs(t, fleet, "openrails.psp_reads")
		require.Eventually(t, func() bool {
			return c.count(t, "subscriptions", "rail_subscription_id = $2 AND provider_read_at IS NOT NULL", held.schedule) == 1
		}, 3*time.Minute, 100*time.Millisecond, "the book's schedule is read")
		// The drained queue walks NMI's roster: a gap on a held vault lands
		// and is read before the history; the other converges and parks.
		for deadline := time.Now().Add(3 * time.Minute); c.count(t, "subscriptions", "rail_subscription_id = $2 AND provider_read_at IS NOT NULL", gap) == 0 ||
			c.count(t, "psp_reads", "true") > 0; {
			require.True(t, time.Now().Before(deadline), "the schedule the book lacks lands and is read")
			settle(t, fleet, "openrails.psp_reads", "openrails.subscription_converge", "openrails.psp_history", "openrails.customer_converge")
		}

		landed := c.stored(t, claimed{schedule: gap})
		require.Equal(t, string(billing.SubscriptionActive), landed.Status)
		require.Nil(t, landed.Unverified, "its read settled it")
		require.NotNil(t, landed.Started)
		require.WithinDuration(t, start, *landed.Started, claimDay, "NMI's own start")
		require.Equal(t, 1, c.count(t, "subscriptions", "rail_subscription_id = $2 AND customer_id = $3", gap, member.UUID()), "on the customer whose vault it bills")
		for _, s := range sales {
			require.Equal(t, 1, c.count(t, "payments", "transaction_id = $2", s.TransactionID), "its charges are recorded")
		}
		check, err := c.a.alpha.CheckEntitlements(t.Context(), billing.CheckEntitlementsParams{CustomerID: member, Entitlements: []string{"nmi:member"}})
		require.NoError(t, err)
		require.True(t, check.Entitlements["nmi:member"], "what NMI bills for is granted")
		require.Equal(t, string(billing.SubscriptionActive), c.stored(t, held).Status, "the book's schedule is untouched")

		require.Zero(t, c.count(t, "subscriptions", "rail_subscription_id = $2", stray), "a schedule on a vault no customer holds lands nowhere")
		page, err := c.a.alpha.ListFindings(t.Context(), billing.FindingListParams{Type: "life.subscription.unattributed"})
		require.NoError(t, err)
		require.Len(t, page.Items, 1)
		require.Equal(t, "customer_unlinked", page.Items[0].CauseKey)
		records, err := c.a.alpha.ListFindingSubjects(t.Context(), page.Items[0].ID, billing.FindingSubjectListParams{})
		require.NoError(t, err)
		require.Len(t, records.Items, 1, "one record per schedule")
		require.Equal(t, stray, records.Items[0].SubjectKey)
		require.Empty(t, c.p.core.Calls(), "nothing is written to NMI")
	})
}
