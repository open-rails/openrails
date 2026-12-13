package mrrhistory

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
)

func testFixedPrice(id, prodID uuid.UUID, currency string, amount int64, months int32) *gen.BillingPrice {
	return &gen.BillingPrice{
		ID:                    id,
		ProductID:             prodID,
		Currency:              &currency,
		Amount:                &amount,
		BillingIntervalMonths: &months,
	}
}

func TestDeriveCustomerMRR_MultiItemAndCancelThenResume(t *testing.T) {
	mid := uuid.New()
	cid := uuid.New()
	pspA := uuid.New()
	prodA := uuid.New()
	prodB := uuid.New()
	priceA := uuid.New()
	priceB := uuid.New()
	sub1 := uuid.New()
	item1a := uuid.New()
	item1b := uuid.New()

	str := func(s string) *string { return &s }
	ts := func(v time.Time) *time.Time { return &v }
	i32 := func(v int32) *int32 { return &v }

	t1 := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 2, 10, 12, 0, 0, 0, time.UTC)
	t3 := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	t4 := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	t5 := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)

	in := CustomerMRRInput{
		MerchantID:         mid,
		CustomerID:         cid,
		PSPLive:            map[uuid.UUID]bool{pspA: true},
		MerchantHasLivePSP: true,
		Prices: map[uuid.UUID]*gen.BillingPrice{
			priceA: testFixedPrice(priceA, prodA, "USD", 2000, 1),
			priceB: testFixedPrice(priceB, prodB, "USD", 1000, 1),
		},
		Subscriptions: []gen.BillingSubscription{
			{
				MerchantID: mid,
				ID:         sub1,
				CustomerID: cid,
				PspID:      pspA,
				ProductID:  prodA,
				PriceID:    &priceA,
				Status:     "active",
				StartedAt:  ts(t1),
				CreatedAt:  t1,
				UpdatedAt:  t5,
			},
		},
		ItemsBySub: map[uuid.UUID][]gen.BillingSubscriptionItem{
			sub1: {
				{
					MerchantID:     mid,
					ID:             item1a,
					SubscriptionID: sub1,
					CustomerID:     cid,
					ProductID:      prodA,
					PriceID:        &priceA,
					IsPrimary:      true,
					Quantity:       i32(1),
					CreatedAt:      t1,
					UpdatedAt:      t1,
				},
				{
					MerchantID:     mid,
					ID:             item1b,
					SubscriptionID: sub1,
					CustomerID:     cid,
					ProductID:      prodB,
					PriceID:        &priceB,
					IsPrimary:      false,
					Quantity:       i32(1),
					CreatedAt:      t2,
					UpdatedAt:      t2,
				},
			},
		},
		ChangesBySub: map[uuid.UUID][]SubChange{
			sub1: {
				{
					ID:                 uuid.Must(uuid.NewV7()),
					SubscriptionID:     sub1,
					Kind:               "item_added",
					SubscriptionItemID: &item1b,
					ToPriceID:          &priceB,
					ToQuantity:         i32(1),
					OccurredAt:         t2,
					TxXid:              101,
				},
				{
					ID:             uuid.Must(uuid.NewV7()),
					SubscriptionID: sub1,
					Kind:           "status",
					CancelAction:   str("decided"),
					EndReason:      str("user"),
					ToCanceledAt:   ts(t3),
					ToEndedAt:      ts(t4),
					OccurredAt:     t3,
					TxXid:          102,
				},
				{
					ID:             uuid.Must(uuid.NewV7()),
					SubscriptionID: sub1,
					Kind:           "status",
					CancelAction:   str("reversed"),
					OccurredAt:     t5,
					TxXid:          103,
				},
			},
		},
	}

	proj := DeriveCustomerMRR(in)
	require.Len(t, proj.Movements, 4)
	require.Equal(t, "new", proj.Movements[0].Kind)
	require.Equal(t, int64(2000), proj.Movements[0].Delta)
	require.Equal(t, "expansion", proj.Movements[1].Kind)
	require.Equal(t, int64(1000), proj.Movements[1].Delta)
	require.Equal(t, "churn", proj.Movements[2].Kind)
	require.Equal(t, int64(-3000), proj.Movements[2].Delta)
	require.True(t, proj.Movements[2].Scheduled)
	require.NotNil(t, proj.Movements[2].Voluntary)
	require.True(t, *proj.Movements[2].Voluntary)
	require.True(t, proj.Movements[2].OccurredAt.Equal(t4))
	require.Equal(t, "reactivation", proj.Movements[3].Kind)
	require.Equal(t, int64(3000), proj.Movements[3].Delta)
	require.True(t, proj.Movements[3].OccurredAt.Equal(t5))

	// Deterministic UUIDv5 IDs on repeated derivation.
	proj2 := DeriveCustomerMRR(in)
	got1, err := json.Marshal(proj)
	require.NoError(t, err)
	got2, err := json.Marshal(proj2)
	require.NoError(t, err)
	require.JSONEq(t, string(got1), string(got2))
}

