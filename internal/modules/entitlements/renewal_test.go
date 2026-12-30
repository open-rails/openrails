package entitlements

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
)

func TestPlanRenewal(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	day := func(n int) *time.Time { at := now.AddDate(0, 0, n); return &at }
	grant := func(reason, source string, from int, end *time.Time) gen.BillingProductAccess {
		return gen.BillingProductAccess{ID: uuid.New(), SourceType: "grant", GrantReason: &reason, SourceID: source, StartsAt: *day(from), EndsAt: end}
	}
	comp, dated := grant("comp", "k", -9, nil), grant("comp", "k2", -9, day(3))
	scheduled := grant("comp", "k3", 5, day(40))
	wave1 := grant("migration", "renewal:w1:c", -1, day(7))
	wave1.RequestedEndsAt = day(7)
	wave2 := grant("migration", "renewal:w2:c", -1, day(14))
	movedGrace := grant("migration", "moved:eg_x", 5, day(20))
	movedLegacy := grant("migration", "moved:eg_legacy", 5, day(20))
	deadline := *day(10)

	for _, c := range []struct {
		name     string
		standing RenewalStanding
		recorded *gen.BillingProductAccess
		outcome  billing.AccessRenewalOutcome
		ends     *time.Time
		grant    *uuid.UUID
		cut      []gen.BillingProductAccess
		replaced []gen.BillingProductAccess
	}{
		{name: "paid", standing: RenewalStanding{Paid: true, Grants: []gen.BillingProductAccess{comp}}, outcome: billing.AccessRenewalOutcomeSkippedPaid},
		{name: "staff", standing: RenewalStanding{Staff: true, Grants: []gen.BillingProductAccess{comp}}, outcome: billing.AccessRenewalOutcomeSkippedStaff},
		{name: "nothing", outcome: billing.AccessRenewalOutcomeSkippedNoAccess},
		{name: "nothing yet", standing: RenewalStanding{Grants: []gen.BillingProductAccess{scheduled}}, outcome: billing.AccessRenewalOutcomeSkippedNoAccess},
		{name: "comps past the deadline are cut, the rest left", standing: RenewalStanding{Grants: []gen.BillingProductAccess{comp, dated, scheduled}},
			outcome: billing.AccessRenewalOutcomeScheduled, ends: &deadline, cut: []gen.BillingProductAccess{comp, scheduled}},
		{name: "a later wave extends", standing: RenewalStanding{Grants: []gen.BillingProductAccess{wave1}},
			outcome: billing.AccessRenewalOutcomeScheduled, ends: &deadline, replaced: []gen.BillingProductAccess{wave1}},
		{name: "an earlier wave keeps the grace", standing: RenewalStanding{Grants: []gen.BillingProductAccess{wave2}},
			outcome: billing.AccessRenewalOutcomeGraceKept, ends: day(14), grant: &wave2.ID},
		{name: "a comp given since ends with the promise", standing: RenewalStanding{Grants: []gen.BillingProductAccess{comp, wave2}},
			outcome: billing.AccessRenewalOutcomeScheduled, ends: day(14), grant: &wave2.ID, cut: []gen.BillingProductAccess{comp}},
		{name: "a grace a paid pass moved is kept",
			standing: RenewalStanding{Grants: []gen.BillingProductAccess{dated, movedGrace}, GraceIDs: map[uuid.UUID]bool{movedGrace.ID: true}},
			outcome:  billing.AccessRenewalOutcomeGraceKept, ends: day(20)},
		{name: "a moved legacy migration grant is cut",
			standing: RenewalStanding{Grants: []gen.BillingProductAccess{dated, movedLegacy}},
			outcome:  billing.AccessRenewalOutcomeScheduled, ends: &deadline, cut: []gen.BillingProductAccess{movedLegacy}},
	} {
		t.Run(c.name, func(t *testing.T) {
			p, err := PlanRenewal(c.standing, c.recorded, deadline, now)
			require.NoError(t, err)
			require.Equal(t, c.outcome, p.Outcome)
			if c.ends == nil {
				require.True(t, p.Deadline.IsZero())
			} else {
				require.WithinDuration(t, *c.ends, p.Deadline, 0)
			}
			require.Equal(t, c.grant, p.Grant)
			require.Equal(t, ids(c.cut), ids(p.Cut))
			require.Equal(t, ids(c.replaced), ids(p.replaced))
		})
	}

	t.Run("a key already run changes nothing", func(t *testing.T) {
		p, err := PlanRenewal(RenewalStanding{Grants: []gen.BillingProductAccess{comp, wave1}}, &wave1, *day(7), now)
		require.NoError(t, err)
		require.Equal(t, billing.AccessRenewalOutcomeScheduled, p.Outcome)
		require.Equal(t, &wave1.ID, p.Grant)
		require.Empty(t, append(p.Cut, p.replaced...))

		p, err = PlanRenewal(RenewalStanding{Grants: []gen.BillingProductAccess{wave1, wave2}}, &wave1, *day(7), now)
		require.NoError(t, err)
		require.Equal(t, billing.AccessRenewalOutcomeGraceKept, p.Outcome)
		require.WithinDuration(t, *day(14), p.Deadline, 0)

		_, err = PlanRenewal(RenewalStanding{Grants: []gen.BillingProductAccess{wave1}}, &wave1, deadline, now)
		require.ErrorIs(t, err, ErrIdempotencyKeyReused)
	})

	t.Run("reusing a key after its grace was revoked or deleted", func(t *testing.T) {
		revokedAt := now.Add(-time.Hour)
		revokedWave := wave1
		revokedWave.RevokedAt = &revokedAt

		// Revoked recorded grace always conflicts: without access, with a new
		// comp, or even if the customer paid/holds staff access.
		_, err := PlanRenewal(RenewalStanding{}, &revokedWave, *day(7), now)
		require.ErrorIs(t, err, ErrGrantedWindowRemoved)
		_, err = PlanRenewal(RenewalStanding{Grants: []gen.BillingProductAccess{comp}}, &revokedWave, *day(7), now)
		require.ErrorIs(t, err, ErrGrantedWindowRemoved)
		_, err = PlanRenewal(RenewalStanding{Paid: true, Grants: []gen.BillingProductAccess{comp}}, &revokedWave, *day(7), now)
		require.ErrorIs(t, err, ErrGrantedWindowRemoved)
		_, err = PlanRenewal(RenewalStanding{Staff: true, Grants: []gen.BillingProductAccess{comp}}, &revokedWave, *day(7), now)
		require.ErrorIs(t, err, ErrGrantedWindowRemoved)

		deletedAt := now.Add(-time.Hour)
		deletedWave := wave1
		deletedWave.DeletedAt = &deletedAt

		// Deleted recorded grace without a superseding live later grace conflicts.
		_, err = PlanRenewal(RenewalStanding{}, &deletedWave, *day(7), now)
		require.ErrorIs(t, err, ErrGrantedWindowRemoved)
		_, err = PlanRenewal(RenewalStanding{Grants: []gen.BillingProductAccess{comp}}, &deletedWave, *day(7), now)
		require.ErrorIs(t, err, ErrGrantedWindowRemoved)

		// Deleted recorded grace superseded at the same instant by a live later
		// wave keeps the later grace.
		p, err := PlanRenewal(RenewalStanding{Grants: []gen.BillingProductAccess{wave2}}, &deletedWave, *day(7), now)
		require.NoError(t, err)
		require.Equal(t, billing.AccessRenewalOutcomeGraceKept, p.Outcome)
		require.WithinDuration(t, *day(14), p.Deadline, 0)
		require.Equal(t, &wave2.ID, p.Grant)

		// Bounded recorded grace (EndsAt <= now, neither revoked nor deleted):
		// if no live renewal grace covers the requested deadline (e.g. a later
		// wave superseded it and was then revoked), reusing the key conflicts.
		boundedEnd := now.Add(-time.Hour)
		boundedWave := wave1
		boundedWave.EndsAt = &boundedEnd
		_, err = PlanRenewal(RenewalStanding{Grants: []gen.BillingProductAccess{comp}}, &boundedWave, *day(7), now)
		require.ErrorIs(t, err, ErrGrantedWindowRemoved)

		// Bounded recorded grace with a live moved remainder covering the exact
		// requested deadline preserves the live moved grant ID rather than
		// overwriting it with the dead recorded ID.
		liveMoved := grant("migration", "moved:eg_x:12345", 0, day(7))
		p, err = PlanRenewal(RenewalStanding{
			Grants:   []gen.BillingProductAccess{liveMoved},
			GraceIDs: map[uuid.UUID]bool{liveMoved.ID: true},
		}, &boundedWave, *day(7), now)
		require.NoError(t, err)
		require.Equal(t, billing.AccessRenewalOutcomeScheduled, p.Outcome)
		require.Equal(t, &liveMoved.ID, p.Grant)
		require.Empty(t, append(p.Cut, p.replaced...))
	})
}

