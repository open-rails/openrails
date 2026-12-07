package reconcile

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/rails"
)

func TestVaultHydrationOutcomeClassification(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	t.Run("credentials_refused_returns_error_without_snooze", func(t *testing.T) {
		err := fmt.Errorf("vault hydration: %w", rails.ErrKeyRefused)
		res, wait, got := vaultHydrationOutcome(VaultHydrationResult{Pages: 1}, 0, err, now)
		require.Zero(t, res)
		require.Zero(t, wait)
		require.ErrorIs(t, got, rails.ErrKeyRefused)
		require.True(t, IsCredentialsRefused(got))
	})

	t.Run("credentials_refused_with_backoff_does_not_snooze", func(t *testing.T) {
		err := stubCredRefusedBackoffErr{until: now.Add(time.Hour)}
		res, wait, got := vaultHydrationOutcome(VaultHydrationResult{Pages: 1}, 0, err, now)
		require.Zero(t, res)
		require.Zero(t, wait)
		require.ErrorIs(t, got, err)
	})

	t.Run("pacing_backoff_preserves_partial_progress_and_snoozes_without_error", func(t *testing.T) {
		partial := VaultHydrationResult{Pages: 3, VaultsSeen: 300, NextCursor: "cur-4", HasMore: true}
		err := stubPacingOnlyBackoffErr{until: now.Add(20 * time.Minute)}
		res, wait, got := vaultHydrationOutcome(partial, 0, err, now)
		require.NoError(t, got)
		require.Equal(t, partial, res, "backoff outcome must preserve committed partial progress and next cursor")
		require.Equal(t, 20*time.Minute, wait)
	})

	t.Run("plain_error_passes_through", func(t *testing.T) {
		plain := errors.New("temporary failure")
		_, wait, got := vaultHydrationOutcome(VaultHydrationResult{}, 0, plain, now)
		require.Zero(t, wait)
		require.ErrorIs(t, got, plain)
	})

	t.Run("success_preserves_result_and_cursor", func(t *testing.T) {
		want := VaultHydrationResult{NextCursor: "c2", HasMore: true, Pages: 50, VaultsSeen: 5000, MethodsHydrated: 40, SubscriptionsLinked: 12}
		gotRes, wait, err := vaultHydrationOutcome(want, 0, nil, now)
		require.NoError(t, err)
		require.Zero(t, wait)
		require.Equal(t, want, gotRes)
	})
}

func TestPSPVaultHydrationArgsInsertOpts(t *testing.T) {
	opts := (PSPVaultHydrationArgs{}).InsertOpts()
	require.Equal(t, "billing", opts.Queue)
	require.True(t, opts.UniqueOpts.ByArgs)
	require.Len(t, opts.UniqueOpts.ByState, 5)
	_ = context.Background()
}