func TestDeriveCustomerMRR_LateAmendedAfterReversedIgnored(t *testing.T) {
	mid, cid, pspA, prodA, priceA := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	sub1, item1 := uuid.New(), uuid.New()
	str := func(s string) *string { return &s }
	ts := func(v time.Time) *time.Time { return &v }
	i32 := func(v int32) *int32 { return &v }

	t1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tDecided := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	tEnds := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	tReversed := time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)
	tLateAmend := time.Date(2026, 1, 20, 0, 0, 0, 0, time.UTC)
	tBadEnds := time.Date(2026, 1, 12, 0, 0, 0, 0, time.UTC)

	proj := DeriveCustomerMRR(CustomerMRRInput{
		MerchantID:         mid,
		CustomerID:         cid,
		PSPLive:            map[uuid.UUID]bool{pspA: true},
		MerchantHasLivePSP: true,
		Prices: map[uuid.UUID]*gen.BillingPrice{
			priceA: testFixedPrice(priceA, prodA, "USD", 1000, 1),
		},
		Subscriptions: []gen.BillingSubscription{
			{MerchantID: mid, ID: sub1, CustomerID: cid, PspID: pspA, ProductID: prodA, PriceID: &priceA, Status: "active", StartedAt: ts(t1), CreatedAt: t1, UpdatedAt: tLateAmend},
		},
		ItemsBySub: map[uuid.UUID][]gen.BillingSubscriptionItem{
			sub1: {
				{MerchantID: mid, ID: item1, SubscriptionID: sub1, CustomerID: cid, ProductID: prodA, PriceID: &priceA, IsPrimary: true, Quantity: i32(1), CreatedAt: t1, UpdatedAt: t1},
			},
		},
		ChangesBySub: map[uuid.UUID][]SubChange{
			sub1: {
				{ID: uuid.Must(uuid.NewV7()), SubscriptionID: sub1, Kind: "status", CancelAction: str("decided"), EndReason: str("user"), ToCanceledAt: ts(tDecided), ToEndedAt: ts(tEnds), OccurredAt: tDecided, TxXid: 1},
				{ID: uuid.Must(uuid.NewV7()), SubscriptionID: sub1, Kind: "status", CancelAction: str("reversed"), OccurredAt: tReversed, TxXid: 2},
				{ID: uuid.Must(uuid.NewV7()), SubscriptionID: sub1, Kind: "status", CancelAction: str("amended"), EndReason: str("merchant"), ToCanceledAt: ts(tLateAmend), ToEndedAt: ts(tBadEnds), OccurredAt: tLateAmend, TxXid: 3},
			},
		},
	})
	// Reversed before ends_at => subscription never churned, late amended is ignored.
	require.Len(t, proj.Movements, 1)
	require.Equal(t, "new", proj.Movements[0].Kind)
	require.Equal(t, int64(1000), proj.Movements[0].MRRAfter)
}

