package payments

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestPaymentMethodSyncStatusValidation(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	id := uuid.New()

	_, err := MarkPaymentMethodUnverified(ctx, nil, uuid.Nil, id, now)
	require.Error(t, err)
	_, err = MarkPaymentMethodUnverified(ctx, nil, id, uuid.Nil, now)
	require.Error(t, err)
	_, err = MarkPaymentMethodUnverified(ctx, nil, id, id, time.Time{})
	require.Error(t, err)

	_, err = MarkPaymentMethodVerified(ctx, nil, uuid.Nil, id, now)
	require.Error(t, err)
	_, err = MarkPaymentMethodVerified(ctx, nil, id, id, time.Time{})
	require.Error(t, err)

	_, err = MarkPaymentMethodUnconfirmed(ctx, nil, uuid.Nil, id, now)
	require.Error(t, err)
	_, err = MarkPaymentMethodUnconfirmed(ctx, nil, id, id, time.Time{})
	require.Error(t, err)

	_, err = ListUnverifiedPaymentMethods(ctx, nil, uuid.Nil, id, 10)
	require.Error(t, err)
	_, err = ListUnverifiedPaymentMethods(ctx, nil, id, uuid.Nil, 10)
	require.Error(t, err)
}
