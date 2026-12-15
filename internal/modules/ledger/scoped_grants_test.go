package ledger

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
)

func TestMatchesScopeFailClosed(t *testing.T) {
	prodA := uuid.MustParse("00000000-0000-0000-0000-000000000001")
	prodB := uuid.MustParse("00000000-0000-0000-0000-000000000002")
	zeroUUID := uuid.Nil

	cases := []struct {
		name   string
		grant  GrantScope
		target DrawScope
		want   bool
	}{
		{
			name:   "unrestricted matches empty scope",
			grant:  GrantScope{},
			target: DrawScope{},
			want:   true,
		},
		{
			name:   "unrestricted matches fully specified usage scope",
			grant:  GrantScope{},
			target: DrawScope{Origin: billing.InvoiceOriginUsage, ProductID: &prodA, MeterKey: "tokens"},
			want:   true,
		},
		{
			name:   "origin-scoped matches target origin",
			grant:  GrantScope{Origins: []billing.InvoiceOrigin{billing.InvoiceOriginCheckout, billing.InvoiceOriginSubscription}},
			target: DrawScope{Origin: billing.InvoiceOriginCheckout, ProductID: &prodA},
			want:   true,
		},
		{
			name:   "origin-scoped rejects non-matching origin",
			grant:  GrantScope{Origins: []billing.InvoiceOrigin{billing.InvoiceOriginCheckout}},
			target: DrawScope{Origin: billing.InvoiceOriginUsage, ProductID: &prodA, MeterKey: "tokens"},
			want:   false,
		},
		{
			name:   "origin-scoped fails closed when target origin is empty",
			grant:  GrantScope{Origins: []billing.InvoiceOrigin{billing.InvoiceOriginCheckout}},
			target: DrawScope{ProductID: &prodA},
			want:   false,
		},
		{
			name:   "product-scoped matches target product",
			grant:  GrantScope{ProductIDs: []uuid.UUID{prodA}},
			target: DrawScope{Origin: billing.InvoiceOriginCheckout, ProductID: &prodA},
			want:   true,
		},
		{
			name:   "product-scoped rejects different product",
			grant:  GrantScope{ProductIDs: []uuid.UUID{prodA}},
			target: DrawScope{Origin: billing.InvoiceOriginCheckout, ProductID: &prodB},
			want:   false,
		},
		{
			name:   "product-scoped fails closed when target product is nil (shipping or running charge)",
			grant:  GrantScope{ProductIDs: []uuid.UUID{prodA}},
			target: DrawScope{Origin: billing.InvoiceOriginCheckout},
			want:   false,
		},
		{
			name:   "product-scoped fails closed when target product is zero UUID",
			grant:  GrantScope{ProductIDs: []uuid.UUID{prodA}},
			target: DrawScope{Origin: billing.InvoiceOriginCheckout, ProductID: &zeroUUID},
			want:   false,
		},
		{
			name:   "meter-scoped matches usage target with meter",
			grant:  GrantScope{MeterKeys: []string{"tokens"}},
			target: DrawScope{Origin: billing.InvoiceOriginUsage, ProductID: &prodA, MeterKey: "tokens"},
			want:   true,
		},
		{
			name:   "meter-scoped rejects different meter",
			grant:  GrantScope{MeterKeys: []string{"tokens"}},
			target: DrawScope{Origin: billing.InvoiceOriginUsage, ProductID: &prodA, MeterKey: "gpu_seconds"},
			want:   false,
		},
		{
			name:   "meter-scoped fails closed when target meter is empty (checkout or running charge)",
			grant:  GrantScope{MeterKeys: []string{"tokens"}},
			target: DrawScope{Origin: billing.InvoiceOriginCheckout, ProductID: &prodA},
			want:   false,
		},
		{
			name: "combined product+meter+origin matches only when all axes match",
			grant: GrantScope{
				ProductIDs: []uuid.UUID{prodA},
				MeterKeys:  []string{"tokens"},
				Origins:    []billing.InvoiceOrigin{billing.InvoiceOriginUsage},
			},
			target: DrawScope{Origin: billing.InvoiceOriginUsage, ProductID: &prodA, MeterKey: "tokens"},
			want:   true,
		},
		{
			name: "combined product+meter+origin rejects when one axis mismatches",
			grant: GrantScope{
				ProductIDs: []uuid.UUID{prodA},
				MeterKeys:  []string{"tokens"},
				Origins:    []billing.InvoiceOrigin{billing.InvoiceOriginUsage},
			},
			target: DrawScope{Origin: billing.InvoiceOriginUsage, ProductID: &prodB, MeterKey: "tokens"},
			want:   false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, MatchesScope(tc.grant, tc.target))
		})
	}
}