func TestDeriveCustomerMRR_PruneSuppressesScheduledEnd(t *testing.T) {
	mid, cid, pspA, prodA, priceA := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	sub1, item1 := uuid.New(), uuid.New()
	str := func(s string) *string { return &s }
	ts := func(v time.Time) *time.Time { return &v }
	i32 := func(v int32) *int32 { return &v }

	tStart := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tCancel := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	tPrune := time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)
	tEnd := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)

	proj := DeriveCustomerMRR(CustomerMRRInput{
		MerchantID:         mid,
		CustomerID:         cid,
		PSPLive:            map[uuid.UUID]bool{pspA: true},
		MerchantHasLivePSP: true,
		Prices: map[uuid.UUID]*gen.BillingPrice{
			priceA: testFixedPrice(priceA, prodA, "USD", 2000, 1),
		},
		Subscriptions: []gen.BillingSubscription{
			{MerchantID: mid, ID: sub1, CustomerID: cid, PspID: pspA, ProductID: prodA, PriceID: &priceA, Status: "ended", EndReason: str("user"), StartedAt: ts(tStart), CanceledAt: ts(tCancel), EndedAt: ts(tEnd), DeletedAt: ts(tPrune), CreatedAt: tStart, UpdatedAt: tPrune},
		},
		ItemsBySub: map[uuid.UUID][]gen.BillingSubscriptionItem{
			sub1: {
				{MerchantID: mid, ID: item1, SubscriptionID: sub1, CustomerID: cid, ProductID: prodA, PriceID: &priceA, IsPrimary: true, Quantity: i32(1), CreatedAt: tStart, UpdatedAt: tStart},
			},
		},
		ChangesBySub: map[uuid.UUID][]SubChange{
			sub1: {
				{ID: uuid.Must(uuid.NewV7()), SubscriptionID: sub1, Kind: "status", CancelAction: str("decided"), EndReason: str("user"), ToCanceledAt: ts(tCancel), ToEndedAt: ts(tEnd), OccurredAt: tCancel, TxXid: 1},
			},
		},
	})
	require.Len(t, proj.Movements, 2)
	require.Equal(t, "new", proj.Movements[0].Kind)
	require.Equal(t, "correction", proj.Movements[1].Kind)
	require.Equal(t, CausePrune, proj.Movements[1].Cause)
	require.True(t, proj.Movements[1].OccurredAt.Equal(tPrune))
	require.Equal(t, int64(0), proj.Movements[1].MRRAfter)
}

func TestDeriveCustomerMRR_LiveMoneyFilter(t *testing.T) {
	mid, cid, livePSP, testPSP, prodA, priceA := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	subTest, itemTest := uuid.New(), uuid.New()
	ts := func(v time.Time) *time.Time { return &v }
	i32 := func(v int32) *int32 { return &v }
	t1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	base := CustomerMRRInput{
		MerchantID: mid,
		CustomerID: cid,
		Prices: map[uuid.UUID]*gen.BillingPrice{
			priceA: testFixedPrice(priceA, prodA, "USD", 2000, 1),
		},
		Subscriptions: []gen.BillingSubscription{
			{MerchantID: mid, ID: subTest, CustomerID: cid, PspID: testPSP, ProductID: prodA, PriceID: &priceA, Status: "active", StartedAt: ts(t1), CreatedAt: t1, UpdatedAt: t1},
		},
		ItemsBySub: map[uuid.UUID][]gen.BillingSubscriptionItem{
			subTest: {
				{MerchantID: mid, ID: itemTest, SubscriptionID: subTest, CustomerID: cid, ProductID: prodA, PriceID: &priceA, IsPrimary: true, Quantity: i32(1), CreatedAt: t1, UpdatedAt: t1},
			},
		},
	}

	// Test-only merchant includes test PSP subscription.
	base.PSPLive = map[uuid.UUID]bool{testPSP: false}
	base.MerchantHasLivePSP = false
	require.Len(t, DeriveCustomerMRR(base).Movements, 1)

	// Once a live PSP exists, test PSP subscription is excluded.
	base.PSPLive = map[uuid.UUID]bool{livePSP: true, testPSP: false}
	base.MerchantHasLivePSP = true
	require.Empty(t, DeriveCustomerMRR(base).Movements)
}
