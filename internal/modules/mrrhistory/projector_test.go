package mrrhistory

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestProjectCustomerPureUnit(t *testing.T) {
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

	meta := CustomerMeta{
		SubPSP: map[uuid.UUID]uuid.UUID{sub1: pspA},
	}

	usd := "USD"
	bFalse := false
	i64 := func(v int64) *int64 { return &v }
	str := func(s string) *string { return &s }
	ts := func(v time.Time) *time.Time { return &v }

	t1 := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 2, 10, 12, 0, 0, 0, time.UTC)
	t3 := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	t4 := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	t5 := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)

	logs := []MRRLogRow{
		// Item 1a starts at $20
		{MerchantID: mid, ID: uuid.Must(uuid.NewV7()), SubscriptionID: sub1, SubscriptionItemID: &item1a, CustomerID: cid, Kind: "level", OccurredAt: t1, ChangeID: uuid.New(), Currency: &usd, ProductID: &prodA, PriceID: &priceA, MRRBefore: i64(0), MRR: i64(2000), Cause: str(CauseSubscribed), Imported: &bFalse, Returned: &bFalse},
		// Item 1b added at $10
		{MerchantID: mid, ID: uuid.Must(uuid.NewV7()), SubscriptionID: sub1, SubscriptionItemID: &item1b, CustomerID: cid, Kind: "level", OccurredAt: t2, ChangeID: uuid.New(), Currency: &usd, ProductID: &prodB, PriceID: &priceB, MRRBefore: i64(0), MRR: i64(1000), Cause: str(CauseItemAdded), Imported: &bFalse, Returned: &bFalse},
		// CAPE decided t3 ending t4, resumed AFTER ends_at at t5
		{MerchantID: mid, ID: uuid.Must(uuid.NewV7()), SubscriptionID: sub1, CustomerID: cid, Kind: "cancel", OccurredAt: t3, ChangeID: uuid.New(), Action: str("decided"), CancelType: str("user"), DecidedAt: ts(t3), EndsAt: ts(t4)},
		{MerchantID: mid, ID: uuid.Must(uuid.NewV7()), SubscriptionID: sub1, CustomerID: cid, Kind: "cancel", OccurredAt: t5, ChangeID: uuid.New(), Action: str("reversed")},
	}

	proj := ProjectCustomer(logs, meta)
	require.Len(t, proj.CancelEpisodes, 1)
	require.True(t, proj.CancelEpisodes[0].HasItems)
	require.True(t, proj.CancelEpisodes[0].EndsAt.Equal(t4))
	require.NotNil(t, proj.CancelEpisodes[0].ReversedAt)
	require.True(t, proj.CancelEpisodes[0].ReversedAt.Equal(t5))

	// 4 customer movements: new (+2000), expansion (+1000), scheduled churn (-3000 at t4), reactivation (+3000 at t5).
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
	require.Equal(t, "reactivation", proj.Movements[3].Kind)
	require.Equal(t, int64(3000), proj.Movements[3].Delta)

	// Idempotent rollup diff: DiffCustomerRollups(r, r) must be completely empty.
	r1 := BuildCustomerRollups(proj.Movements, proj.MovementLines)
	diff := DiffCustomerRollups(r1, r1)
	require.Empty(t, diff.Hourly)
	require.Empty(t, diff.Cohort)
	require.Empty(t, diff.Retention)
}

