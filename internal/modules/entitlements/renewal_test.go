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
	moved := grant("migration", "moved:eg_x", 5, day(20))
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
		{name: "a grace a paid pass moved is kept", standing: RenewalStanding{Grants: []gen.BillingProductAccess{dated, moved}},
			outcome: billing.AccessRenewalOutcomeGraceKept, ends: day(20)},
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
}

func ids(grants []gen.BillingProductAccess) []uuid.UUID {
	out := []uuid.UUID{}
	for _, g := range grants {
		out = append(out, g.ID)
	}
	return out
}
