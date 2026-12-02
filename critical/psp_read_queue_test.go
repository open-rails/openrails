//go:build integration

package critical_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	embedded "github.com/open-rails/openrails/internal/engine"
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
		// A month further back, so the gap's renewals are dated in the
		// database's past.
		a, p := newNMIWorld(t, func(w *world) { w.clock.Advance(-30 * 24 * time.Hour) })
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
		a.clock.Advance(last.Add(25 * time.Hour).Sub(a.clock.Now()))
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
		a.clock.Advance(last.Add(720*time.Hour + 25*time.Hour).Sub(a.clock.Now()))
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
		a.clock.Advance(b.dues[0].Add(25 * time.Hour).Sub(a.clock.Now()))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		require.Eventually(t, func() bool {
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
		a.clock.Advance(b.dues[2].Add(25 * time.Hour).Sub(a.clock.Now()))
		restartAlpha(t, a, connected)

		// The catch-up reads its whole gap once and ends: the failing row's
		// read is recorded on it, the others are renewed.
		require.NoError(t, worldVerifier(a.world).CatchUp(t.Context(), mid, psp), "a row's failure ends no catch-up in error")
		reads, failed := verificationRead(t, a, b.subs[0])
		require.Equal(t, 2, reads, "the catch-up's read is recorded on the row")
		require.Contains(t, failed, "ZZZ")
		held, err := a.alpha.GetSubscription(t.Context(), b.subs[0])
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionUnverified, held.Status, "no evidence, no action: it keeps its access")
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
		a.clock.Advance(b.dues[0].Add(25 * time.Hour).Sub(a.clock.Now()))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		require.Eventually(t, func() bool {
			reads, _ := verificationRead(t, a, b.subs[0])
			return reads == 1
		}, 20*time.Second, 20*time.Millisecond, "the first member's read fails")
		readsIdle(t, fleet)
		require.True(t, readsAsleep(t, fleet), "the PSP's job sleeps on the failed row's backoff")

		// The listener is down (a restart) when the due pass asks NMI about
		// the second member: its notification reaches no one. The same pass's
		// retry scan wakes the sleeping job, which reads it.
		embedded.Graph(a.engine).Runtime.Verifier.Close()
		p.core.RenewSchedule(b.schedules[1], true)
		require.NoError(t, p.persist(t.Context()))
		a.clock.Advance(b.dues[1].Add(25 * time.Hour).Sub(a.clock.Now()))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		renewedThrough(t, a, b.subs[1], b.dues[1].Add(720*time.Hour))
	})
}

// renewedThrough waits until the subscription is active and paid through end.
func renewedThrough(t *testing.T, a *authorityWorld, id billing.SubscriptionID, end time.Time) {
	t.Helper()
	require.Eventually(t, func() bool {
		sub, err := a.alpha.GetSubscription(t.Context(), id)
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
		if jobWaits(job) && time.Until(job.ScheduledAt) > time.Minute {
			return true
		}
	}
	return false
}
