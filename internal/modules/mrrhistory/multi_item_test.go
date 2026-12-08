package mrrhistory

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
)

func TestItemCauseSelection(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	priceA := uuid.New()
	priceB := uuid.New()
	prodA := uuid.New()
	prodB := uuid.New()
	deleted := now

	activeSub := &gen.BillingSubscription{ID: uuid.New(), Status: "active", StartedAt: &now, ProductID: prodA, PriceID: &priceA}
	unstartedSub := &gen.BillingSubscription{ID: activeSub.ID, Status: "active", ProductID: prodA, PriceID: &priceA}
	canceledSub := &gen.BillingSubscription{ID: activeSub.ID, Status: "ended", StartedAt: &now, ProductID: prodA, PriceID: &priceA}
	prunedSub := &gen.BillingSubscription{ID: activeSub.ID, Status: "active", StartedAt: &now, DeletedAt: &deleted, ProductID: prodA, PriceID: &priceA}

	addon := &gen.BillingSubscriptionItem{ID: uuid.New(), IsPrimary: false, ProductID: prodB, PriceID: &priceB}
	primary := &gen.BillingSubscriptionItem{ID: uuid.New(), IsPrimary: true, ProductID: prodA, PriceID: &priceA}

	t.Run("non-primary item added on active subscription", func(t *testing.T) {
		c := itemCause(activeSub, activeSub, addon, level{}, level{currency: "USD", product: prodB, price: priceB, mrr: 10_000_000})
		require.Equal(t, CauseItemAdded, c)
	})

	t.Run("non-primary item activating with unstarted subscription", func(t *testing.T) {
		c := itemCause(unstartedSub, activeSub, addon, level{}, level{currency: "USD", product: prodB, price: priceB, mrr: 10_000_000})
		require.Equal(t, CauseSubscribed, c)
	})

	t.Run("non-primary item resuming with canceled subscription", func(t *testing.T) {
		c := itemCause(canceledSub, activeSub, addon, level{}, level{currency: "USD", product: prodB, price: priceB, mrr: 10_000_000})
		require.Equal(t, CauseResumed, c)
	})

	t.Run("non-primary item removed", func(t *testing.T) {
		c := itemCause(activeSub, activeSub, addon, level{currency: "USD", product: prodB, price: priceB, mrr: 10_000_000}, level{})
		require.Equal(t, CauseItemRemoved, c)
	})

	t.Run("non-primary item price change", func(t *testing.T) {
		c := itemCause(activeSub, activeSub, addon,
			level{currency: "USD", product: prodB, price: priceA, mrr: 10_000_000},
			level{currency: "USD", product: prodB, price: priceB, mrr: 20_000_000})
		require.Equal(t, CausePriceChange, c)
	})

	t.Run("non-primary item seat change", func(t *testing.T) {
		c := itemCause(activeSub, activeSub, addon,
			level{currency: "USD", product: prodB, price: priceB, mrr: 10_000_000},
			level{currency: "USD", product: prodB, price: priceB, mrr: 30_000_000})
		require.Equal(t, CauseSeatChange, c)
	})

	t.Run("pruned subscription overrides item cause", func(t *testing.T) {
		c := itemCause(activeSub, prunedSub, addon, level{currency: "USD", product: prodB, price: priceB, mrr: 10_000_000}, level{})
		require.Equal(t, CausePrune, c)
	})

	t.Run("non-primary item added while cancel_at_period_end stays true is item_added not resumed", func(t *testing.T) {
		cancelAtEnd := &gen.BillingSubscription{ID: activeSub.ID, Status: "active", CancelAtPeriodEnd: true, StartedAt: &now, ProductID: prodA, PriceID: &priceA}
		c := itemCause(cancelAtEnd, cancelAtEnd, addon, level{}, level{currency: "USD", product: prodB, price: priceB, mrr: 10_000_000})
		require.Equal(t, CauseItemAdded, c)
	})

	t.Run("non-primary item resuming when cancel_at_period_end clears", func(t *testing.T) {
		cancelAtEnd := &gen.BillingSubscription{ID: activeSub.ID, Status: "active", CancelAtPeriodEnd: true, StartedAt: &now, ProductID: prodA, PriceID: &priceA}
		c := itemCause(cancelAtEnd, activeSub, addon, level{}, level{currency: "USD", product: prodB, price: priceB, mrr: 10_000_000})
		require.Equal(t, CauseResumed, c)
	})

	t.Run("changedAt uses explicit item mutation instant rather than stale subscription updated_at", func(t *testing.T) {
		staleUpdated := now.Add(-24 * time.Hour)
		explicitAt := now.Add(2 * time.Hour)
		sub := &gen.BillingSubscription{ID: activeSub.ID, StartedAt: &staleUpdated, UpdatedAt: staleUpdated}
		require.True(t, changedAt(sub, CauseItemAdded, explicitAt).Equal(explicitAt))
		require.True(t, changedAt(sub, CauseSubscribed, explicitAt).Equal(staleUpdated))
	})

	t.Run("primary item preserves legacy causeOf behavior", func(t *testing.T) {
		c := itemCause(unstartedSub, activeSub, primary, level{}, level{currency: "USD", product: prodA, price: priceA, mrr: 30_000_000})
		require.Equal(t, CauseSubscribed, c)
	})
}

