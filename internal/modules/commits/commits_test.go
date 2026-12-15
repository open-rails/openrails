package commits

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/modules/ledger"
)

func TestSplitSchedulePrepaidRemainderOnFinalTranche(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	creditAmt := int64(110_000_000) // $110 credit for $100 cash
	rollCap := int64(10_000_000)
	rollDays := 30

	plans, err := SplitSchedule(ScheduleSpec{
		Kind:                 billing.CommitKindPrepaid,
		StartsAt:             start,
		EndsAt:               end,
		TotalAmount:          100_000_000, // $100 across 3 tranches -> 33_333_333, 33_333_333, 33_333_334
		CreditAmount:         &creditAmt,  // 110_000_000 across 3 -> 36_666_666, 36_666_666, 36_666_668
		RolloverCap:          &rollCap,
		RolloverDurationDays: &rollDays,
		Count:                3,
	})
	require.NoError(t, err)
	require.Len(t, plans, 3)

	require.Equal(t, int64(33_333_333), plans[0].InvoiceAmount)
	require.Equal(t, int64(33_333_333), plans[1].InvoiceAmount)
	require.Equal(t, int64(33_333_334), plans[2].InvoiceAmount)

	require.Equal(t, int64(36_666_666), *plans[0].CreditAmount)
	require.Equal(t, int64(36_666_666), *plans[1].CreditAmount)
	require.Equal(t, int64(36_666_668), *plans[2].CreditAmount)

	var sumInv, sumCred int64
	for i, p := range plans {
		sumInv += p.InvoiceAmount
		sumCred += *p.CreditAmount
		require.True(t, p.PeriodEndsAt.After(p.PeriodStartsAt))
		require.True(t, p.DueAt.Equal(p.PeriodStartsAt), "prepaid installment %d due at period start", i+1)
		require.NotNil(t, p.GrantExpiresAt)
		require.True(t, p.GrantExpiresAt.Equal(p.PeriodEndsAt))
		require.Equal(t, rollCap, *p.RolloverCap)
		require.Equal(t, rollDays, *p.RolloverDurationDays)
		if i > 0 {
			require.True(t, p.PeriodStartsAt.Equal(plans[i-1].PeriodEndsAt), "tranches must be contiguous")
		}
	}
	require.True(t, plans[0].PeriodStartsAt.Equal(start))
	require.True(t, plans[2].PeriodEndsAt.Equal(end))
	require.Equal(t, int64(100_000_000), sumInv)
	require.Equal(t, creditAmt, sumCred)
}

func TestSplitSchedulePostpaidDueAtPeriodEnd(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)

	plans, err := SplitSchedule(ScheduleSpec{
		Kind:        billing.CommitKindPostpaid,
		StartsAt:    start,
		EndsAt:      end,
		TotalAmount: 40_000_000,
		Count:       4,
	})
	require.NoError(t, err)
	require.Len(t, plans, 4)

	for i, p := range plans {
		require.Equal(t, int64(10_000_000), p.InvoiceAmount)
		require.Nil(t, p.CreditAmount)
		require.Nil(t, p.GrantExpiresAt)
		require.Nil(t, p.RolloverCap)
		require.Nil(t, p.RolloverDurationDays)
		require.True(t, p.DueAt.Equal(p.PeriodEndsAt), "postpaid installment %d due at period end", i+1)
	}
}

