//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

// The provider-read queue's decision reads: NMI's schedules read fifty to a
// recurring report and a transaction search, a row's failure kept on the row,
// and a verification never left behind a sleeping job.
func TestPSPReadQueue(t *testing.T) {
	t.Run("OR-J15-S124/verifications-and-a-catch-up-read-fifty-nmi-schedules-to-two-requests", func(t *testing.T) {
		const members = 120
		a, p := newNMIWorld(t)
		offsets := make([]time.Duration, members)
		for i := range offsets {
			offsets[i] = time.Duration(1+i%5) * 24 * time.Hour
		}
		b := importNMIBook(t, a, p, offsets...)
		last := b.dues[4]
		fleet := quietFleet(t, a.world)
		workSettled(t, fleet)
		mid, psp := a.alpha.MerchantID(), pspIDOf(t, a.alpha, "nmi").UUID()

		// NMI renews every member; past its deadline the due pass asks NMI
		// about each, and the PSP's job reads them.
		a.clock.advanceTo(last.Add(25 * time.Hour))
		p.core.RunDue()
		require.NoError(t, p.persist(t.Context()))
		before := p.core.Reads()
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		for i, id := range b.subs {
			renewedThrough(t, a, id, b.dues[i].Add(720*time.Hour))
		}
		readsIdle(t, fleet)
		after := p.core.Reads()
		require.Zero(t, after["v5:subscriptions/{id}"]-before["v5:subscriptions/{id}"], "the recurring report lists every schedule: none is read alone")
		require.Positive(t, after["query:recurring"]-before["query:recurring"])
		require.LessOrEqual(t, after["query:recurring"]-before["query:recurring"], members/10, "fifty schedules a recurring report")

		// The credentials go for a month; NMI renews every member meanwhile.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		require.NoError(t, fleet.StopAndCancel(ctx))
		cancel()
		connected := cfgMerchant(a.cfg, "alpha")
		disconnectPSP(t, a, "nmi")
		a.clock.advanceTo(last.Add(720*time.Hour + 25*time.Hour))
		p.core.RunDue()
		require.NoError(t, p.persist(t.Context()))
		restartAlpha(t, a, connected)

		// The catch-up reads the gap's 120 schedules in three batches.
		before, searches := p.core.Reads(), len(p.core.Searches())
		require.NoError(t, worldVerifier(a.world).CatchUp(t.Context(), mid, psp))
		after = p.core.Reads()
		require.Equal(t, 3, after["query:recurring"]-before["query:recurring"], "three recurring reports for 120 schedules")
		require.LessOrEqual(t, len(p.core.Searches())-searches, 6, "a transaction search a batch, and one more only to settle a cycle")
		require.Zero(t, after["v5:subscriptions/{id}"]-before["v5:subscriptions/{id}"], "no schedule is read alone")
		require.Zero(t, after["v5:customers/{id}"]-before["v5:customers/{id}"], "a catch-up reads no vault")
		for i, id := range b.subs {
			renewedThrough(t, a, id, b.dues[i].Add(1440*time.Hour))
		}
		f := pspFreshness(t, a.alpha, "nmi")
		require.True(t, f.Current, "the catch-up ends the episode")
		require.NotNil(t, f.CatchUp)
		require.EqualValues(t, members, f.CatchUp.Renewed, "every renewal the gap hid is recorded")
	})

	t.Run("OR-J15-S125/a-catch-up-records-a-rows-failed-read-on-it-reads-the-rest-and-ends", func(t *testing.T) {
		a, p := newNMIWorld(t)
		b := importNMIBook(t, a, p, 24*time.Hour, 3*24*time.Hour, 4*24*time.Hour)
		fleet := quietFleet(t, a.world)
		workSettled(t, fleet)
		mid, psp := a.alpha.MerchantID(), pspIDOf(t, a.alpha, "nmi").UUID()

		// NMI reports the first member's renewal in a currency no card rail
		// takes: past its deadline the due pass asks NMI, and that read alone
		// fails. One row's failure is not the PSP's.
		unreadable := p.core.RenewSchedule(b.schedules[0], true)
		p.core.EditSale(unreadable.TransactionID, func(s *nmimock.Sale) { s.Currency = "ZZZ" })
		require.NoError(t, p.persist(t.Context()))
		a.clock.advanceTo(b.dues[0].Add(25 * time.Hour))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		eventually(t, func() bool {
			reads, failed := verificationRead(t, a, b.subs[0])
			return reads == 1 && strings.Contains(failed, "ZZZ")
		}, 20*time.Second, 20*time.Millisecond, "the failed read is recorded on its verification")
		require.True(t, pspFreshness(t, a.alpha, "nmi").Current, "the PSP answered: it stays current")

		// The credentials go; NMI renews the other two meanwhile.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		require.NoError(t, fleet.StopAndCancel(ctx))
		cancel()
		connected := cfgMerchant(a.cfg, "alpha")
		disconnectPSP(t, a, "nmi")
		p.core.RenewSchedule(b.schedules[1], true)
		p.core.RenewSchedule(b.schedules[2], true)
		require.NoError(t, p.persist(t.Context()))
		a.clock.advanceTo(b.dues[2].Add(25 * time.Hour))
		restartAlpha(t, a, connected)

		// The catch-up reads its whole gap once and ends: the failing row's
		// read is recorded on it, the others are renewed.
		require.NoError(t, worldVerifier(a.world).CatchUp(t.Context(), mid, psp), "a row's failure ends no catch-up in error")
		reads, failed := verificationRead(t, a, b.subs[0])
		require.Equal(t, 2, reads, "the catch-up's read is recorded on the row")
		require.Contains(t, failed, "ZZZ")
		held, err := a.alpha.Subscriptions().Get(t.Context(), b.subs[0])
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, held.Status, "no evidence, no action: it keeps its access")
		require.Equal(t, "unverified", subscriptionReadState(t, a.world, held.ID), "no evidence, no action: it stays unverified")
		for i := 1; i < 3; i++ {
			renewedThrough(t, a, b.subs[i], b.dues[i].Add(720*time.Hour))
		}
		f := pspFreshness(t, a.alpha, "nmi")
		require.True(t, f.Current, "the episode ends")
		require.NotNil(t, f.CatchUp)
		require.EqualValues(t, 2, f.CatchUp.Renewed)
		require.EqualValues(t, 1, f.CatchUp.Unconfirmed, "the failed row is told as unconfirmed")
	})

	t.Run("OR-J15-S126/a-verification-whose-notice-was-missed-is-read-at-the-next-retry-while-its-psps-job-sleeps", func(t *testing.T) {
		a, p := newNMIWorld(t)
		b := importNMIBook(t, a, p, 24*time.Hour, 3*24*time.Hour)
		fleet := quietFleet(t, a.world)
		workSettled(t, fleet)

		// The first member's renewal is unreadable: its read fails alone, and
		// the PSP's job sleeps until that row is due again.
		unreadable := p.core.RenewSchedule(b.schedules[0], true)
		p.core.EditSale(unreadable.TransactionID, func(s *nmimock.Sale) { s.Currency = "ZZZ" })
		require.NoError(t, p.persist(t.Context()))
		a.clock.advanceTo(b.dues[0].Add(25 * time.Hour))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		eventually(t, func() bool {
			reads, _ := verificationRead(t, a, b.subs[0])
			return reads == 1
		}, 20*time.Second, 20*time.Millisecond, "the first member's read fails")
		readsIdle(t, fleet)
		require.True(t, readsAsleep(t, fleet), "the PSP's job sleeps on the failed row's backoff")

		// The listener is down (a restart) when the due pass asks NMI about
		// the second member: its notification reaches no one. The same pass's
		// retry scan wakes the sleeping job, which reads it.
		internalengine.Graph(a.engine).Runtime.Verifier.Close()
		p.core.RenewSchedule(b.schedules[1], true)
		require.NoError(t, p.persist(t.Context()))
		a.clock.advanceTo(b.dues[1].Add(25 * time.Hour))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		renewedThrough(t, a, b.subs[1], b.dues[1].Add(720*time.Hour))
	})
}