func TestCouldZeroRollupDeltas(t *testing.T) {
	// Strictly monotonic additive movements cannot produce an all-zero row.
	require.False(t, couldZeroHourly(HourlyVals{MRRDelta: 2000, LogoDelta: 1, NewMRR: 2000, NewLogos: 1}))
	require.False(t, couldZeroHourly(HourlyVals{MRRDelta: 500, ExpansionMRR: 500}))
	require.False(t, couldZeroHourly(HourlyVals{MRRDelta: -500, ContractionMRR: -500}))
	require.False(t, couldZeroHourly(HourlyVals{MRRDelta: -2000, LogoDelta: -1, ChurnMRR: -2000, ChurnLogos: -1}))
	require.False(t, couldZeroHourly(HourlyVals{MRRDelta: 2000, LogoDelta: 1, ReactivationMRR: 2000, ReactivationLogos: 1}))

	// Retractions and per-PSP signed deltas can cancel an existing row to zero.
	require.True(t, couldZeroHourly(HourlyVals{MRRDelta: -2000, LogoDelta: -1, NewMRR: -2000, NewLogos: -1}))
	require.True(t, couldZeroHourly(HourlyVals{MRRDelta: 2000, LogoDelta: 1, ChurnMRR: 2000, ChurnLogos: 1}))
	require.True(t, couldZeroHourly(HourlyVals{MRRDelta: -1000, LogoDelta: -1}))

	require.False(t, couldZeroCohort(CohortVals{CohortMembers: 1, MRRDelta: 2000, LogoDelta: 1}))
	require.True(t, couldZeroCohort(CohortVals{CohortMembers: -1, MRRDelta: -2000, LogoDelta: -1}))
	require.True(t, couldZeroCohort(CohortVals{CohortMembers: 0, MRRDelta: -500, LogoDelta: 0}))

	require.False(t, couldZeroRetention(RetentionVals{BaseMRRLost: 1000, BaseMRRDrop: 1000}))
	require.False(t, couldZeroRetention(RetentionVals{ChurnedVoluntary: 1}))
	require.True(t, couldZeroRetention(RetentionVals{BaseMRRDrop: -500}))
	require.True(t, couldZeroRetention(RetentionVals{BaseMRRCorrected: 20}))
	require.True(t, couldZeroRetention(RetentionVals{BaseMRRLost: -1000, ChurnedVoluntary: -1}))
}

func TestCanServeLayer2ExcludesDroppedRiskCases(t *testing.T) {
	require.True(t, CanServeLayer2("SELECT * FROM mrr_mv JOIN mrr_ln ON mrr_ln.movement_id = mrr_mv.id"))
	require.True(t, CanServeLayer2("SELECT * FROM mrr_ep UNION ALL SELECT * FROM mrr_ep_items"))
	require.False(t, CanServeLayer2("SELECT * FROM mrr_rc"))
}

func TestProjectCustomerLateAmendedAfterReversedIgnored(t *testing.T) {
	mid, cid, pspA, prodA, priceA := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	sub1, item1 := uuid.New(), uuid.New()
	usd := "USD"
	bFalse := false
	i64 := func(v int64) *int64 { return &v }
	str := func(s string) *string { return &s }
	ts := func(v time.Time) *time.Time { return &v }

	t1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tDecided := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	tEnds := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	tReversed := time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)
	tLateAmend := time.Date(2026, 1, 20, 0, 0, 0, 0, time.UTC)
	tBadEnds := time.Date(2026, 1, 12, 0, 0, 0, 0, time.UTC)

	logs := []MRRLogRow{
		{MerchantID: mid, ID: uuid.Must(uuid.NewV7()), SubscriptionID: sub1, SubscriptionItemID: &item1, CustomerID: cid, Kind: "level", OccurredAt: t1, ChangeID: uuid.New(), Currency: &usd, ProductID: &prodA, PriceID: &priceA, MRRBefore: i64(0), MRR: i64(1000), Cause: str(CauseSubscribed), Imported: &bFalse, Returned: &bFalse},
		{MerchantID: mid, ID: uuid.Must(uuid.NewV7()), SubscriptionID: sub1, CustomerID: cid, Kind: "cancel", OccurredAt: tDecided, ChangeID: uuid.New(), Action: str("decided"), CancelType: str("user"), DecidedAt: ts(tDecided), EndsAt: ts(tEnds)},
		{MerchantID: mid, ID: uuid.Must(uuid.NewV7()), SubscriptionID: sub1, CustomerID: cid, Kind: "cancel", OccurredAt: tReversed, ChangeID: uuid.New(), Action: str("reversed")},
		// Late amended row arriving after reversal must not overwrite stRow.
		{MerchantID: mid, ID: uuid.Must(uuid.NewV7()), SubscriptionID: sub1, CustomerID: cid, Kind: "cancel", OccurredAt: tLateAmend, ChangeID: uuid.New(), Action: str("amended"), CancelType: str("merchant"), DecidedAt: ts(tLateAmend), EndsAt: ts(tBadEnds)},
	}

	proj := ProjectCustomer(logs, CustomerMeta{SubPSP: map[uuid.UUID]uuid.UUID{sub1: pspA}})
	require.Len(t, proj.CancelEpisodes, 1)
	ep := proj.CancelEpisodes[0]
	require.Equal(t, "user", ep.CancelType)
	require.True(t, ep.DecidedAt.Equal(tDecided))
	require.True(t, ep.EndsAt.Equal(tEnds))
	require.NotNil(t, ep.ReversedAt)
	require.True(t, ep.ReversedAt.Equal(tReversed))
}

