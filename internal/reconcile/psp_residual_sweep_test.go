package reconcile

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/rails"
)

func TestEvaluateWrongKeyCircuitBreaker(t *testing.T) {
	t.Run("small_set_below_threshold_with_no_live_subs_allowed", func(t *testing.T) {
		tripped, reason := EvaluateWrongKeyCircuitBreaker(gen.GetPSPImportedMatchStatsRow{
			TotalImported: 9, MatchedImported: 0, TotalLiveImported: 0, UnmatchedLiveImported: 0,
		})
		require.False(t, tripped)
		require.Empty(t, reason)
	})

	t.Run("ten_or_more_imported_subs_with_zero_matches_trips", func(t *testing.T) {
		tripped, reason := EvaluateWrongKeyCircuitBreaker(gen.GetPSPImportedMatchStatsRow{
			TotalImported: 10, MatchedImported: 0, TotalLiveImported: 0, UnmatchedLiveImported: 0,
		})
		require.True(t, tripped)
		require.Contains(t, reason, "0 of 10")
	})

	t.Run("ten_or_more_imported_subs_with_positive_match_and_healthy_live_subs_passes", func(t *testing.T) {
		tripped, reason := EvaluateWrongKeyCircuitBreaker(gen.GetPSPImportedMatchStatsRow{
			TotalImported: 50, MatchedImported: 5, TotalLiveImported: 5, UnmatchedLiveImported: 0,
		})
		require.False(t, tripped)
		require.Empty(t, reason)
	})

	t.Run("any_live_imported_subs_all_unmatched_trips_even_when_canceled_sub_matched", func(t *testing.T) {
		tripped, reason := EvaluateWrongKeyCircuitBreaker(gen.GetPSPImportedMatchStatsRow{
			TotalImported: 3, MatchedImported: 1, TotalLiveImported: 2, UnmatchedLiveImported: 2,
		})
		require.True(t, tripped)
		require.Contains(t, reason, "0 of 2 live")
	})

	t.Run("half_or_more_live_imported_subs_unmatched_trips_even_when_others_matched", func(t *testing.T) {
		tripped, reason := EvaluateWrongKeyCircuitBreaker(gen.GetPSPImportedMatchStatsRow{
			TotalImported: 40, MatchedImported: 10, TotalLiveImported: 6, UnmatchedLiveImported: 3,
		})
		require.True(t, tripped)
		require.Contains(t, reason, "3 of 6 live")
	})

	t.Run("below_half_live_imported_subs_unmatched_passes", func(t *testing.T) {
		tripped, reason := EvaluateWrongKeyCircuitBreaker(gen.GetPSPImportedMatchStatsRow{
			TotalImported: 40, MatchedImported: 10, TotalLiveImported: 6, UnmatchedLiveImported: 2,
		})
		require.False(t, tripped)
		require.Empty(t, reason)
	})
}

func TestResidualSweepOutcomeClassification(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	lastID := uuid.New()

	t.Run("credentials_refused_returns_error_without_snooze", func(t *testing.T) {
		err := fmt.Errorf("residual sweep: %w", rails.ErrKeyRefused)
		res, wait, got := residualSweepOutcome(ResidualSweepResult{Batches: 1, LastID: lastID}, 0, err, now)
		require.Zero(t, res)
		require.Zero(t, wait)
		require.ErrorIs(t, got, rails.ErrKeyRefused)
		require.True(t, IsCredentialsRefused(got))
	})

	t.Run("credentials_refused_with_backoff_does_not_snooze", func(t *testing.T) {
		err := stubCredRefusedBackoffErr{until: now.Add(time.Hour)}
		res, wait, got := residualSweepOutcome(ResidualSweepResult{Batches: 1, LastID: lastID}, 0, err, now)
		require.Zero(t, res)
		require.Zero(t, wait)
		require.ErrorIs(t, got, err)
	})

	t.Run("pacing_backoff_preserves_partial_progress_and_snoozes_without_error", func(t *testing.T) {
		partial := ResidualSweepResult{Batches: 1, Probed: 16, SoftDeleted: 8, LastID: lastID, HasMore: true}
		err := stubPacingOnlyBackoffErr{until: now.Add(15 * time.Minute)}
		res, wait, got := residualSweepOutcome(partial, 0, err, now)
		require.NoError(t, got)
		require.Equal(t, partial, res)
		require.Equal(t, 15*time.Minute, wait)
	})

	t.Run("plain_error_passes_through", func(t *testing.T) {
		plain := errors.New("temporary failure")
		_, wait, got := residualSweepOutcome(ResidualSweepResult{}, 0, plain, now)
		require.Zero(t, wait)
		require.ErrorIs(t, got, plain)
	})
}

func TestPSPResidualSweepArgsInsertOpts(t *testing.T) {
	opts := (PSPResidualSweepArgs{}).InsertOpts()
	require.Equal(t, "billing", opts.Queue)
	require.True(t, opts.UniqueOpts.ByArgs)
	require.Len(t, opts.UniqueOpts.ByState, 5)
}
