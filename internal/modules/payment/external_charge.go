package payment

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/externalwrite"
)

// Merchant-issued hosted payment authority can later charge without a server
// call. Reserve it before exposing a newly issued checkout session or link.
func (s *PurchaseService) admitHostedCharge(ctx context.Context, mid uuid.UUID, kind, target string, commit func(context.Context, *db.DB) error) error {
	if s.Intents == nil || s.Intents.Admissions == nil {
		return errors.New("hosted charge breaker is unavailable")
	}
	actor, err := destructive.ActorFromContext(ctx)
	if err != nil {
		return err
	}
	return externalwrite.AdmitCharge(ctx, s.Intents.Admissions, destructive.Spend{
		MerchantID: mid, Class: destructive.Charge, Units: 1,
		Actor: actor, Kind: kind, Target: target,
	}, db.PSPIDFromContext(ctx), "charge_authority:"+kind+":"+target, commit)
}
