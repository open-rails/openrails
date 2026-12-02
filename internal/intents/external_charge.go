package intents

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/destructive"
)

var ErrChargeAdmission = errors.New("external charge admission failed")

type chargeAdmissionsKey struct{}

func WithChargeAdmissions(ctx context.Context, admissions *destructive.Admissions) context.Context {
	return context.WithValue(ctx, chargeAdmissionsKey{}, admissions)
}

// AdmitCharge reserves the intent's logical charge before the submission fence.
// Receipt verification never calls it.
func AdmitCharge(ctx context.Context, d *db.DB, in gen.BillingProviderIntent, now time.Time) error {
	admissions, _ := ctx.Value(chargeAdmissionsKey{}).(*destructive.Admissions)
	if admissions == nil {
		return fmt.Errorf("%w: breaker is unavailable", ErrChargeAdmission)
	}
	if err := NewStore(d).RequireClaim(ctx, in.ID, now); err != nil {
		return fmt.Errorf("%w: %w", ErrChargeAdmission, err)
	}
	actor, err := externalChargeActor(ctx, d, in)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrChargeAdmission, err)
	}
	target := "provider_intent:" + in.ID.String()
	if err := admissions.AdmitExternalWrite(ctx, destructive.Spend{
		MerchantID: in.MerchantID, Class: destructive.Charge, Units: 1,
		Actor: actor, Kind: in.IntentType, Target: target,
	}, target, nil); err != nil {
		return fmt.Errorf("%w: %w", ErrChargeAdmission, err)
	}
	return nil
}

func externalChargeActor(ctx context.Context, d *db.DB, in gen.BillingProviderIntent) (destructive.Actor, error) {
	if in.DestructiveActionID != nil {
		row, err := d.Gen(ctx).GetDestructiveAction(ctx, gen.GetDestructiveActionParams{MerchantID: in.MerchantID, ID: *in.DestructiveActionID})
		if err != nil {
			return destructive.Actor{}, err
		}
		actor := destructive.Actor{Issuer: row.ActorIssuer, ID: row.ActorID}
		if row.Credential != nil {
			actor.Credential = *row.Credential
		}
		return actor, nil
	}
	if in.Actor != nil && *in.Actor != "" {
		if actor, err := destructive.ActorFromContext(ctx); err == nil && actor.ID == *in.Actor {
			return actor, nil
		}
		return destructive.Actor{Issuer: "openrails:" + in.Origin, ID: *in.Actor}, nil
	}
	return destructive.Actor{Issuer: "openrails:" + in.Origin, ID: in.IntentType}, nil
}
