// Package externalwrite carries durable admission to outbound payment calls.
package externalwrite

import (
	"context"
	"errors"
	"sync"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/merchant"
)

var ErrChargeNotAdmitted = errors.New("external charge has no matching dispatch admission")

type chargeKey struct{}

type chargePermit struct {
	sync.Mutex
	merchant  uuid.UUID
	psp       uuid.UUID
	operation string
	allowed   bool
}

type chargeAdmissions interface {
	AdmitExternalWrite(context.Context, destructive.Spend, string, func(context.Context, *db.DB) error) error
}

// WithChargeDispatch scopes any later admission to one execution or request.
func WithChargeDispatch(ctx context.Context) context.Context {
	return context.WithValue(ctx, chargeKey{}, &chargePermit{})
}

// AdmitCharge grants a dispatch permit only after the shared breaker records
// the logical operation. A failed recheck revokes the permit for this context.
func AdmitCharge(ctx context.Context, a chargeAdmissions, spend destructive.Spend, pspID uuid.UUID, operation string, commit func(context.Context, *db.DB) error) error {
	permit, _ := ctx.Value(chargeKey{}).(*chargePermit)
	mid, err := merchant.Require(ctx)
	if err != nil || permit == nil || a == nil || mid.UUID() != spend.MerchantID || pspID == uuid.Nil || db.PSPIDFromContext(ctx) != pspID || operation == "" || spend.Class != destructive.Charge {
		return ErrChargeNotAdmitted
	}
	permit.Lock()
	defer permit.Unlock()
	permit.allowed = false
	if permit.operation != "" && (permit.operation != operation || permit.merchant != spend.MerchantID || permit.psp != pspID) {
		return ErrChargeNotAdmitted
	}
	if err := a.AdmitExternalWrite(ctx, spend, operation, commit); err != nil {
		return err
	}
	permit.merchant, permit.psp, permit.operation, permit.allowed = spend.MerchantID, pspID, operation, true
	return nil
}

// RequireCharge checks the request's bound merchant and PSP at the provider
// boundary. A transport with an independently known operation can pass it too.
func RequireCharge(ctx context.Context, operation string) error {
	return requireCharge(ctx, uuid.Nil, uuid.Nil, operation)
}

// RequireChargeAt also checks the concrete account selected by a gateway client.
func RequireChargeAt(ctx context.Context, mid, pspID uuid.UUID, operation string) error {
	if mid == uuid.Nil || pspID == uuid.Nil {
		return ErrChargeNotAdmitted
	}
	return requireCharge(ctx, mid, pspID, operation)
}

func requireCharge(ctx context.Context, expectedMerchant, expectedPSP uuid.UUID, operation string) error {
	permit, _ := ctx.Value(chargeKey{}).(*chargePermit)
	mid, err := merchant.Require(ctx)
	if err != nil || permit == nil {
		return ErrChargeNotAdmitted
	}
	psp := db.PSPIDFromContext(ctx)
	if (expectedMerchant != uuid.Nil && expectedMerchant != mid.UUID()) || (expectedPSP != uuid.Nil && expectedPSP != psp) {
		return ErrChargeNotAdmitted
	}
	permit.Lock()
	defer permit.Unlock()
	if !permit.allowed || permit.merchant != mid.UUID() || permit.psp != psp || (operation != "" && permit.operation != operation) {
		return ErrChargeNotAdmitted
	}
	return nil
}
