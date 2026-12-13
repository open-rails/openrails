package mrrhistory

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
)

func TestDeriveCustomerMRR_ItemCauses(t *testing.T) {
	mid, cid, pspA := uuid.New(), uuid.New(), uuid.New()
	prodA, prodB := uuid.New(), uuid.New()
	priceA, priceB, priceB2 := uuid.New(), uuid.New(), uuid.New()
	subID, primaryID, addonID := uuid.New(), uuid.New(), uuid.New()

	ts := func(v time.Time) *time.Time { return &v }
	i32 := func(v int32) *int32 { return &v }

	t1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	t3 := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	t4 := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	t5 := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)

	proj := DeriveCustomerMRR(CustomerMRRInput{
		MerchantID:         mid,
		CustomerID:         cid,
		PSPLive:            map[uuid.UUID]bool{pspA: true},
		MerchantHasLivePSP: true,
		Prices: map[uuid.UUID]*gen.BillingPrice{
			priceA:  testFixedPrice(priceA, prodA, "USD", 20_000_000, 1),
			priceB:  testFixedPrice(priceB, prodB, "USD", 10_000_000, 1),
			priceB2: testFixedPrice(priceB2, prodB, "USD", 15_000_000, 1),
		},
		Subscriptions: []gen.BillingSubscription{
			{MerchantID: mid, ID: subID, CustomerID: cid, PspID: pspA, ProductID: prodA, PriceID: &priceA, Status: "active", StartedAt: ts(t1), CreatedAt: t1, UpdatedAt: t5},
		},
		ItemsBySub: map[uuid.UUID][]gen.BillingSubscriptionItem{
			subID: {
				{MerchantID: mid, ID: primaryID, SubscriptionID: subID, CustomerID: cid, ProductID: prodA, PriceID: &priceA, IsPrimary: true, Quantity: i32(1), CreatedAt: t1, UpdatedAt: t1},
				{MerchantID: mid, ID: addonID, SubscriptionID: subID, CustomerID: cid, ProductID: prodB, PriceID: &priceB2, IsPrimary: false, Quantity: i32(3), CreatedAt: t2, UpdatedAt: t5, RemovedAt: ts(t5)},
			},
		},
		ChangesBySub: map[uuid.UUID][]SubChange{
			subID: {
				{ID: uuid.Must(uuid.NewV7()), SubscriptionID: subID, Kind: "item_added", SubscriptionItemID: &addonID, ToPriceID: &priceB, ToQuantity: i32(1), OccurredAt: t2, TxXid: 10},
				{ID: uuid.Must(uuid.NewV7()), SubscriptionID: subID, Kind: "item_updated", SubscriptionItemID: &addonID, FromPriceID: &priceB, ToPriceID: &priceB2, FromQuantity: i32(1), ToQuantity: i32(1), OccurredAt: t3, TxXid: 11},
				{ID: uuid.Must(uuid.NewV7()), SubscriptionID: subID, Kind: "item_updated", SubscriptionItemID: &addonID, FromPriceID: &priceB2, ToPriceID: &priceB2, FromQuantity: i32(1), ToQuantity: i32(3), OccurredAt: t4, TxXid: 12},
				{ID: uuid.Must(uuid.NewV7()), SubscriptionID: subID, Kind: "item_removed", SubscriptionItemID: &addonID, FromPriceID: &priceB2, FromQuantity: i32(3), OccurredAt: t5, TxXid: 13},
			},
		},
	})

	require.Len(t, proj.Movements, 5)
	require.Equal(t, CauseSubscribed, proj.Movements[0].Cause)
	require.Equal(t, int64(20_000_000), proj.Movements[0].MRRAfter)
	require.Equal(t, CauseItemAdded, proj.Movements[1].Cause)
	require.Equal(t, int64(30_000_000), proj.Movements[1].MRRAfter)
	require.Equal(t, CausePriceChange, proj.Movements[2].Cause)
	require.Equal(t, int64(35_000_000), proj.Movements[2].MRRAfter)
	require.Equal(t, CauseSeatChange, proj.Movements[3].Cause)
	require.Equal(t, int64(65_000_000), proj.Movements[3].MRRAfter)
	require.Equal(t, CauseItemRemoved, proj.Movements[4].Cause)
	require.Equal(t, int64(20_000_000), proj.Movements[4].MRRAfter)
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

func TestProjectionSQLIncludesItemScoping(t *testing.T) {
	sql := WithProjection("SELECT * FROM mrr_now", "$1::uuid", "$2::timestamptz")
	require.Contains(t, sql, "mrr_now AS (")
	require.Contains(t, sql, "billing.mrr_movement_lines")
	require.Contains(t, sql, "DISTINCT ON (l.subscription_id, l.subscription_item_id)")

	unscoped := ScheduledItemChangesSQL("mrr_now_items", "$1")
	require.Contains(t, unscoped, "i.pending_remove")
	require.NotContains(t, unscoped, "s.id = ANY(")
	require.Contains(t, ScheduledChangesSQL("mrr_now_items", "$1"), "HAVING sum(c.amount) <> 0")

	scoped := ScheduledItemChangesForSQL("ni", "$1", "$2::uuid[]")
	require.Contains(t, scoped, "i.subscription_id = ANY($2::uuid[])")
	require.Contains(t, scoped, "s.id = ANY($2::uuid[])")
	require.Contains(t, ScheduledChangesForSQL("ni", "$1", "$2::uuid[]"), "s.id = ANY($2::uuid[])")
}
