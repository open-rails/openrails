package discounts

import (
	"testing"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/stretchr/testify/require"
)

func TestAllocatePercentLargestRemainder(t *testing.T) {
	// Three equal $10.00 lines ($30.00 subtotal) with 33.33% off (3333 bps).
	// Total discount in cents: floor(3000 * 3333 / 10000) = 999 cents = $9.99.
	// Split evenly across 3 lines: $3.33 each.
	bps := 3333
	lines := []LineTarget{
		{ProductID: uuid.New(), PriceID: uuid.New(), Amount: 10_000_000},
		{ProductID: uuid.New(), PriceID: uuid.New(), Amount: 10_000_000},
		{ProductID: uuid.New(), PriceID: uuid.New(), Amount: 10_000_000},
	}
	alloc, err := Allocate("USD", lines, Terms{Kind: billing.DiscountKindPercent, PercentBps: &bps})
	require.NoError(t, err)
	require.Equal(t, int64(30_000_000), alloc.Subtotal)
	require.Equal(t, int64(9_990_000), alloc.DiscountAmount)
	require.Equal(t, int64(20_010_000), alloc.Total)
	require.Equal(t, []int64{3_330_000, 3_330_000, 3_330_000}, alloc.LineDiscounts)
	_, err = moneyutil.NativeToRailMinorExact("USD", alloc.Total)
	require.NoError(t, err)
}

func TestAllocateFixedLargestRemainder(t *testing.T) {
	// Three equal $10.00 lines with $10.00 fixed discount.
	// 1000 cents / 3 = 333 remainder 1 -> first line gets 334 cents ($3.34), others get $3.33.
	amt := int64(10_000_000)
	cur := "USD"
	lines := []LineTarget{
		{ProductID: uuid.New(), PriceID: uuid.New(), Amount: 10_000_000},
		{ProductID: uuid.New(), PriceID: uuid.New(), Amount: 10_000_000},
		{ProductID: uuid.New(), PriceID: uuid.New(), Amount: 10_000_000},
	}
	alloc, err := Allocate("USD", lines, Terms{Kind: billing.DiscountKindFixed, Amount: &amt, Currency: &cur})
	require.NoError(t, err)
	require.Equal(t, int64(30_000_000), alloc.Subtotal)
	require.Equal(t, int64(10_000_000), alloc.DiscountAmount)
	require.Equal(t, int64(20_000_000), alloc.Total)
	require.Equal(t, []int64{3_340_000, 3_330_000, 3_330_000}, alloc.LineDiscounts)
	var sum int64
	for _, d := range alloc.LineDiscounts {
		sum += d
	}
	require.Equal(t, alloc.DiscountAmount, sum)
}

func TestAllocateFixedExceedsSubtotalCapsAtEligible(t *testing.T) {
	amt := int64(50_000_000) // $50 off
	cur := "USD"
	lines := []LineTarget{
		{ProductID: uuid.New(), PriceID: uuid.New(), Amount: 15_000_000},
		{ProductID: uuid.New(), PriceID: uuid.New(), Amount: 10_000_000},
	}
	alloc, err := Allocate("USD", lines, Terms{Kind: billing.DiscountKindFixed, Amount: &amt, Currency: &cur})
	require.NoError(t, err)
	require.Equal(t, int64(25_000_000), alloc.Subtotal)
	require.Equal(t, int64(25_000_000), alloc.DiscountAmount)
	require.Equal(t, int64(0), alloc.Total)
	require.Equal(t, []int64{15_000_000, 10_000_000}, alloc.LineDiscounts)
}

func TestAllocate100PercentZeroTotal(t *testing.T) {
	bps := 10000
	lines := []LineTarget{
		{ProductID: uuid.New(), PriceID: uuid.New(), Amount: 19_990_000},
	}
	alloc, err := Allocate("USD", lines, Terms{Kind: billing.DiscountKindPercent, PercentBps: &bps})
	require.NoError(t, err)
	require.Equal(t, int64(19_990_000), alloc.Subtotal)
	require.Equal(t, int64(19_990_000), alloc.DiscountAmount)
	require.Equal(t, int64(0), alloc.Total)
	require.Equal(t, []int64{19_990_000}, alloc.LineDiscounts)
}

