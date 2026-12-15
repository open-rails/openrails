package disputes

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/stretchr/testify/require"
)

func TestDisputeSyncStatusValidation(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	id := uuid.New()

	_, err := MarkDisputeUnverified(ctx, nil, uuid.Nil, id, now)
	require.Error(t, err)
	_, err = MarkDisputeUnverified(ctx, nil, id, uuid.Nil, now)
	require.Error(t, err)
	_, err = MarkDisputeUnverified(ctx, nil, id, id, time.Time{})
	require.Error(t, err)

	_, err = MarkDisputeVerified(ctx, nil, uuid.Nil, id, now)
	require.Error(t, err)
	_, err = MarkDisputeVerified(ctx, nil, id, id, time.Time{})
	require.Error(t, err)

	_, err = MarkDisputeUnconfirmed(ctx, nil, uuid.Nil, id, now)
	require.Error(t, err)
	_, err = MarkDisputeUnconfirmed(ctx, nil, id, id, time.Time{})
	require.Error(t, err)

	_, err = ListUnverifiedDisputes(ctx, nil, uuid.Nil, id, 10)
	require.Error(t, err)
	_, err = ListUnverifiedDisputes(ctx, nil, id, uuid.Nil, 10)
	require.Error(t, err)
}

func TestVerifyUnverifiedDisputesNilService(t *testing.T) {
	var svc *Service
	require.NoError(t, svc.VerifyUnverifiedDisputes(t.Context(), uuid.New(), "stripe", nil, nil, reconcile.DisputePullPolicy{}))
	require.NoError(t, (&Service{}).VerifyUnverifiedDisputes(t.Context(), uuid.New(), "stripe", nil, nil, reconcile.DisputePullPolicy{}))
}
