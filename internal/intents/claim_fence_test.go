package intents

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
)

func TestClaimForAndClaimTokenForRow(t *testing.T) {
	id := uuid.New()
	otherID := uuid.New()

	t.Run("missing claim on context returns ErrClaimLost", func(t *testing.T) {
		_, _, err := claimFor(t.Context(), id)
		require.ErrorIs(t, err, ErrClaimLost)
	})

	t.Run("active in_flight and unknown_needs_verify claims succeed", func(t *testing.T) {
		for _, status := range []string{StatusInFlight, StatusUnknownNeedsVerify} {
			row := gen.BillingAction{ID: id, Status: status, ClaimToken: 3}
			ctx, _ := withClaim(t.Context(), row)

			gotStatus, gotToken, err := claimFor(ctx, id)
			require.NoError(t, err)
			require.Equal(t, status, gotStatus)
			require.Equal(t, int32(3), gotToken)

			rowToken, err := ClaimTokenForRow(ctx, row)
			require.NoError(t, err)
			require.Equal(t, int32(3), rowToken)
		}
	})

	t.Run("mismatched operation id returns ErrClaimLost", func(t *testing.T) {
		row := gen.BillingAction{ID: id, Status: StatusInFlight, ClaimToken: 2}
		ctx, _ := withClaim(t.Context(), row)

		_, _, err := claimFor(ctx, otherID)
		require.ErrorIs(t, err, ErrClaimLost)

		_, err = ClaimTokenForRow(ctx, gen.BillingAction{ID: otherID, Status: StatusInFlight, ClaimToken: 2})
		require.ErrorIs(t, err, ErrClaimLost)
	})

	t.Run("heartbeat-lost claim returns ErrClaimLost", func(t *testing.T) {
		row := gen.BillingAction{ID: id, Status: StatusInFlight, ClaimToken: 4}
		ctx, held := withClaim(t.Context(), row)
		held.lose()

		_, _, err := claimFor(ctx, id)
		require.ErrorIs(t, err, ErrClaimLost)

		_, err = ClaimTokenForRow(ctx, row)
		require.ErrorIs(t, err, ErrClaimLost)
	})

	t.Run("reloaded row with successor claim_token cannot spoof active context claim", func(t *testing.T) {
		original := gen.BillingAction{ID: id, Status: StatusInFlight, ClaimToken: 1}
		ctx, _ := withClaim(t.Context(), original)

		reloaded := gen.BillingAction{ID: id, Status: StatusInFlight, ClaimToken: 2}
		_, err := ClaimTokenForRow(ctx, reloaded)
		require.ErrorIs(t, err, ErrClaimLost)
	})

	t.Run("non-claimed statuses and non-positive tokens return ErrClaimLost", func(t *testing.T) {
		for _, status := range []string{StatusPending, StatusFailedRetryable, StatusSucceeded, StatusFailedTerminal, StatusSuperseded, StatusDiscarded, StatusExpired} {
			row := gen.BillingAction{ID: id, Status: status, ClaimToken: 2}
			ctx, _ := withClaim(t.Context(), row)
			_, _, err := claimFor(ctx, id)
			require.ErrorIs(t, err, ErrClaimLost, "status=%s", status)
			_, err = ClaimTokenForRow(t.Context(), row)
			require.ErrorIs(t, err, ErrClaimLost, "status=%s", status)
		}
		zeroToken := gen.BillingAction{ID: id, Status: StatusInFlight, ClaimToken: 0}
		ctx, _ := withClaim(t.Context(), zeroToken)
		_, _, err := claimFor(ctx, id)
		require.ErrorIs(t, err, ErrClaimLost)
		_, err = ClaimTokenForRow(t.Context(), zeroToken)
		require.ErrorIs(t, err, ErrClaimLost)
	})

	t.Run("direct claimed row without runner context resolves its own token", func(t *testing.T) {
		row := gen.BillingAction{ID: id, Status: StatusInFlight, ClaimToken: 5}
		token, err := ClaimTokenForRow(t.Context(), row)
		require.NoError(t, err)
		require.Equal(t, int32(5), token)
	})
}

func TestRecordProgressPreDBGuards(t *testing.T) {
	store := NewStore(nil)
	mid := uuid.New()
	id := uuid.New()
	baseCtx := merchant.WithID(t.Context(), billing.MerchantID(mid))
	claimedRow := gen.BillingAction{ID: id, MerchantID: mid, Status: StatusInFlight, ClaimToken: 1}
	claimedCtx, held := withClaim(baseCtx, claimedRow)

	// Without a claim, both RecordProgress and RecordProgressIfAbsent fail closed with ErrClaimLost.
	err := store.RecordProgress(baseCtx, id, map[string]any{"note": "x"})
	require.ErrorIs(t, err, ErrClaimLost)

	written, err := store.RecordProgressIfAbsent(baseCtx, id, "sale_submitted", true)
	require.False(t, written)
	require.ErrorIs(t, err, ErrClaimLost)

	// Write-once submission fences are rejected on RecordProgress even under an active claim.
	require.ErrorContains(t, store.RecordProgress(claimedCtx, id, map[string]any{"initial_submitted": true}), "write-once")
	require.ErrorContains(t, store.RecordProgress(claimedCtx, id, map[string]any{"sale_submitted": true}), "write-once")

	// Non-boolean-true values for sale_submitted / initial_submitted are rejected.
	written, err = store.RecordProgressIfAbsent(claimedCtx, id, "sale_submitted", "yes")
	require.False(t, written)
	require.ErrorContains(t, err, "sale submission fence must be true")

	written, err = store.RecordProgressIfAbsent(claimedCtx, id, "initial_submitted", false)
	require.False(t, written)
	require.ErrorContains(t, err, "initial submission fence must be true")

	// Once heartbeat marks claim lost, both fail closed with ErrClaimLost before hitting DB.
	held.lose()
	require.ErrorIs(t, store.RecordProgress(claimedCtx, id, map[string]any{"note": "x"}), ErrClaimLost)
	written, err = store.RecordProgressIfAbsent(claimedCtx, id, "sale_submitted", true)
	require.False(t, written)
	require.ErrorIs(t, err, ErrClaimLost)
}