func TestValidateAndCanonicalizeGrantScope(t *testing.T) {
	prodA := uuid.MustParse("00000000-0000-0000-0000-000000000001")
	prodB := uuid.MustParse("00000000-0000-0000-0000-000000000002")

	// Empty slices normalize to nil.
	empty := CanonicalizeGrantScope(GrantScope{
		ProductIDs: []uuid.UUID{},
		MeterKeys:  []string{},
		Origins:    []billing.InvoiceOrigin{},
	})
	require.Nil(t, empty.ProductIDs)
	require.Nil(t, empty.MeterKeys)
	require.Nil(t, empty.Origins)
	require.False(t, empty.IsScoped())

	// Deduplicates and sorts deterministically.
	canon := CanonicalizeGrantScope(GrantScope{
		ProductIDs: []uuid.UUID{prodB, prodA, prodB},
		MeterKeys:  []string{"tokens", "api_calls", "tokens"},
		Origins:    []billing.InvoiceOrigin{billing.InvoiceOriginUsage, billing.InvoiceOriginCheckout, billing.InvoiceOriginUsage},
	})
	require.Equal(t, []uuid.UUID{prodA, prodB}, canon.ProductIDs)
	require.Equal(t, []string{"api_calls", "tokens"}, canon.MeterKeys)
	require.Equal(t, []billing.InvoiceOrigin{billing.InvoiceOriginCheckout, billing.InvoiceOriginUsage}, canon.Origins)
	require.NoError(t, ValidateGrantScope(canon))

	// Invalid cases.
	require.Error(t, ValidateGrantScope(GrantScope{ProductIDs: []uuid.UUID{uuid.Nil}}))
	require.Error(t, ValidateGrantScope(GrantScope{MeterKeys: []string{""}}))
	require.Error(t, ValidateGrantScope(GrantScope{MeterKeys: []string{" tokens"}}))
	require.Error(t, ValidateGrantScope(GrantScope{MeterKeys: []string{"rated-spend"}}))
	require.Error(t, ValidateGrantScope(GrantScope{Origins: []billing.InvoiceOrigin{"invalid"}}))
	// Meter scope + non-usage origin coherence check.
	require.Error(t, ValidateGrantScope(GrantScope{
		MeterKeys: []string{"tokens"},
		Origins:   []billing.InvoiceOrigin{billing.InvoiceOriginCheckout},
	}))
	// Meter scope with nil origins is valid.
	require.NoError(t, ValidateGrantScope(GrantScope{
		MeterKeys: []string{"tokens"},
	}))
	// >100 products rejected.
	tooMany := make([]uuid.UUID, MaxScopeItems+1)
	for i := range tooMany {
		tooMany[i] = uuid.New()
	}
	require.Error(t, ValidateGrantScope(GrantScope{ProductIDs: tooMany}))
}

func TestPlanScopedDrawWaterfallOrdering(t *testing.T) {
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	expSoon := base.Add(24 * time.Hour)
	expLater := base.Add(72 * time.Hour)
	prodA := uuid.MustParse("00000000-0000-0000-0000-000000000001")

	idP1ScopedSoon := uuid.MustParse("00000000-0000-0000-0000-000000000010")
	idP1ScopedLater := uuid.MustParse("00000000-0000-0000-0000-000000000011")
	idP1ScopedNoExpOld := uuid.MustParse("00000000-0000-0000-0000-000000000012")
	idP1ScopedNoExpNew := uuid.MustParse("00000000-0000-0000-0000-000000000013")
	idP1UnrestrictedSoon := uuid.MustParse("00000000-0000-0000-0000-000000000014")
	idP2ScopedSoon := uuid.MustParse("00000000-0000-0000-0000-000000000015")

	// Intentionally pass grants scrambled to verify PlanScopedDraw enforces
	// priority ASC, is_scoped DESC, expires_at ASC NULLS LAST, created_at ASC, id ASC.
	grants := []SpendableGrant{
		{ID: idP2ScopedSoon, Priority: 2, ExpiresAt: &expSoon, CreatedAt: base, Available: 100, FundingSource: string(Purchase), Scope: GrantScope{ProductIDs: []uuid.UUID{prodA}}},
		{ID: idP1UnrestrictedSoon, Priority: 1, ExpiresAt: &expSoon, CreatedAt: base, Available: 100, FundingSource: string(Grant)},
		{ID: idP1ScopedNoExpNew, Priority: 1, ExpiresAt: nil, CreatedAt: base.Add(time.Hour), Available: 100, FundingSource: string(Grant), Scope: GrantScope{ProductIDs: []uuid.UUID{prodA}}},
		{ID: idP1ScopedLater, Priority: 1, ExpiresAt: &expLater, CreatedAt: base, Available: 100, FundingSource: string(Grant), Scope: GrantScope{ProductIDs: []uuid.UUID{prodA}}},
		{ID: idP1ScopedNoExpOld, Priority: 1, ExpiresAt: nil, CreatedAt: base, Available: 100, FundingSource: string(Grant), Scope: GrantScope{ProductIDs: []uuid.UUID{prodA}}},
		{ID: idP1ScopedSoon, Priority: 1, ExpiresAt: &expSoon, CreatedAt: base, Available: 100, FundingSource: string(Grant), Scope: GrantScope{ProductIDs: []uuid.UUID{prodA}}},
	}

	plan := PlanScopedDraw(grants, []ScopedAllocation{
		{Scope: DrawScope{Origin: billing.InvoiceOriginCheckout, ProductID: &prodA}, Amount: 550},
	}, false)

	require.Equal(t, int64(550), plan.Total)
	require.Equal(t, []int64{550}, plan.Credited)
	require.Equal(t, []DrawLeg{
		{GrantID: idP1ScopedSoon, Amount: 100},
		{GrantID: idP1ScopedLater, Amount: 100},
		{GrantID: idP1ScopedNoExpOld, Amount: 100},
		{GrantID: idP1ScopedNoExpNew, Amount: 100},
		{GrantID: idP1UnrestrictedSoon, Amount: 100},
		{GrantID: idP2ScopedSoon, Amount: 50},
	}, plan.Legs)
}

