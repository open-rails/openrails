package converge

import (
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
)

func TestDriftWinnerSelection(t *testing.T) {
	oct := time.Date(2025, 10, 1, 0, 0, 0, 0, time.UTC)
	nov := time.Date(2025, 11, 1, 0, 0, 0, 0, time.UTC)
	jan := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	monthly := int64(30 * 24)
	yearly := int64(12 * 30 * 24)

	t.Run("paying newer higher-priced schedule beats older cheaper dead schedule", func(t *testing.T) {
		oldCheapDead := driftScheduleCandidate{ID: uuid.New(), IsCanceled: true, HasRecentCharge: false, Amount: 19_000_000, Currency: "USD", CadenceHours: monthly, StartedAt: oct}
		newExpensivePaying := driftScheduleCandidate{ID: uuid.New(), IsCanceled: false, HasRecentCharge: true, Amount: 23_000_000, Currency: "USD", CadenceHours: monthly, StartedAt: jan}
		require.True(t, driftWinnerLess(newExpensivePaying, oldCheapDead))
		require.False(t, driftWinnerLess(oldCheapDead, newExpensivePaying))
	})

	t.Run("both paying keeps older lower-priced grandfathered schedule", func(t *testing.T) {
		oldCheap := driftScheduleCandidate{ID: uuid.New(), IsCanceled: true, HasRecentCharge: true, Amount: 19_000_000, Currency: "USD", CadenceHours: monthly, StartedAt: oct}
		newExpensive := driftScheduleCandidate{ID: uuid.New(), IsCanceled: false, HasRecentCharge: true, Amount: 23_000_000, Currency: "USD", CadenceHours: monthly, StartedAt: jan}
		require.True(t, driftWinnerLess(oldCheap, newExpensive))
		require.False(t, driftWinnerLess(newExpensive, oldCheap))
	})

	t.Run("neither paying keeps older lower-priced grandfathered schedule", func(t *testing.T) {
		oldCheap := driftScheduleCandidate{ID: uuid.New(), IsCanceled: true, HasRecentCharge: false, Amount: 19_000_000, Currency: "USD", CadenceHours: monthly, StartedAt: oct}
		newExpensive := driftScheduleCandidate{ID: uuid.New(), IsCanceled: false, HasRecentCharge: false, Amount: 23_000_000, Currency: "USD", CadenceHours: monthly, StartedAt: jan}
		require.True(t, driftWinnerLess(oldCheap, newExpensive))
		require.False(t, driftWinnerLess(newExpensive, oldCheap))
	})

	t.Run("equal price breaks tie by oldest started_at", func(t *testing.T) {
		older := driftScheduleCandidate{ID: uuid.New(), IsCanceled: true, Amount: 23_000_000, Currency: "USD", CadenceHours: monthly, StartedAt: oct}
		newer := driftScheduleCandidate{ID: uuid.New(), IsCanceled: false, Amount: 23_000_000, Currency: "USD", CadenceHours: monthly, StartedAt: jan}
		require.True(t, driftWinnerLess(older, newer))
		require.False(t, driftWinnerLess(newer, older))
	})

	t.Run("normalized cadence rate compares yearly against monthly accurately", func(t *testing.T) {
		yearlyCheap := driftScheduleCandidate{ID: uuid.New(), Amount: 180_000_000, Currency: "USD", CadenceHours: yearly, StartedAt: jan} // $15/mo
		monthlyMore := driftScheduleCandidate{ID: uuid.New(), Amount: 19_000_000, Currency: "USD", CadenceHours: monthly, StartedAt: oct} // $19/mo
		require.True(t, driftWinnerLess(yearlyCheap, monthlyMore))
		require.False(t, driftWinnerLess(monthlyMore, yearlyCheap))
	})

	t.Run("triple billing orders cheapest oldest first", func(t *testing.T) {
		s1 := driftScheduleCandidate{ID: uuid.New(), IsCanceled: true, Amount: 19_000_000, Currency: "USD", CadenceHours: monthly, StartedAt: oct}
		s2 := driftScheduleCandidate{ID: uuid.New(), IsCanceled: true, Amount: 21_000_000, Currency: "USD", CadenceHours: monthly, StartedAt: nov}
		s3 := driftScheduleCandidate{ID: uuid.New(), IsCanceled: false, Amount: 23_000_000, Currency: "USD", CadenceHours: monthly, StartedAt: jan}
		list := []driftScheduleCandidate{s3, s2, s1}
		slices.SortFunc(list, func(a, b driftScheduleCandidate) int {
			switch {
			case driftWinnerLess(a, b):
				return -1
			case driftWinnerLess(b, a):
				return 1
			default:
				return 0
			}
		})
		require.Equal(t, []uuid.UUID{s1.ID, s2.ID, s3.ID}, []uuid.UUID{list[0].ID, list[1].ID, list[2].ID})
	})
}

func TestDriftComponents(t *testing.T) {
	prodA, prodB, prodC := uuid.New(), uuid.New(), uuid.New()
	tier := "membership"

	a1 := driftScheduleCandidate{ID: uuid.New(), ProductID: prodA, TierGroup: &tier, Entitlements: []string{"member"}}
	a2 := driftScheduleCandidate{ID: uuid.New(), ProductID: prodB, TierGroup: &tier, Entitlements: []string{"member"}}
	other := driftScheduleCandidate{ID: uuid.New(), ProductID: prodC, Entitlements: []string{"addon"}}

	comps := driftComponents([]driftScheduleCandidate{a1, other, a2})
	require.Len(t, comps, 2)
	var sizes []int
	for _, c := range comps {
		sizes = append(sizes, len(c))
	}
	slices.Sort(sizes)
	require.Equal(t, []int{1, 2}, sizes)
}

func TestSoloStillBillingRecommendedAction(t *testing.T) {
	require.Equal(t, recommend.ActionAdoptOrRevive,
		soloStillBillingRecommendedAction(string(models.CancelTypeUnknown), true, 2),
		"unknown-cancel working schedule with recent settled charge recommends revive")
	require.Equal(t, recommend.ActionAdoptOrRevive,
		soloStillBillingRecommendedAction("", true, 0),
		"empty cancel_type with recent settled charge recommends revive")
	require.Equal(t, recommend.ActionCancelProviderSchedule,
		soloStillBillingRecommendedAction(string(models.CancelTypeUnknown), false, 0),
		"unknown-cancel schedule with no settled charge in 180d recommends deleting dead schedule")
	require.Equal(t, recommend.ActionCancelAndRefund,
		soloStillBillingRecommendedAction(string(models.CancelTypeUser), true, 1),
		"explicit user cancel with post-cancel charge recommends cancel_and_refund")
	require.Equal(t, recommend.ActionCancelProviderSchedule,
		soloStillBillingRecommendedAction(string(models.CancelTypeUser), false, 0),
		"explicit user cancel with zero post-cancel charges recommends delete schedule (no refund)")
}

func TestDuplicateRecommendedAction(t *testing.T) {
	require.Equal(t, recommend.ActionCancelAndRefund,
		duplicateRecommendedAction(1),
		"duplicate with refundable charge in last 31d recommends cancel_and_refund")
	require.Equal(t, recommend.ActionCancelAndRefund,
		duplicateRecommendedAction(3),
		"duplicate with multiple refundable charges recommends cancel_and_refund")
	require.Equal(t, recommend.ActionCancelProviderSchedule,
		duplicateRecommendedAction(0),
		"duplicate with zero refundable charges recommends cancel_provider_schedule")
}
