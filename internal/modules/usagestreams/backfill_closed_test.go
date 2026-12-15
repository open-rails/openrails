package usagestreams

import (
	"bytes"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
)

func TestClassifyBackfillDiffResolution(t *testing.T) {
	require.Equal(t, billing.UsageBackfillDiffCreditNote, ClassifyBackfillDiffResolution(-1))
	require.Equal(t, billing.UsageBackfillDiffCreditNote, ClassifyBackfillDiffResolution(-5_000_000))
	require.Equal(t, billing.UsageBackfillDiffNone, ClassifyBackfillDiffResolution(0))
	require.Equal(t, billing.UsageBackfillDiffAdjustmentInvoice, ClassifyBackfillDiffResolution(1))
	require.Equal(t, billing.UsageBackfillDiffAdjustmentInvoice, ClassifyBackfillDiffResolution(12_500_000))
}

func TestValidateClosedPeriodMode(t *testing.T) {
	mode, err := validateClosedPeriodMode("")
	require.NoError(t, err)
	require.Equal(t, billing.UsageBackfillClosedPeriodRefuse, mode)

	mode, err = validateClosedPeriodMode(billing.UsageBackfillClosedPeriodRefuse)
	require.NoError(t, err)
	require.Equal(t, billing.UsageBackfillClosedPeriodRefuse, mode)

	mode, err = validateClosedPeriodMode(billing.UsageBackfillClosedPeriodPreview)
	require.NoError(t, err)
	require.Equal(t, billing.UsageBackfillClosedPeriodPreview, mode)

	_, err = validateClosedPeriodMode("overwrite")
	require.Error(t, err)
}

func TestComputeBackfillDiffDigestDeterministic(t *testing.T) {
	backfillID := uuid.MustParse("01960000-0000-7000-8000-000000000001")
	custA := uuid.MustParse("01960000-0000-7000-8000-000000000010")
	custB := uuid.MustParse("01960000-0000-7000-8000-000000000020")
	invA := uuid.MustParse("01960000-0000-7000-8000-000000000100")
	invB := uuid.MustParse("01960000-0000-7000-8000-000000000200")
	priceA := uuid.MustParse("01960000-0000-7000-8000-000000000300")
	overrideB := uuid.MustParse("01960000-0000-7000-8000-000000000400")

	janStart := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	febStart := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	plusTwo := time.FixedZone("UTC+2", 2*3600)

	diffA := BackfillDiffCanonical{
		CustomerID:      custA,
		Currency:        "USD",
		PeriodStartsAt:  janStart,
		PeriodEndsAt:    febStart,
		TargetInvoiceID: invA,
		BilledAmount:    10_000_000,
		ExpectedAmount:  8_000_000,
		DiffAmount:      -2_000_000,
		Resolution:      string(billing.UsageBackfillDiffCreditNote),
		Lines: []BackfillDiffLineStored{
			{MeterKey: "tokens", Cell: "tier=pro", PriceID: &priceA, BilledQuantity: 10_000_000, ExpectedQuantity: 8_000_000, BilledAmount: 10_000_000, ExpectedAmount: 8_000_000, DiffAmount: -2_000_000},
			{MeterKey: "api_calls", Cell: "", CustomerPriceOverrideID: &overrideB, BilledQuantity: 1_000_000, ExpectedQuantity: 1_000_000, BilledAmount: 0, ExpectedAmount: 0, DiffAmount: 0},
		},
	}
	diffB := BackfillDiffCanonical{
		CustomerID:      custB,
		Currency:        "USD",
		PeriodStartsAt:  janStart.In(plusTwo),
		PeriodEndsAt:    febStart.In(plusTwo),
		TargetInvoiceID: invB,
		BilledAmount:    5_000_000,
		ExpectedAmount:  7_500_000,
		DiffAmount:      2_500_000,
		Resolution:      string(billing.UsageBackfillDiffAdjustmentInvoice),
		Lines: []BackfillDiffLineStored{
			{MeterKey: "tokens", PriceID: &priceA, BilledQuantity: 5_000_000, ExpectedQuantity: 7_500_000, BilledAmount: 5_000_000, ExpectedAmount: 7_500_000, DiffAmount: 2_500_000},
		},
	}

	d1 := ComputeBackfillDiffDigest(backfillID, []BackfillDiffCanonical{diffA, diffB})
	require.Len(t, d1, 32)

	// Reversing diff order and line order must produce the exact same digest.
	diffAShuffled := diffA
	diffAShuffled.Lines = []BackfillDiffLineStored{diffA.Lines[1], diffA.Lines[0]}
	d2 := ComputeBackfillDiffDigest(backfillID, []BackfillDiffCanonical{diffB, diffAShuffled})
	require.True(t, bytes.Equal(d1, d2), "digest must be deterministic across diff and line permutations")

	// Changing any amount must change the digest.
	diffBMutated := diffB
	diffBMutated.DiffAmount = 2_500_001
	d3 := ComputeBackfillDiffDigest(backfillID, []BackfillDiffCanonical{diffA, diffBMutated})
	require.False(t, bytes.Equal(d1, d3), "digest must change when any diff amount changes")

	// Different backfill ID must produce a distinct digest.
	otherID := uuid.MustParse("01960000-0000-7000-8000-000000000002")
	d4 := ComputeBackfillDiffDigest(otherID, []BackfillDiffCanonical{diffA, diffB})
	require.False(t, bytes.Equal(d1, d4), "digest must bind to the backfill ID")
}
