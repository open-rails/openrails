//go:build integration

package critical_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/nmimock"
)

func TestRosterGaps(t *testing.T) {
	t.Run("OR-J15-S28/a-live-schedule-the-book-lacks-lands-on-its-vaults-customer-and-one-on-an-unknown-vault-waits-on-it", func(t *testing.T) {
		c := newClaimWorld(t)
		// The book's schedule, billed twice: its read finds it live.
		held := c.schedule(t, c.now.Add(-12*claimDay), c.now.Add(2*claimDay))
		c.p.core.AddScheduleSale(held.schedule, held.start)
		c.p.core.AddScheduleSale(held.schedule, held.start.Add(7*claimDay))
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
		eventually(t, func() bool {
			return c.count(t, "subscriptions", "rail_subscription_id = $2 AND provider_read_at IS NOT NULL", held.schedule) == 1
		}, 3*time.Minute, 100*time.Millisecond, "the book's schedule is read")
		// The drained queue walks NMI's roster: a gap on a held vault lands
		// and is read before the history; the other converges and waits.
		for deadline := time.Now().Add(3 * time.Minute); c.count(t, "subscriptions", "rail_subscription_id = $2 AND provider_read_at IS NOT NULL", gap) == 0 ||
			c.count(t, "psp_reads", "reasons <> '{unverified}'") > 0; {
			require.True(t, time.Now().Before(deadline), "the schedule the book lacks lands and is read")
			settle(t, fleet, "openrails.psp_reads", "openrails.subscription_converge", "openrails.psp_history", "openrails.customer_converge")
		}

		landed := c.stored(t, claimed{schedule: gap})
		require.Equal(t, string(billing.SubscriptionActive), landed.Status)
		require.Equal(t, 1, c.count(t, "subscriptions", "rail_subscription_id = $2 AND sync_status = 'verified'", gap), "its read settled it")
		require.NotNil(t, landed.Started)
		require.WithinDuration(t, start, *landed.Started, claimDay, "NMI's own start")
		require.Equal(t, 1, c.count(t, "subscriptions", "rail_subscription_id = $2 AND customer_id = $3", gap, member.UUID()), "on the customer whose vault it bills")
		for _, s := range sales {
			require.Equal(t, 1, c.count(t, "payments", "transaction_id = $2", s.TransactionID), "its charges are recorded")
		}
		check, err := c.a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: member, Entitlements: []string{"nmi:member"}})
		require.NoError(t, err)
		require.True(t, check.Entitlements["nmi:member"], "what NMI bills for is granted")
		require.Equal(t, string(billing.SubscriptionActive), c.stored(t, held).Status, "the book's schedule is untouched")

		require.Zero(t, c.count(t, "subscriptions", "rail_subscription_id = $2", stray), "a schedule on a vault no customer holds lands nowhere")
		unlinked := incidentsOf(t, c.a.alpha, incidents.OrphanUnplaced, "customer.unlinked:", "")
		require.Len(t, unlinked, 1, "one incident: its unknown vault")
		require.Equal(t, "customer.unlinked", strings.SplitN(unlinked[0].Subject, ":", 2)[0])
		items, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), c.a.alpha, "ListIncidentItems", unlinked[0].ID, billing.IncidentItemListParams{})
		require.NoError(t, err)
		require.Len(t, items.Items, 1, "one item per schedule")
		require.Equal(t, "subscription:"+stray, items.Items[0].Key)
		require.Empty(t, c.p.core.Calls(), "nothing is written to NMI")
	})

	t.Run("OR-J15-S35/the-roster-is-walked-once-an-import-is-read-not-on-a-later-drain-and-again-the-next-day", func(t *testing.T) {
		c := newClaimWorld(t)
		held := c.schedule(t, c.now.Add(-20*claimDay), c.now.Add(2*claimDay))
		member := billing.CustomerID(uuid.New())
		vault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "5100"})
		res := c.post(t, billing.DeclaredBilling{
			Customers:      []billing.DeclaredCustomer{{Customer: held.customer}, {Customer: member}},
			PaymentMethods: []billing.DeclaredPaymentMethod{{SourceID: "card-member", Customer: member, Rail: "nmi", RailCustomerRef: vault, RailMethodRef: c.p.core.Vault(vault).BillingID}},
			Subscriptions:  []billing.DeclaredSubscription{c.subscription(held, "legacy-held", nil)},
		})
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		walks := func() int { return c.p.core.Reads()["v5:subscriptions"] }
		read := func(schedule string) int {
			return c.count(t, "subscriptions", "rail_subscription_id = $2 AND provider_read_at IS NOT NULL", schedule)
		}

		// The drain that ends the import's reads walks NMI's roster once.
		fleet := quietFleet(t, c.a.world)
		wakeJobs(t, fleet, "openrails.psp_reads")
		eventually(t, func() bool { return read(held.schedule) == 1 }, 3*time.Minute, 100*time.Millisecond, "the book's schedule is read")
		readsDrained(t, c, fleet)
		require.Equal(t, 1, walks(), "the import's drain walks the roster")

		// The member then starts a schedule the book lacks. A Read now drains
		// the queue again the same day: it walks nothing.
		start := c.now.Add(-2 * claimDay)
		// No charge of it yet: only the roster names it.
		gap := c.p.core.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "weekly", Amount: "10.00", Days: 7, Created: start, NextBilling: c.now.Add(5 * claimDay), Order: "gap-" + vault})
		require.NoError(t, c.p.persist(t.Context()))
		_, err := invoke[*billing.ProviderReadRequest](t.Context(), c.a.alpha, "CreateProviderRead", billing.CreateProviderReadParams{PSP: onlyPSP(t, c.a.alpha), Customers: []billing.CustomerID{held.customer}})
		require.NoError(t, err)
		wakeJobs(t, fleet, "openrails.psp_reads")
		eventually(t, func() bool { return c.count(t, "psp_reads", "reasons <> '{unverified}'") == 0 }, time.Minute, 100*time.Millisecond, "the Read now is read")
		readsDrained(t, c, fleet)
		require.Equal(t, 1, walks(), "a later drain walks nothing")
		require.Zero(t, c.count(t, "subscriptions", "rail_subscription_id = $2", gap))

		// The next day's transactions read walks it again, and the gap lands
		// on the member whose vault it bills and is read.
		c.a.clock.Advance(claimDay + time.Hour)
		verifier := worldVerifier(c.a.world)
		require.NoError(t, verifier.ReadNewTransactions(t.Context(), c.a.alpha.MerchantID(), onlyPSP(t, c.a.alpha).UUID()))
		require.Equal(t, 2, walks(), "the daily read walks the roster a day later")
		require.NoError(t, verifier.ReadNewTransactions(t.Context(), c.a.alpha.MerchantID(), onlyPSP(t, c.a.alpha).UUID()))
		require.Equal(t, 2, walks(), "at most once a day")
		wakeJobs(t, fleet, "openrails.psp_reads")
		eventually(t, func() bool { return read(gap) == 1 }, time.Minute, 100*time.Millisecond, "the gap lands and is read")
		require.Equal(t, 1, c.count(t, "subscriptions", "rail_subscription_id = $2 AND customer_id = $3", gap, member.UUID()))
		require.Empty(t, c.p.core.Calls(), "nothing is written to NMI")
	})

	t.Run("OR-J15-S36/an-archived-psps-roster-is-never-walked", func(t *testing.T) {
		c := newClaimWorld(t)
		held := c.schedule(t, c.now.Add(-20*claimDay), c.now.Add(2*claimDay))
		// A schedule the book lacks, on a vault its member's card names; only
		// the roster names it.
		member := billing.CustomerID(uuid.New())
		vault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "5100"})
		start := c.now.Add(-9 * claimDay)
		gap := c.p.core.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "weekly", Amount: "10.00", Days: 7, Created: start, NextBilling: c.now.Add(5 * claimDay), Order: "gap-" + vault})
		// The PSP is archived: it stops all reads and writes immediately.
		require.NoError(t, c.a.engine.Close(context.Background()))
		readsBefore := c.p.core.Reads()
		m := cfgMerchant(c.a.cfg, "alpha")
		m.PSPs = billing.PSPs{"nmi": embedded.NMIPSP{GatewayID: "critical-gateway", Environment: billing.EnvironmentTest, SecurityKey: "critical-nmi-key",
			WebhookSigningSecret: "critical-nmi-webhook", TokenizationKey: "critical-collect-key", Archived: true}.PSPConfig()}
		setCfgMerchant(&c.a.cfg, "alpha", m)
		var err error
		c.a.engine, err = embedded.New(t.Context(), c.a.cfg, c.a.deps)
		require.NoError(t, err)
		c.a.alpha, err = declaredMerchant(c.a.engine, "alpha")
		require.NoError(t, err)
		res := c.post(t, billing.DeclaredBilling{
			Customers:      []billing.DeclaredCustomer{{Customer: held.customer}, {Customer: member}},
			PaymentMethods: []billing.DeclaredPaymentMethod{{SourceID: "card-member", Customer: member, Rail: "nmi", RailCustomerRef: vault, RailMethodRef: c.p.core.Vault(vault).BillingID}},
			Subscriptions:  []billing.DeclaredSubscription{c.subscription(held, "legacy-held", nil)},
		})
		require.Empty(t, res.Blocked, "%v", res.Reasons)

		// Owner decision (2026-12-06): Disabled (archived) PSPs stop all reads
		// and writes immediately and can be re-enabled with automatic catch-up.
		fleet := quietFleet(t, c.a.world)
		wakeJobs(t, fleet, "openrails.psp_reads")
		eventually(t, func() bool {
			jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.psp_reads").
				States(rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning, rivertype.JobStateRetryable))
			return err == nil && len(jobs.Jobs) == 0
		}, 30*time.Second, 50*time.Millisecond, "the archived PSP's read job ends without retrying")
		c.a.clock.Advance(claimDay + time.Hour)
		require.NoError(t, worldVerifier(c.a.world).ReadNewTransactions(t.Context(), c.a.alpha.MerchantID(), onlyPSP(t, c.a.alpha).UUID()))
		require.Equal(t, readsBefore, c.p.core.Reads(), "an archived PSP makes zero provider reads")
		require.Zero(t, c.count(t, "subscriptions", "rail_subscription_id = $2", gap), "nothing lands on an archived PSP")
	})
}

// readsDrained waits until the PSP's job has read every queued read but the
// verifications, which keep their own pace: the job is then asleep until the
// next is due, its drain (and any roster walk) done.
func readsDrained(t *testing.T, c *claimWorld, fleet *river.Client[pgx.Tx]) {
	t.Helper()
	eventually(t, func() bool {
		if c.count(t, "psp_reads", "reasons <> '{unverified}'") > 0 {
			return false
		}
		jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.psp_reads").
			States(rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning, rivertype.JobStateRetryable))
		require.NoError(t, err)
		for _, job := range jobs.Jobs {
			if !jobAsleep(fleet, job) {
				return false
			}
		}
		return true
	}, time.Minute, 100*time.Millisecond, "the PSP's queued reads are read")
}

// onlyPSP is alpha's one PSP.
func onlyPSP(t *testing.T, alpha *openrails.Client) billing.PSPID {
	t.Helper()
	psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), alpha, "ListPSPs", billing.PSPListParams{})
	require.NoError(t, err)
	require.Len(t, psps.Items, 1)
	return psps.Items[0].ID
}