func TestAllocateScopedProductsAndPrices(t *testing.T) {
	p1, p2 := uuid.New(), uuid.New()
	pr1, pr2 := uuid.New(), uuid.New()
	bps := 2500 // 25%
	lines := []LineTarget{
		{ProductID: p1, PriceID: pr1, Amount: 20_000_000},
		{ProductID: p2, PriceID: pr2, Amount: 40_000_000},
	}
	alloc, err := Allocate("USD", lines, Terms{
		Kind:                billing.DiscountKindPercent,
		PercentBps:          &bps,
		AppliesToProductIDs: []uuid.UUID{p1},
	})
	require.NoError(t, err)
	require.Equal(t, int64(60_000_000), alloc.Subtotal)
	require.Equal(t, int64(20_000_000), alloc.EligibleSubtotal)
	require.Equal(t, int64(5_000_000), alloc.DiscountAmount)
	require.Equal(t, int64(55_000_000), alloc.Total)
	require.Equal(t, []int64{5_000_000, 0}, alloc.LineDiscounts)

	// No eligible lines -> discount_not_applicable.
	_, err = Allocate("USD", lines, Terms{
		Kind:              billing.DiscountKindPercent,
		PercentBps:        &bps,
		AppliesToPriceIDs: []uuid.UUID{uuid.New()},
	})
	require.Error(t, err)
	code, ok := billing.ErrorCodeFrom(err)
	require.True(t, ok)
	require.Equal(t, billing.CodeDiscountNotApplicable, code)
}

func TestAllocateCurrencyMismatchRefused(t *testing.T) {
	amt := int64(5_000_000)
	cur := "EUR"
	lines := []LineTarget{{ProductID: uuid.New(), PriceID: uuid.New(), Amount: 20_000_000}}
	_, err := Allocate("USD", lines, Terms{Kind: billing.DiscountKindFixed, Amount: &amt, Currency: &cur})
	require.Error(t, err)
	code, ok := billing.ErrorCodeFrom(err)
	require.True(t, ok)
	require.Equal(t, billing.CodeDiscountNotApplicable, code)
}

func TestAllocateLargeAmountNoOverflow(t *testing.T) {
	bps := 1500 // 15%
	lines := []LineTarget{
		{ProductID: uuid.New(), PriceID: uuid.New(), Amount: 1_000_000_000_000_000}, // $1B in micros
		{ProductID: uuid.New(), PriceID: uuid.New(), Amount: 2_000_000_000_000_000}, // $2B in micros
	}
	alloc, err := Allocate("USD", lines, Terms{Kind: billing.DiscountKindPercent, PercentBps: &bps})
	require.NoError(t, err)
	require.Equal(t, int64(3_000_000_000_000_000), alloc.Subtotal)
	require.Equal(t, int64(450_000_000_000_000), alloc.DiscountAmount)
	require.Equal(t, int64(150_000_000_000_000), alloc.LineDiscounts[0])
	require.Equal(t, int64(300_000_000_000_000), alloc.LineDiscounts[1])
}

func TestComputeRenewalDiscount(t *testing.T) {
	bps := int32(2000)
	amt, ok, err := ComputeRenewalDiscount(10_000_000, "USD", gen.BillingSubscriptionDiscount{
		Kind:       "percent",
		PercentBps: &bps,
	})
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, int64(2_000_000), amt)

	// Currency mismatch skips fixed discount without error.
	fixed := int64(3_000_000)
	eur := "EUR"
	amt, ok, err = ComputeRenewalDiscount(10_000_000, "USD", gen.BillingSubscriptionDiscount{
		Kind:     "fixed",
		Amount:   &fixed,
		Currency: &eur,
	})
	require.NoError(t, err)
	require.False(t, ok)
	require.Equal(t, int64(0), amt)
}

func TestAllocateFreeShipping(t *testing.T) {
	p1, p2 := uuid.New(), uuid.New()
	pr1, pr2 := uuid.New(), uuid.New()
	lines := []LineTarget{
		{ProductID: p1, PriceID: pr1, Amount: 25_000_000},
		{ProductID: p2, PriceID: pr2, Amount: 15_000_000},
	}

	alloc, err := Allocate("USD", lines, Terms{Kind: billing.DiscountKindFreeShipping})
	require.NoError(t, err)
	require.Equal(t, int64(40_000_000), alloc.Subtotal)
	require.Equal(t, int64(40_000_000), alloc.EligibleSubtotal)
	require.Equal(t, 2, alloc.EligibleCount)
	require.Equal(t, int64(0), alloc.DiscountAmount)
	require.Equal(t, int64(40_000_000), alloc.Total)
	require.Equal(t, []int64{0, 0}, alloc.LineDiscounts)
	require.Equal(t, []bool{true, true}, alloc.Eligible)

	// Scoped free_shipping refuses purchases with no matching product.
	_, err = Allocate("USD", lines, Terms{
		Kind:                billing.DiscountKindFreeShipping,
		AppliesToProductIDs: []uuid.UUID{uuid.New()},
	})
	require.Error(t, err)
	code, ok := billing.ErrorCodeFrom(err)
	require.True(t, ok)
	require.Equal(t, billing.CodeDiscountNotApplicable, code)
}