func TestPlanScopedDrawMultiLineMergedLegsAndFailClosed(t *testing.T) {
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	prodA := uuid.MustParse("00000000-0000-0000-0000-000000000001")
	prodB := uuid.MustParse("00000000-0000-0000-0000-000000000002")

	idProdAGrant := uuid.MustParse("00000000-0000-0000-0000-000000000021")
	idCheckoutOnly := uuid.MustParse("00000000-0000-0000-0000-000000000022")
	idUsageMeter := uuid.MustParse("00000000-0000-0000-0000-000000000023")
	idUnrestricted := uuid.MustParse("00000000-0000-0000-0000-000000000024")

	grants := []SpendableGrant{
		// Scoped to prodA (covers 100 across two prodA lines -> MUST merge into 1 leg!)
		{ID: idProdAGrant, Priority: 1, CreatedAt: base, Available: 100, FundingSource: string(Grant), Scope: GrantScope{ProductIDs: []uuid.UUID{prodA}}},
		// Scoped to checkout origin (covers shipping + remaining prodA/prodB, merged into 1 leg!)
		{ID: idCheckoutOnly, Priority: 1, CreatedAt: base.Add(time.Minute), Available: 80, FundingSource: string(Grant), Scope: GrantScope{Origins: []billing.InvoiceOrigin{billing.InvoiceOriginCheckout}}},
		// Meter-scoped grant MUST NOT match checkout lines (fail-closed)
		{ID: idUsageMeter, Priority: 1, CreatedAt: base, Available: 500, FundingSource: string(Grant), Scope: GrantScope{MeterKeys: []string{"tokens"}}},
		// Unrestricted fallback
		{ID: idUnrestricted, Priority: 1, CreatedAt: base, Available: 50, FundingSource: string(Grant)},
	}

	allocs := []ScopedAllocation{
		{Scope: DrawScope{Origin: billing.InvoiceOriginCheckout, ProductID: &prodA}, Amount: 60},
		{Scope: DrawScope{Origin: billing.InvoiceOriginCheckout, ProductID: &prodA}, Amount: 70},
		{Scope: DrawScope{Origin: billing.InvoiceOriginCheckout, ProductID: &prodB}, Amount: 40},
		{Scope: DrawScope{Origin: billing.InvoiceOriginCheckout}, Amount: 30}, // shipping (no product)
	}

	plan := PlanScopedDraw(grants, allocs, false)
	// Expected waterfall:
	// 1. idProdAGrant (100): takes 60 from alloc[0], 40 from alloc[1] -> 1 merged leg of 100.
	//    Remaining allocs: [0, 30, 40, 30]
	// 2. idCheckoutOnly (80): takes 30 from alloc[1], 40 from alloc[2], 10 from alloc[3] -> 1 merged leg of 80.
	//    Remaining allocs: [0, 0, 0, 20]
	// 3. idUsageMeter (500): matches nothing (empty target meter -> fail-closed).
	// 4. idUnrestricted (50): takes 20 from alloc[3] -> 1 leg of 20.
	require.Equal(t, int64(200), plan.Total)
	require.Equal(t, []int64{60, 70, 40, 30}, plan.Credited)
	require.Equal(t, []DrawLeg{
		{GrantID: idProdAGrant, Amount: 100},
		{GrantID: idCheckoutOnly, Amount: 80},
		{GrantID: idUnrestricted, Amount: 20},
	}, plan.Legs)
}

