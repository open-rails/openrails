package externalwrite

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/stretchr/testify/require"
)

type chargeGate struct{ err error }

func (g chargeGate) AdmitExternalWrite(context.Context, destructive.Spend, string, func(context.Context, *db.DB) error) error {
	return g.err
}

func TestChargePermitBindsOperationAndAccount(t *testing.T) {
	mid, psp := uuid.New(), uuid.New()
	ctx := WithChargeDispatch(db.WithPSPID(merchant.WithID(t.Context(), billing.MerchantID(mid)), psp))
	spend := destructive.Spend{MerchantID: mid, Class: destructive.Charge}
	require.ErrorIs(t, RequireCharge(ctx, "payment"), ErrChargeNotAdmitted)
	require.NoError(t, AdmitCharge(ctx, chargeGate{}, spend, psp, "payment", nil))
	require.NoError(t, RequireCharge(ctx, "payment"))
	require.ErrorIs(t, RequireCharge(ctx, "another"), ErrChargeNotAdmitted)
	require.ErrorIs(t, RequireCharge(db.WithPSPID(ctx, uuid.New()), "payment"), ErrChargeNotAdmitted)
	require.ErrorIs(t, RequireCharge(merchant.WithID(ctx, billing.MerchantID(uuid.New())), "payment"), ErrChargeNotAdmitted)

	closed := errors.New("external writer held")
	require.ErrorIs(t, AdmitCharge(ctx, chargeGate{err: closed}, spend, psp, "payment", nil), closed)
	require.ErrorIs(t, RequireCharge(ctx, "payment"), ErrChargeNotAdmitted)
}
