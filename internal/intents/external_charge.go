package intents

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/externalwrite"
)

var ErrChargeAdmission = errors.New("external charge admission failed")

type chargeAdmissionsKey struct{}

func WithChargeAdmissions(ctx context.Context, admissions *destructive.Admissions) context.Context {
	return externalwrite.WithChargeDispatch(context.WithValue(ctx, chargeAdmissionsKey{}, admissions))
}

// AdmitCharge reserves the intent's logical charge before the submission fence.
// Receipt verification never calls it.
func AdmitCharge(ctx context.Context, d *db.DB, in gen.BillingProviderIntent, now time.Time) error {
	admissions, _ := ctx.Value(chargeAdmissionsKey{}).(*destructive.Admissions)
	if admissions == nil || in.PspID == nil {
		return fmt.Errorf("%w: breaker or PSP is unavailable", ErrChargeAdmission)
	}
	if err := NewStore(d).RequireClaim(ctx, in.ID, now); err != nil {
		return fmt.Errorf("%w: %w", ErrChargeAdmission, err)
	}
	target := "provider_intent:" + in.ID.String()
	if err := externalwrite.AdmitCharge(ctx, admissions, destructive.Spend{
		MerchantID: in.MerchantID, Class: destructive.Charge, Units: 1,
		Actor: ExternalWriteActor(ctx, in), Kind: in.IntentType, Target: target,
	}, *in.PspID, target, nil); err != nil {
		return fmt.Errorf("%w: %w", ErrChargeAdmission, err)
	}
	return nil
}