func TestBuildCustomerRollupsCustomerCentricRetention(t *testing.T) {
	volTrue := true
	cid := uuid.New()
	m1 := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	m2 := time.Date(2026, 2, 5, 0, 0, 0, 0, time.UTC)
	m2b := time.Date(2026, 2, 10, 0, 0, 0, 0, time.UTC)
	m3a := time.Date(2026, 3, 5, 0, 0, 0, 0, time.UTC)
	m3b := time.Date(2026, 3, 15, 0, 0, 0, 0, time.UTC)

	// Month 1: new $10.
	// Month 2: expand to $20, contract to $15 -> ends above opening $10 => GRR lost=0, NRR drop=-5.
	// Month 3: churn $15->0, reactivate 0->$10 -> retained at $10 => churned=0, GRR lost=5, NRR drop=5.
	movs := []Movement{
		{ID: uuid.Must(uuid.NewV7()), CustomerID: cid, Currency: "USD", OccurredAt: m1, CohortAt: m1, Delta: 1000, MRRBefore: 0, MRRAfter: 1000, LogoDelta: 1, CustomerLogoDelta: 1, Kind: "new"},
		{ID: uuid.Must(uuid.NewV7()), CustomerID: cid, Currency: "USD", OccurredAt: m2, CohortAt: m1, Delta: 1000, MRRBefore: 1000, MRRAfter: 2000, Kind: "expansion"},
		{ID: uuid.Must(uuid.NewV7()), CustomerID: cid, Currency: "USD", OccurredAt: m2b, CohortAt: m1, Delta: -500, MRRBefore: 2000, MRRAfter: 1500, Kind: "contraction"},
		{ID: uuid.Must(uuid.NewV7()), CustomerID: cid, Currency: "USD", OccurredAt: m3a, CohortAt: m1, Delta: -1500, MRRBefore: 1500, MRRAfter: 0, LogoDelta: -1, CustomerLogoDelta: -1, Kind: "churn", Voluntary: &volTrue, Cause: CauseCanceled},
		{ID: uuid.Must(uuid.NewV7()), CustomerID: cid, Currency: "USD", OccurredAt: m3b, CohortAt: m1, Delta: 1000, MRRBefore: 0, MRRAfter: 1000, LogoDelta: 1, CustomerLogoDelta: 1, Kind: "reactivation"},
	}

	rollups := BuildCustomerRollups(movs, nil)

	feb := rollups.Retention[RetentionKey{Currency: "USD", ProductID: uuid.Nil, MonthUTC: "2026-02-01"}]
	require.Equal(t, int64(-500), feb.BaseMRRDrop, "Feb NRR drop = 1000 - 1500 = -500")
	require.Equal(t, int64(0), feb.BaseMRRLost, "Feb GRR lost = max(1000 - 1500, 0) = 0 (no expand+contract double penalty)")
	require.Equal(t, int64(0), feb.ChurnedVoluntary)

	mar := rollups.Retention[RetentionKey{Currency: "USD", ProductID: uuid.Nil, MonthUTC: "2026-03-01"}]
	require.Equal(t, int64(500), mar.BaseMRRDrop, "Mar NRR drop = 1500 - 1000 = 500")
	require.Equal(t, int64(500), mar.BaseMRRLost, "Mar GRR lost = max(1500 - 1000, 0) = 500")
	require.Equal(t, int64(0), mar.ChurnedVoluntary, "Mar reactivated customer must not count as churned")
}