// A subscription waits for its PSP's read in one row whatever it was queued
// for: its reasons a set, read together, counted once.
func TestPSPReadRows(t *testing.T) {
	t.Run("OR-J15-S133/three-reasons-for-one-subscription-are-one-row-read-once-and-cleared-together", func(t *testing.T) {
		c := newClaimWorld(t)
		day := c.now.Truncate(claimDay)
		m := c.schedule(t, day.Add(-3*claimDay), day.Add(4*claimDay))
		c.p.core.AddScheduleSale(m.schedule, m.start)
		sub := threeReasons(t, c, m)

		// The import queued its read and, the member landing unverified, its
		// verification; a person asked to read it too.
		require.Equal(t, 1, c.count(t, "psp_reads", "true"), "one row")
		require.Equal(t, 1, c.count(t, "psp_reads", "subscription_id = $2 AND reasons @> '{import,requested,unverified}'", sub.ID.UUID()), "holding all three")
		require.EqualValues(t, 1, connectionQueued(t, c.a, "nmi"), "its connection counts one subscription waiting")

		before := c.p.core.Reads()["v5:subscriptions/{id}"]
		c.readAll(t, m)
		eventually(t, func() bool { return c.count(t, "psp_reads", "true") == 0 }, time.Minute, 100*time.Millisecond, "the read clears all three")
		require.Equal(t, 1, c.p.core.Reads()["v5:subscriptions/{id}"]-before, "NMI is read once")
		require.Equal(t, "active", c.stored(t, m).Status)
		require.Zero(t, connectionQueued(t, c.a, "nmi"))
	})

	t.Run("OR-J15-S134/a-verification-queued-during-a-failed-reads-backoff-brings-the-whole-read-forward", func(t *testing.T) {
		c := newClaimWorld(t)
		day := c.now.Truncate(claimDay)
		m := c.schedule(t, day.Add(-3*claimDay), day.Add(4*claimDay))
		c.p.core.AddScheduleSale(m.schedule, m.start)
		res := c.post(t, billing.DeclaredBilling{Customers: []billing.DeclaredCustomer{{Customer: m.customer}},
			Subscriptions: []billing.DeclaredSubscription{c.subscription(m, "legacy-"+m.schedule, nil)}})
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		sub := onlySubscription(t, c.a.alpha, m.customer)
		id := sub.ID.UUID()
		fleet := quietFleet(t, c.a.world)
		wakeJobs(t, fleet, "openrails.psp_reads")
		eventually(t, func() bool {
			cur := onlySubscription(t, c.a.alpha, m.customer)
			return cur.Status == billing.SubscriptionActive && subscriptionReadState(t, c.a.world, cur.ID) == "verified" && c.count(t, "psp_reads", "subscription_id = $2", id) == 0
		}, 3*time.Minute, 100*time.Millisecond, "the import's read settles it")
		workSettled(t, fleet)

		// NMI renews it; a day past the renewal, before the due pass asks NMI,
		// a person's Read now fails and waits out its backoff.
		c.p.core.RenewSchedule(m.schedule, true)
		require.NoError(t, c.p.persist(t.Context()))
		c.a.clock.advanceTo(m.end.Add(25 * time.Hour))
		refuseScheduleReads(c.p.core)
		_, err := invoke[*billing.ProviderReadRequest](t.Context(), c.a.alpha, "CreateProviderRead", billing.CreateProviderReadParams{PSP: onlyPSP(t, c.a.alpha), Subscriptions: []billing.SubscriptionID{sub.ID}})
		require.NoError(t, err)
		eventually(t, func() bool {
			return c.count(t, "psp_reads", "subscription_id = $2 AND reasons = '{requested}' AND attempts = 1 AND due_at > $3", id, c.a.clock.Now()) == 1
		}, time.Minute, 100*time.Millisecond, "the failed read waits out its backoff")

		// NMI answers again. The due pass makes it unverified: its
		// verification is due now, and so is the whole row, which one full
		// read settles at once.
		c.p.core.ClearIntercepts()
		before := c.p.core.Reads()["v5:subscriptions/{id}"]
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		eventually(t, func() bool {
			s := c.stored(t, m)
			return s.Status == "active" && s.PeriodEnd != nil && s.PeriodEnd.Equal(m.end.Add(7*claimDay))
		}, time.Minute, 100*time.Millisecond, "the read finds NMI's renewal")
		eventually(t, func() bool { return c.count(t, "psp_reads", "subscription_id = $2", id) == 0 }, 20*time.Second, 100*time.Millisecond,
			"the Read now is answered too, not left to its backoff")
		require.Equal(t, 1, c.p.core.Reads()["v5:subscriptions/{id}"]-before, "a full read, once")
	})

	t.Run("OR-J15-S135/a-verification-the-read-cannot-settle-stays-queued-alone", func(t *testing.T) {
		c := newClaimWorld(t)
		day := c.now.Truncate(claimDay)
		// NMI records no charge of it: nothing its read finds dates a period.
		m := c.schedule(t, day.Add(-3*claimDay), day.Add(4*claimDay))
		sub := threeReasons(t, c, m)
		id := sub.ID.UUID()
		require.Equal(t, 1, c.count(t, "psp_reads", "subscription_id = $2 AND reasons @> '{import,requested,unverified}'", id))

		c.readAll(t, m)
		after := onlySubscription(t, c.a.alpha, m.customer)
		require.Equal(t, billing.SubscriptionActive, after.Status)
		require.Equal(t, "unconfirmed", subscriptionReadState(t, c.a.world, after.ID))
		now := c.a.clock.Now()
		require.Equal(t, 1, c.count(t, "psp_reads", "true"), "one row stays")
		require.Equal(t, 1, c.count(t, "psp_reads", "subscription_id = $2 AND reasons = '{unverified}' AND last_error IS NULL AND due_at > $3 AND due_at <= $4",
			id, now, now.Add(time.Hour)), "its verification alone, due within the hour")
		require.EqualValues(t, 1, connectionQueued(t, c.a, "nmi"))
		require.EqualValues(t, 1, readOf(t, c, "nmi").CatchUp.Queued, "the catch-up counts the verification as Connections does: no import or Read now waits")
	})

	t.Run("OR-J15-S136/a-held-psps-read-queued-for-three-reasons-counts-once", func(t *testing.T) {
		h := newHeldWorld(t)
		c := h.claimWorld
		m := c.schedule(t, c.now.Add(-20*claimDay), c.now.Add(claimDay))
		require.NoError(t, c.p.persist(t.Context()))
		h.putPSP(t, false)
		h.announce(t)
		eventually(t, func() bool { return h.keyConfigured(t) == 0 }, 20*time.Second, 50*time.Millisecond, "the PSP is served without its key")
		sub := threeReasons(t, c, m)
		psp := pspIDOf(t, c.a.alpha, "nmi")

		fleet := quietFleet(t, c.a.world)
		waitRecovery(t, h, fleet, func() bool { return blockedReads(t, c.a.world, psp) == 1 && len(recoveryJobs(t, fleet)) == 0 }, "the read waits on the PSP's credentials")
		require.Equal(t, 1, c.count(t, "psp_reads", "subscription_id = $2 AND blocked_by IS NOT NULL AND reasons @> '{import,requested,unverified}'", sub.ID.UUID()),
			"one blocked row holds all three")
		f := onlyIncident(t, c.a.world, incidents.HoldPSPCredentials)
		require.EqualValues(t, 1, f.Evidence["reads"], "its incident counts one read")
		require.EqualValues(t, 1, connectionQueued(t, c.a, "nmi"), "its connection counts one subscription waiting")
		require.EqualValues(t, 1, readOf(t, c, "nmi").CatchUp.Queued, "its catch-up counts one")
	})
}

