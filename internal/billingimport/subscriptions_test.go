package billingimport

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
)

func TestDeclaredSubscriptionDatesValidation(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	asOf := now
	futureAsOf := now.Add(48 * time.Hour)
	before := now.Add(-30 * 24 * time.Hour)
	mid := now.Add(-15 * 24 * time.Hour)
	afterNowBeforeFutureAsOf := now.Add(24 * time.Hour)
	afterBoth := futureAsOf.Add(time.Hour)
	zero := time.Time{}

	t.Run("started_at validation", func(t *testing.T) {
		require.Empty(t, invalidStartedAt(nil, nil, asOf, now))
		require.Empty(t, invalidStartedAt(&before, nil, asOf, now))
		require.Empty(t, invalidStartedAt(&asOf, nil, asOf, now))
		require.Empty(t, invalidStartedAt(&before, &billing.DeclaredEnd{At: mid}, asOf, now))
		require.Empty(t, invalidStartedAt(&mid, &billing.DeclaredEnd{At: mid}, asOf, now))
		require.Empty(t, invalidStartedAt(&before, &billing.DeclaredEnd{}, asOf, now))

		require.Contains(t, invalidStartedAt(&zero, nil, asOf, now), "zero")
		require.Contains(t, invalidStartedAt(&afterBoth, nil, asOf, now), "after as_of")
		require.Contains(t, invalidStartedAt(&afterNowBeforeFutureAsOf, nil, futureAsOf, now), "in the future")
		require.Contains(t, invalidStartedAt(&mid, &billing.DeclaredEnd{At: before}, asOf, now), "after end.at")
	})

	t.Run("declared end dates use the same precision as stored dates", func(t *testing.T) {
		for _, tc := range []struct {
			fraction time.Duration
			stored   time.Duration
		}{
			{500 * time.Nanosecond, 0},
			{750 * time.Nanosecond, time.Microsecond},
			{1500 * time.Nanosecond, 2 * time.Microsecond},
			{time.Second - 250*time.Nanosecond, time.Second},
		} {
			canceledAt := before.Add(tc.fraction)
			row := newEndRow(uuid.New(), &billing.DeclaredEnd{At: mid.Add(tc.fraction), CanceledAt: &canceledAt})
			require.True(t, row.EndedAt.Equal(mid.Add(tc.stored)), "end at %v rounded to %s", tc.fraction, row.EndedAt)
			require.True(t, row.CanceledAt.Equal(before.Add(tc.stored)), "cancel at %v rounded to %s", tc.fraction, row.CanceledAt)
		}
	})

	t.Run("history validation rejects past as_of and future now", func(t *testing.T) {
		require.Empty(t, invalidHistory(nil, asOf, now))
		require.Empty(t, invalidHistory([]billing.DeclaredAccessWindow{
			{StartsAt: before, EndsAt: mid},
			{StartsAt: mid, EndsAt: now},
		}, asOf, now))

		require.Contains(t, invalidHistory([]billing.DeclaredAccessWindow{{StartsAt: zero, EndsAt: mid}}, asOf, now), "required")
		require.Contains(t, invalidHistory([]billing.DeclaredAccessWindow{{StartsAt: before, EndsAt: zero}}, asOf, now), "required")
		require.Contains(t, invalidHistory([]billing.DeclaredAccessWindow{{StartsAt: mid, EndsAt: mid}}, asOf, now), "before ends_at")
		require.Contains(t, invalidHistory([]billing.DeclaredAccessWindow{{StartsAt: mid, EndsAt: before}}, asOf, now), "before ends_at")
		require.Contains(t, invalidHistory([]billing.DeclaredAccessWindow{{StartsAt: mid, EndsAt: afterBoth}}, asOf, now), "after as_of")
		// Even if book.AsOf is in the future, history windows extending past now are rejected.
		require.Contains(t, invalidHistory([]billing.DeclaredAccessWindow{{StartsAt: mid, EndsAt: afterNowBeforeFutureAsOf}}, futureAsOf, now), "in the future")
	})

	t.Run("group equivalence for started_at and history", func(t *testing.T) {
		loc := time.FixedZone("UTC-5", -5*3600)
		beforeLocal := before.In(loc)
		midLocal := mid.In(loc)
		asOfLocal := asOf.In(loc)

		require.True(t, sameTimePtr(nil, nil))
		require.False(t, sameTimePtr(&before, nil))
		require.True(t, sameTimePtr(&before, &beforeLocal))
		require.False(t, sameTimePtr(&before, &mid))

		w1 := []billing.DeclaredAccessWindow{
			{StartsAt: before, EndsAt: mid},
			{StartsAt: mid, EndsAt: asOf},
		}
		w2 := []billing.DeclaredAccessWindow{
			{StartsAt: midLocal, EndsAt: asOfLocal},
			{StartsAt: beforeLocal, EndsAt: midLocal},
		}
		w3 := []billing.DeclaredAccessWindow{
			{StartsAt: before, EndsAt: asOf},
		}
		require.True(t, sameDeclaredHistory(nil, nil))
		require.True(t, sameDeclaredHistory(w1, w2))
		require.False(t, sameDeclaredHistory(w1, w3))
		require.False(t, sameDeclaredHistory(w1, nil))
	})

	t.Run("newLandRow preserves started_at in UTC", func(t *testing.T) {
		loc := time.FixedZone("UTC+2", 2*3600)
		startedLocal := before.In(loc)
		row := newLandRow(0, subFact{
			d: billing.DeclaredSubscription{
				SourceID:           "sub-1",
				Customer:           billing.CustomerID(uuid.New()),
				Rail:               billing.RailStripe,
				RailSubscriptionID: "sub_123",
				StartedAt:          &startedLocal,
			},
			psp:     uuid.New(),
			product: uuid.New(),
		}, asOf, now)
		require.NotNil(t, row.StartedAt)
		require.Equal(t, time.UTC, row.StartedAt.Location())
		require.True(t, row.StartedAt.Equal(before))

		undated := newLandRow(1, subFact{
			d: billing.DeclaredSubscription{
				SourceID:           "sub-2",
				Customer:           billing.CustomerID(uuid.New()),
				Rail:               billing.RailStripe,
				RailSubscriptionID: "sub_456",
			},
			psp:     uuid.New(),
			product: uuid.New(),
		}, asOf, now)
		require.Nil(t, undated.StartedAt)
	})

	t.Run("newLandRow lands future-dated cancels as active with cancel_at_period_end", func(t *testing.T) {
		futureEnd := now.Add(14 * 24 * time.Hour)
		canceledAt := now.Add(-24 * time.Hour)
		earlierAsOf := now.Add(-48 * time.Hour)

		// Future-dated cancel with explicit canceled_at.
		future := newLandRow(0, subFact{
			d: billing.DeclaredSubscription{
				SourceID:           "sub-future",
				Customer:           billing.CustomerID(uuid.New()),
				Rail:               billing.RailNMI,
				RailSubscriptionID: "sched_future",
				End:                &billing.DeclaredEnd{At: futureEnd, CanceledAt: &canceledAt, EndReason: billing.EndReasonUser},
			},
			psp:     uuid.New(),
			product: uuid.New(),
		}, earlierAsOf, now)
		require.Equal(t, "active", future.Status)
		require.True(t, future.CancelAtPeriodEnd)
		require.NotNil(t, future.CurrentPeriodEndsAt)
		require.True(t, future.CurrentPeriodEndsAt.Equal(futureEnd))
		require.Nil(t, future.EndedAt)
		require.NotNil(t, future.CanceledAt)
		require.True(t, future.CanceledAt.Equal(canceledAt))
		require.NotNil(t, future.EndReason)
		require.Equal(t, "user", *future.EndReason)

		// Future-dated cancel without canceled_at coalesces to min(asOf, now).
		noCanceledAt := newLandRow(1, subFact{
			d: billing.DeclaredSubscription{
				SourceID:           "sub-future-no-canceled-at",
				Customer:           billing.CustomerID(uuid.New()),
				Rail:               billing.RailCCBill,
				RailSubscriptionID: "cc_future",
				End:                &billing.DeclaredEnd{At: futureEnd},
			},
			psp:     uuid.New(),
			product: uuid.New(),
		}, earlierAsOf, now)
		require.Equal(t, "active", noCanceledAt.Status)
		require.True(t, noCanceledAt.CancelAtPeriodEnd)
		require.NotNil(t, noCanceledAt.CurrentPeriodEndsAt)
		require.True(t, noCanceledAt.CurrentPeriodEndsAt.Equal(futureEnd))
		require.Nil(t, noCanceledAt.EndedAt)
		require.NotNil(t, noCanceledAt.CanceledAt)
		require.True(t, noCanceledAt.CanceledAt.Equal(earlierAsOf))
		require.NotNil(t, noCanceledAt.EndReason)
		require.Equal(t, "unknown", *noCanceledAt.EndReason)

		// Past-ended cancel stays ended.
		past := newLandRow(2, subFact{
			d: billing.DeclaredSubscription{
				SourceID:           "sub-past",
				Customer:           billing.CustomerID(uuid.New()),
				Rail:               billing.RailNMI,
				RailSubscriptionID: "sched_past",
				End:                &billing.DeclaredEnd{At: mid, EndReason: billing.EndReasonUser},
			},
			psp:     uuid.New(),
			product: uuid.New(),
		}, earlierAsOf, now)
		require.Equal(t, "ended", past.Status)
		require.NotNil(t, past.EndReason)
		require.Equal(t, "user", *past.EndReason)
		require.False(t, past.CancelAtPeriodEnd)
		require.Nil(t, past.CurrentPeriodEndsAt)
		require.NotNil(t, past.EndedAt)
		require.True(t, past.EndedAt.Equal(mid))

		// Chargeback never stays active even with future end.at.
		cb := newLandRow(3, subFact{
			d: billing.DeclaredSubscription{
				SourceID:           "sub-cb",
				Customer:           billing.CustomerID(uuid.New()),
				Rail:               billing.RailNMI,
				RailSubscriptionID: "sched_cb",
				End:                &billing.DeclaredEnd{At: futureEnd, EndReason: billing.EndReasonChargeback},
			},
			psp:     uuid.New(),
			product: uuid.New(),
		}, earlierAsOf, now)
		require.Equal(t, "ended", cb.Status)
		require.NotNil(t, cb.EndReason)
		require.Equal(t, "chargeback", *cb.EndReason)
		require.False(t, cb.CancelAtPeriodEnd)
		require.NotNil(t, cb.EndedAt)
	})

	t.Run("dedupHistoryRows collapses duplicate starts_at per subscription", func(t *testing.T) {
		subA, subB := uuid.New(), uuid.New()
		cust, prod := uuid.New(), uuid.New()
		in := []historyRow{
			{SubscriptionID: subA, CustomerID: cust, ProductID: prod, StartsAt: before, EndsAt: mid},
			{SubscriptionID: subA, CustomerID: cust, ProductID: prod, StartsAt: before.In(time.FixedZone("UTC-3", -3*3600)), EndsAt: now},
			{SubscriptionID: subA, CustomerID: cust, ProductID: prod, StartsAt: mid, EndsAt: now},
			{SubscriptionID: subB, CustomerID: cust, ProductID: prod, StartsAt: before, EndsAt: mid},
		}
		got := dedupHistoryRows(in)
		require.Len(t, got, 3)
		require.Equal(t, subA, got[0].SubscriptionID)
		require.True(t, got[0].StartsAt.Equal(before))
		require.True(t, got[0].EndsAt.Equal(now), "duplicate starts_at keeps latest ends_at")
		require.Equal(t, subA, got[1].SubscriptionID)
		require.True(t, got[1].StartsAt.Equal(mid))
		require.Equal(t, subB, got[2].SubscriptionID)
	})
}