func TestPlanScopedDrawExcludeRecurringAndCap(t *testing.T) {
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	prodA := uuid.MustParse("00000000-0000-0000-0000-000000000001")

	idRecurring := uuid.MustParse("00000000-0000-0000-0000-000000000031")
	idAllowance := uuid.MustParse("00000000-0000-0000-0000-000000000032")
	idGrant := uuid.MustParse("00000000-0000-0000-0000-000000000033")

	grants := []SpendableGrant{
		{ID: idRecurring, Priority: 1, CreatedAt: base, Available: 100, FundingSource: string(Recurring), Source: "invoice"},
		{ID: idAllowance, Priority: 1, CreatedAt: base, Available: 100, FundingSource: string(Grant), Source: "allowance"},
		{ID: idGrant, Priority: 2, CreatedAt: base, Available: 100, FundingSource: string(Grant), Source: "promo"},
	}
	allocs := []ScopedAllocation{
		{Scope: DrawScope{Origin: billing.InvoiceOriginCheckout, ProductID: &prodA}, Amount: 250},
	}

	excluded := PlanScopedDraw(grants, allocs, true)
	require.Equal(t, int64(100), excluded.Total)
	require.Equal(t, []DrawLeg{{GrantID: idGrant, Amount: 100}}, excluded.Legs)

	included := PlanScopedDraw(grants, allocs, false)
	require.Equal(t, int64(250), included.Total)
	require.Equal(t, []DrawLeg{
		{GrantID: idRecurring, Amount: 100},
		{GrantID: idAllowance, Amount: 100},
		{GrantID: idGrant, Amount: 50},
	}, included.Legs)

	capped := PlanScopedDrawCapped(grants, allocs, false, 125)
	require.Equal(t, int64(125), capped.Total)
	require.Equal(t, []int64{125}, capped.Credited)
	require.Equal(t, []DrawLeg{
		{GrantID: idRecurring, Amount: 100},
		{GrantID: idAllowance, Amount: 25},
	}, capped.Legs)

	zeroCap := PlanScopedDrawCapped(grants, allocs, false, 0)
	require.Equal(t, int64(0), zeroCap.Total)
	require.Empty(t, zeroCap.Legs)
}

func TestPostingBuildAllocationsCarriesProductMeterAndRunningChargeScopes(t *testing.T) {
	oct := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	nov := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	prodA := uuid.MustParse("00000000-0000-0000-0000-000000000001")
	prodB := uuid.MustParse("00000000-0000-0000-0000-000000000002")

	r := &posting{
		lines: []postedLine{
			{periodStartsAt: oct, periodEndsAt: nov, productID: prodA, postingLine: postingLine{key: lineKey{meter: "tokens"}, Amount: -30}},
			{periodStartsAt: nov, periodEndsAt: nov.AddDate(0, 1, 0), productID: prodA, postingLine: postingLine{key: lineKey{meter: "tokens"}, Amount: 60}},
			{periodStartsAt: nov, periodEndsAt: nov.AddDate(0, 1, 0), productID: prodB, postingLine: postingLine{key: lineKey{meter: "gpu"}, Amount: 40}},
		},
		periods: []periodNet{
			{start: oct, first: 0, last: 1, amount: -30},
			{start: nov, first: 1, last: 3, amount: 100},
		},
		charges: []postedCharge{
			{amount: 25, startsAt: nov.Add(time.Hour)},
		},
	}

	fallen := map[int64]int64{oct.UnixMicro(): 20}
	allocs, targets, credits, chargeCredits := r.buildAllocations(15, fallen)

	require.Equal(t, []int64{-20, 15, 0}, credits)
	require.Equal(t, []int64{0}, chargeCredits)
	require.Equal(t, []ScopedAllocation{
		{Scope: DrawScope{Origin: billing.InvoiceOriginUsage, ProductID: &prodA, MeterKey: "tokens"}, Amount: 45},
		{Scope: DrawScope{Origin: billing.InvoiceOriginUsage, ProductID: &prodB, MeterKey: "gpu"}, Amount: 40},
		{Scope: DrawScope{Origin: billing.InvoiceOriginUsage}, Amount: 25},
	}, allocs)
	require.Equal(t, []postingAllocTarget{
		{charge: false, index: 1},
		{charge: false, index: 2},
		{charge: true, index: 0},
	}, targets)
}