// threeReasons imports the member, landing unverified with its import's read
// queued, and asks to read it now: three reasons to read one subscription.
func threeReasons(t *testing.T, c *claimWorld, m claimed) billing.Subscription {
	t.Helper()
	res := c.post(t, billing.DeclaredBilling{Customers: []billing.DeclaredCustomer{{Customer: m.customer}},
		Subscriptions: []billing.DeclaredSubscription{c.subscription(m, "legacy-"+m.schedule, nil)}})
	require.Empty(t, res.Blocked, "%v", res.Reasons)
	sub := onlySubscription(t, c.a.alpha, m.customer)
	require.Equal(t, billing.SubscriptionActive, sub.Status)
	require.Equal(t, "unverified", subscriptionReadState(t, c.a.world, sub.ID))
	_, err := invoke[*billing.ProviderReadRequest](t.Context(), c.a.alpha, "CreateProviderRead", billing.CreateProviderReadParams{PSP: pspIDOf(t, c.a.alpha, "nmi"), Subscriptions: []billing.SubscriptionID{sub.ID}})
	require.NoError(t, err)
	return sub
}

// connectionQueued is how many subscriptions wait for a read of alpha's PSP
// key, as GET /v1/connections says.
func connectionQueued(t *testing.T, a *authorityWorld, key string) int64 {
	t.Helper()
	status, raw := a.request(t, http.MethodGet, "/v1/connections", a.alphaKey.Secret, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var page billing.ListPage[billing.Connection]
	require.NoError(t, json.Unmarshal(raw, &page))
	for _, c := range page.Items {
		if c.PSP.Key == key {
			return c.Reads.Queued
		}
	}
	t.Fatalf("no connection of %s", key)
	return 0
}

// refuseScheduleReads makes NMI answer every read of a named schedule 503
// until its intercepts are cleared.
func refuseScheduleReads(m *nmimock.Mock) {
	m.Intercept(scheduleReadByID, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Status: "503 Service Unavailable", Header: http.Header{}, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	})
}

// renewedThrough waits until the subscription is active and paid through end.
func renewedThrough(t *testing.T, a *authorityWorld, id billing.SubscriptionID, end time.Time) {
	t.Helper()
	eventually(t, func() bool {
		sub, err := a.alpha.Subscriptions().Get(t.Context(), id)
		return err == nil && sub.Status == billing.SubscriptionActive && sub.CurrentPeriodEndsAt != nil && sub.CurrentPeriodEndsAt.Equal(end)
	}, 20*time.Second, 20*time.Millisecond, "%s renewed through %s", id, end)
}

// readsAsleep reports a PSP reads job waiting out a sleep of a minute or more.
func readsAsleep(t *testing.T, fleet *river.Client[pgx.Tx]) bool {
	t.Helper()
	jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.psp_reads").
		States(rivertype.JobStateScheduled, rivertype.JobStateAvailable, rivertype.JobStateRetryable).First(200))
	require.NoError(t, err)
	for _, job := range jobs.Jobs {
		if jobWaits(fleet, job) && job.ScheduledAt.Sub(riverNow(fleet)) > time.Minute {
			return true
		}
	}
	return false
}