func TestPrepareCommitDefaultsAndValidation(t *testing.T) {
	custID := billing.CustomerID(uuid.New())
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

	prep, err := prepareCommit(currency.Registry{}, billing.CreateCommitParams{
		CustomerID:       custID,
		Kind:             billing.CommitKindPrepaid,
		Currency:         catalog.Currency("USD"),
		TotalAmount:      catalog.Decimal("1200"),
		StartsAt:         start,
		EndsAt:           end,
		InstallmentCount: 4,
	})
	require.NoError(t, err)
	require.Equal(t, billing.CommitGrantOnPaid, prep.grantOn)
	require.Equal(t, ledger.PaidPriority, *prep.grantPriority)
	require.Equal(t, "USD", *prep.creditCurrency)
	require.Equal(t, int64(1_200_000_000), *prep.creditAmount)
	require.Equal(t, billing.CollectSendInvoice, prep.collectionMethod)
	require.Len(t, prep.installments, 4)

	// Reject rollover_cap > 0 without rollover_duration_days.
	capDec := catalog.Decimal("100")
	_, err = prepareCommit(currency.Registry{}, billing.CreateCommitParams{
		CustomerID:  custID,
		Kind:        billing.CommitKindPrepaid,
		Currency:    catalog.Currency("USD"),
		TotalAmount: catalog.Decimal("1200"),
		RolloverCap: &capDec,
		StartsAt:    start,
		EndsAt:      end,
	})
	require.Error(t, err)

	// Reject postpaid commit carrying prepaid-only grant_on.
	_, err = prepareCommit(currency.Registry{}, billing.CreateCommitParams{
		CustomerID:  custID,
		Kind:        billing.CommitKindPostpaid,
		Currency:    catalog.Currency("USD"),
		TotalAmount: catalog.Decimal("1200"),
		GrantOn:     billing.CommitGrantOnInvoiced,
		StartsAt:    start,
		EndsAt:      end,
	})
	require.Error(t, err)

	// Reject explicit installments whose sum does not match total_amount.
	_, err = prepareCommit(currency.Registry{}, billing.CreateCommitParams{
		CustomerID:  custID,
		Kind:        billing.CommitKindPostpaid,
		Currency:    catalog.Currency("USD"),
		TotalAmount: catalog.Decimal("100"),
		StartsAt:    start,
		EndsAt:      end,
		Installments: []billing.CreateCommitInstallmentParams{
			{PeriodStartsAt: start, PeriodEndsAt: end, InvoiceAmount: catalog.Decimal("90")},
		},
	})
	require.Error(t, err)
}

func TestRolloverBasisConservation(t *testing.T) {
	cases := []struct {
		name      string
		paid      int64
		amount    int64
		remaining int64
		cap       int64
		wantRoll  int64
		wantBreak int64
	}{
		{name: "exact 1:1 partial rollover", paid: 100_000_000, amount: 100_000_000, remaining: 60_000_000, cap: 25_000_000, wantRoll: 25_000_000, wantBreak: 35_000_000},
		{name: "bonus credits repeating ratio partial rollover", paid: 50_000_000, amount: 55_000_000, remaining: 17_000_001, cap: 7_000_000, wantRoll: 7_000_000, wantBreak: 10_000_001},
		{name: "prime numbers partial rollover", paid: 99_999_997, amount: 100_000_007, remaining: 41_234_567, cap: 13_579_246, wantRoll: 13_579_246, wantBreak: 27_655_321},
		{name: "full rollover under cap", paid: 50_000_000, amount: 55_000_000, remaining: 10_000_000, cap: 20_000_000, wantRoll: 10_000_000, wantBreak: 0},
		{name: "zero cap full breakage", paid: 50_000_000, amount: 55_000_000, remaining: 10_000_000, cap: 0, wantRoll: 0, wantBreak: 10_000_000},
		{name: "free grant zero paid basis", paid: 0, amount: 55_000_000, remaining: 10_000_000, cap: 4_000_000, wantRoll: 4_000_000, wantBreak: 6_000_000},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			roll, broken, rollPaid, brokenWorth := ledger.RolloverSplit(tc.paid, tc.amount, tc.remaining, tc.cap)
			require.Equal(t, tc.wantRoll, roll)
			require.Equal(t, tc.wantBreak, broken)
			require.Equal(t, tc.remaining, roll+broken)
			totalWorth := ledger.Worth(tc.paid, tc.amount, tc.remaining)
			require.Equal(t, totalWorth, brokenWorth+rollPaid, "exact ASC 606 basis conservation")
			require.GreaterOrEqual(t, rollPaid, int64(0))
			require.GreaterOrEqual(t, brokenWorth, int64(0))
			if broken == 0 {
				require.Zero(t, brokenWorth)
				require.Equal(t, totalWorth, rollPaid)
			}
			if roll == 0 {
				require.Zero(t, rollPaid)
				require.Equal(t, totalWorth, brokenWorth)
			}
		})
	}
}

func TestComputeShortfall(t *testing.T) {
	require.Equal(t, int64(10_000_000), ComputeShortfall(10_000_000, 0))
	require.Equal(t, int64(3_500_000), ComputeShortfall(10_000_000, 6_500_000))
	require.Equal(t, int64(0), ComputeShortfall(10_000_000, 10_000_000))
	require.Equal(t, int64(0), ComputeShortfall(10_000_000, 15_000_000))
	require.Equal(t, int64(10_000_000), ComputeShortfall(10_000_000, -500_000))
	require.Equal(t, int64(0), ComputeShortfall(0, 0))
}