func TestPullBackRangeAndVacatedSpans(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	d := func(days int) time.Time { return t0.AddDate(0, 0, days) }

	t.Run("advances target past covering paid and grant windows and chainStart past contiguous paid windows", func(t *testing.T) {
		// Refunded P1=[1d,4d) at now=2d; P2=[4d,9d) still live; active grant covers [0,3d).
		target, chainStart := pullBackRange(
			d(2), d(4),
			[]paidSpan{{start: d(4), end: d(9)}},
			[]paidSpan{{start: d(0), end: d(3)}, {start: d(9), end: d(15)}},
		)
		require.True(t, target.Equal(d(3)), "target=%v", target)
		require.True(t, chainStart.Equal(d(9)), "chainStart=%v", chainStart)
	})

	t.Run("no pullback when active coverage already spans vacated interval", func(t *testing.T) {
		target, chainStart := pullBackRange(
			d(2), d(4),
			nil,
			[]paidSpan{{start: d(1), end: d(5)}},
		)
		require.False(t, target.Before(chainStart))
	})

	t.Run("vacatedSpansOf clamps active windows to now and merges contiguous ranges", func(t *testing.T) {
		cust, prod := uuid.New(), uuid.New()
		id1, id2, id3 := uuid.New(), uuid.New(), uuid.New()
		e1, e2, e3 := d(4), d(7), d(12)
		rows := []gen.BillingProductAccess{
			{ID: id1, CustomerID: cust, ProductID: prod, StartsAt: d(1), EndsAt: &e1},
			{ID: id2, CustomerID: cust, ProductID: prod, StartsAt: d(4), EndsAt: &e2},
			{ID: id3, CustomerID: cust, ProductID: prod, StartsAt: d(10), EndsAt: &e3},
		}
		spans := vacatedSpansOf(rows, []uuid.UUID{id1, id2}, d(2))
		require.Len(t, spans, 1)
		require.True(t, spans[0].from.Equal(d(2)))
		require.True(t, spans[0].to.Equal(d(7)))
	})
}

func ids(grants []gen.BillingProductAccess) []uuid.UUID {
	out := []uuid.UUID{}
	for _, g := range grants {
		out = append(out, g.ID)
	}
	return out
}
