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
		})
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
		})
		require.Nil(t, undated.StartedAt)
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

func TestLandingAccessStartAnchorsToBookAsOf(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	asOfPast := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	asOfFuture := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)

	lPast := &landing{book: DeclaredBilling{AsOf: asOfPast}, now: now}
	require.True(t, lPast.accessStart().Equal(asOfPast), "past book.AsOf anchors provisional grace at book.AsOf")

	lSame := &landing{book: DeclaredBilling{AsOf: now}, now: now}
	require.True(t, lSame.accessStart().Equal(now))

	lFuture := &landing{book: DeclaredBilling{AsOf: asOfFuture}, now: now}
	require.True(t, lFuture.accessStart().Equal(now), "future book.AsOf caps provisional grace start at now")

	lZero := &landing{now: now}
	require.True(t, lZero.accessStart().Equal(now))
}

func TestKeepsProvisionalAccess(t *testing.T) {
	accessStart := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	loc := time.FixedZone("UTC-5", -5*3600)

	require.True(t, keepsProvisionalAccess(nil, accessStart), "nil history fails open")
	require.True(t, keepsProvisionalAccess([]billing.DeclaredAccessWindow{}, accessStart), "empty history fails open")
	require.True(t, keepsProvisionalAccess([]billing.DeclaredAccessWindow{
		{StartsAt: accessStart.Add(-30 * 24 * time.Hour), EndsAt: accessStart},
	}, accessStart), "history ending at accessStart hands off to provisional grace")
	require.True(t, keepsProvisionalAccess([]billing.DeclaredAccessWindow{
		{StartsAt: accessStart.Add(-60 * 24 * time.Hour), EndsAt: accessStart.Add(-30 * 24 * time.Hour)},
		{StartsAt: accessStart.Add(-20 * 24 * time.Hour), EndsAt: accessStart.In(loc)},
	}, accessStart), "any window reaching accessStart keeps provisional grace regardless of timezone")

	require.False(t, keepsProvisionalAccess([]billing.DeclaredAccessWindow{
		{StartsAt: accessStart.Add(-97 * 24 * time.Hour), EndsAt: accessStart.Add(-37 * 24 * time.Hour)},
	}, accessStart), "history ending over a month before accessStart opens no provisional grace")
	require.False(t, keepsProvisionalAccess([]billing.DeclaredAccessWindow{
		{StartsAt: accessStart.Add(-180 * 24 * time.Hour), EndsAt: accessStart.Add(-4 * 24 * time.Hour)},
	}, accessStart), "history ending strictly before accessStart opens no provisional grace")
}