func TestLevelRowsCarrySubscriptionItemID(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	sub := &gen.BillingSubscription{ID: uuid.New(), CustomerID: uuid.New()}
	itemID := uuid.New()
	prodA, prodB := uuid.New(), uuid.New()
	priceA, priceB := uuid.New(), uuid.New()

	rows := levelRows(sub, itemID,
		level{currency: "USD", product: prodA, price: priceA, mrr: 20_000_000},
		level{currency: "USD", product: prodB, price: priceB, mrr: 35_000_000},
		now, CausePriceChange, false)
	require.Len(t, rows, 2)
	for _, r := range rows {
		require.NotNil(t, r.SubscriptionItemID)
		require.Equal(t, itemID, *r.SubscriptionItemID)
		require.Equal(t, "level", r.Kind)
	}
	require.Equal(t, int64(20_000_000), *rows[0].MRRBefore)
	require.Equal(t, int64(0), *rows[0].MRR)
	require.Equal(t, int64(0), *rows[1].MRRBefore)
	require.Equal(t, int64(35_000_000), *rows[1].MRR)
}

func TestItemTermsMRRSeats(t *testing.T) {
	amount := int64(10_000_000)
	currency := "USD"
	months := int32(1)
	p := &gen.BillingPrice{
		ID:                    uuid.New(),
		Amount:                &amount,
		Currency:              &currency,
		BillingIntervalMonths: &months,
	}
	seats3 := int32(3)
	require.Equal(t, int64(10_000_000), ItemTermsMRR(nil, p, nil))
	require.Equal(t, int64(30_000_000), ItemTermsMRR(&seats3, p, nil))
}

func TestDerivedSQLIncludesItemScoping(t *testing.T) {
	sql := With("SELECT * FROM mrr_now", "$1::uuid", "$2::timestamptz")
	require.Contains(t, sql, "mrr_items AS (")
	require.Contains(t, sql, "PARTITION BY v.subscription_id, v.subscription_item_id")
	require.Contains(t, sql, "sub_mrr_before")
	require.Contains(t, sql, "mrr_now_items AS")
	unscoped := ScheduledItemChangesSQL("mrr_now_items", "$1")
	require.Contains(t, unscoped, "i.pending_remove")
	require.NotContains(t, unscoped, "s.id = ANY(")
	require.Contains(t, ScheduledChangesSQL("mrr_now_items", "$1"), "HAVING sum(c.amount) <> 0")

	scoped := ScheduledItemChangesForSQL("ni", "$1", "$2::uuid[]")
	require.Contains(t, scoped, "i.subscription_id = ANY($2::uuid[])")
	require.Contains(t, scoped, "s.id = ANY($2::uuid[])")
	require.Contains(t, ScheduledChangesForSQL("ni", "$1", "$2::uuid[]"), "s.id = ANY($2::uuid[])")
}
