package intents

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/destructive"
)

func paymentMethodDeleteAuthority(ctx context.Context, customer uuid.UUID) (Origin, string) {
	if c, ok := billingauth.IdentityFromContext(ctx); ok {
		actor, err := uuid.Parse(strings.TrimSpace(c.Subject))
		if err == nil && actor == customer && customer != uuid.Nil {
			return OriginUser, actor.String()
		}
	}
	return OriginAdmin, ResolveActor(ctx, "")
}

// User origin is an authenticated customer decision, never a caller-selected
// label. Canonical admission checks this before stamping the durable actor.
func validatePaymentMethodDeleteAuthority(ctx context.Context, p EnqueueParams) error {
	if p.Origin != OriginUser {
		return nil
	}
	var coordinates struct {
		UserID     string    `json:"user_id"`
		CustomerID uuid.UUID `json:"customer_id"`
	}
	raw, err := json.Marshal(p.Payload)
	if err != nil {
		return err
	}
	if err = json.Unmarshal(raw, &coordinates); err != nil {
		return err
	}
	customer := coordinates.CustomerID
	if p.IntentType == TypeNMIPaymentMethodDelete {
		customer, err = uuid.Parse(coordinates.UserID)
		if err != nil {
			return err
		}
	}
	origin, actor := paymentMethodDeleteAuthority(ctx, customer)
	if origin != OriginUser || p.Actor != "" && p.Actor != actor {
		return errors.New("user payment-method deletion requires its authenticated customer")
	}
	return nil
}

// Admission establishes this attribution from verified context and locked
// ownership. Recovery needs no live caller session; operator/system work and
// malformed or unattributed rows retain the maintenance gate.
func isSelfServicePaymentMethodDelete(in gen.BillingProviderIntent) bool {
	if in.ID == uuid.Nil || in.MerchantID == uuid.Nil || in.Origin != string(OriginUser) || in.Actor == nil {
		return false
	}
	actor, err := uuid.Parse(*in.Actor)
	if err != nil || actor == uuid.Nil {
		return false
	}
	switch in.IntentType {
	case TypePlatformMethodDelete:
		p, err := DecodePlatformMethodDelete(in)
		return err == nil && p.CustomerID == actor
	case TypeHyperSwitchMethodDelete:
		p, err := DecodeHyperSwitchMethodDelete(in)
		return err == nil && p.CustomerID == actor
	case TypeNMIPaymentMethodDelete:
		p, err := decodeNMIVaultDeletePayload(in)
		if err != nil || in.Rail != "nmi" || in.PspID == nil || *in.PspID == uuid.Nil || in.CustodianID != nil || !nativeMethodDeleteKeyMatches(in.IdempotencyKey, p.PaymentMethodID) {
			return false
		}
		customer, err := uuid.Parse(p.UserID)
		return err == nil && customer == actor
	}
	return false
}

// Explicit merchant/host card removal is a scoped billing command, not an
// autonomous maintenance sweep. Only the request-only executor supplies this
// context, and the persisted admin action is still checked before the provider
// effect. It does not grant a worker permission to execute a queued deletion.
func requestedPaymentMethodDelete(ctx context.Context, in gen.BillingProviderIntent) bool {
	if isSelfServicePaymentMethodDelete(in) {
		return true
	}
	if !manualDeleteAllowed(ctx, in.ID) || in.Origin != string(OriginAdmin) || in.DestructiveActionID == nil || *in.DestructiveActionID == uuid.Nil || in.Actor == nil || strings.TrimSpace(*in.Actor) == "" {
		return false
	}
	action, ok := destructive.ActionFromContext(ctx)
	if !ok || action.ID != *in.DestructiveActionID || action.MerchantID != in.MerchantID || action.Kind != destructive.DeletePaymentMethod {
		return false
	}
	switch in.IntentType {
	case TypePlatformMethodDelete:
		p, err := DecodePlatformMethodDelete(in)
		return err == nil && action.Target == p.PaymentMethodID.String()
	case TypeHyperSwitchMethodDelete:
		p, err := DecodeHyperSwitchMethodDelete(in)
		return err == nil && action.Target == p.PaymentMethodID.String()
	case TypeNMIPaymentMethodDelete:
		p, err := decodeNMIVaultDeletePayload(in)
		return err == nil && action.Target == p.PaymentMethodID.String() && in.Rail == "nmi" && in.PspID != nil && *in.PspID != uuid.Nil && in.CustodianID == nil && nativeMethodDeleteKeyMatches(in.IdempotencyKey, p.PaymentMethodID)
	}
	return false
}

// ResolveActor picks the actor for a producing enqueue: an explicit override
// wins, otherwise the invoker the route gate admitted (a merchant route's
// staff, a customer route's customer). Empty for system/background paths.
func ResolveActor(ctx context.Context, explicit string) string {
	if explicit != "" {
		return explicit
	}
	if who, ok := admitted(ctx); ok {
		return billingauth.InvokerKey(who)
	}
	return ""
}

// admitted is who the route gate admitted on ctx.
func admitted(ctx context.Context) (billingauth.Identity, bool) {
	if staff, ok := billingauth.StaffFromContext(ctx); ok {
		return staff.Identity, true
	}
	return billingauth.IdentityFromContext(ctx)
}
