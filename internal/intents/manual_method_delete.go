package intents

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

type manualDeleteContextKey struct{}

var ErrManualPaymentMethodDeleteRequired = errors.New("card removal requires an explicit request; background execution is disabled")

func manualDeleteAllowed(ctx context.Context, id uuid.UUID) bool {
	allowed, _ := ctx.Value(manualDeleteContextKey{}).(uuid.UUID)
	return allowed == id && id != uuid.Nil
}

// ManualPaymentMethodDelete identifies request-only operations. Their ledger
// supplies locks and retry evidence, never permission for a worker to run them.
func ManualPaymentMethodDelete(in gen.BillingProviderIntent) bool {
	return manualMethodDeleteType(in.IntentType)
}

// ManualPaymentMethodDeleteTypes are the request-only operation types: no
// wake runs them.
func ManualPaymentMethodDeleteTypes() []string {
	return []string{TypeMethodDelete}
}

func manualMethodDeleteType(kind string) bool {
	return slices.Contains(ManualPaymentMethodDeleteTypes(), kind)
}

// MethodDeleteKey is the idempotency key of a card's removal: one per card,
// whatever its vault, so the card finds its removal by it.
func MethodDeleteKey(id uuid.UUID) string { return "payment_method_delete:" + id.String() }

func methodDeleteKeyMatches(key string, id uuid.UUID) bool {
	return id != uuid.Nil && key == MethodDeleteKey(id)
}

// revivable reports a removal a person's retry starts again: one set aside
// (superseded) or expired before it finished. Admitting it again revives the
// same operation (EnqueueProviderIntent).
func revivable(in gen.BillingProviderIntent) bool {
	return in.Status == StatusSuperseded || in.Status == StatusExpired
}

// removalOf reports whether in is the admitted removal of card: its key names
// the card, and the admission ended the card (removalEnds).
func removalOf(in gen.BillingProviderIntent, card gen.BillingPaymentMethod) bool {
	return methodDeleteKeyMatches(in.IdempotencyKey, card.ID) && card.Status != payments.CardStatusActive && card.Status != payments.CardStatusRequiresAction
}

// removalEnds ends a card in its removal's admitting transaction: a live one
// is removed and stops being its customer's default; one already final keeps
// its status. Erasing it from its vault is the removal's, and its mandates end
// once the vault confirms (removalErased).
func removalEnds(ctx context.Context, q *gen.Queries, merchantID, methodID uuid.UUID, now time.Time) error {
	n, err := q.RemovePaymentMethodForDeletion(ctx, gen.RemovePaymentMethodForDeletionParams{MerchantID: merchantID, ID: methodID, Now: now})
	if err != nil {
		return err
	}
	if n > 0 {
		pm, err := q.GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: merchantID, ID: methodID})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil {
			if err := hostevents.RecordPaymentMethod(ctx, q, merchantID, billing.HostEventPaymentMethodDetached, billing.PaymentMethodHostEvent{
				PaymentMethodID: billing.PaymentMethodID(pm.ID),
				CustomerID:      billing.CustomerID(pm.CustomerID),
				Rail:            billing.Rail(pm.Rail),
				Status:          pm.Status,
				CardBrand:       models.DerefStr(pm.CardBrand),
				CardLast4:       models.DerefStr(pm.CardLast4),
				CardExpMonth:    pm.CardExpMonth,
				CardExpYear:     pm.CardExpYear,
			}, now, "payment_method.detached:"+pm.ID.String()); err != nil {
				return err
			}
		}
	}
	return subscriptionlog.ReleaseInactiveDefault(ctx, q, merchantID, methodID)
}

// removalErased ends the card's mandates once its vault confirmed the erasure.
func removalErased(ctx context.Context, q *gen.Queries, merchantID, methodID uuid.UUID, now time.Time) error {
	_, err := payments.EndMandatesForPaymentMethod(ctx, q, merchantID, methodID, payments.MandateEndPaymentMethodRemoved, now)
	return err
}

// executeManual runs at most one provider mutation for this HTTP request.
// A previous ambiguous attempt is read back first; it is never blindly sent
// again. A fresh ambiguous response gets one readback before returning an error.
func (t *PaymentMethodDeleteThrough) executeManual(ctx context.Context, in gen.BillingProviderIntent) (gen.BillingProviderIntent, error) {
	store := t.Runner.Store
	if store == nil || !ManualPaymentMethodDelete(in) {
		return in, errors.New("manual payment-method deletion store unavailable")
	}
	ctx = context.WithValue(ctx, manualDeleteContextKey{}, in.ID)
	row, err := store.PrepareDispatch(ctx, in.ID, t.Runner.now())
	if err != nil {
		return row, err
	}
	if row.Status == StatusUnknownNeedsVerify {
		row, err = t.Runner.VerifyByID(ctx, row.ID)
		if err != nil || row.Status != StatusFailedRetryable {
			return row, err
		}
	}
	// No scheduled wake runs a manual deletion: this request is its retry.
	row, err = t.Runner.ExecuteNowByID(ctx, row.ID)
	if err != nil || row.Status != StatusUnknownNeedsVerify {
		return row, err
	}
	return t.Runner.VerifyByID(ctx, row.ID)
}

func deleteRecordMatches(in gen.BillingProviderIntent, pm *models.PaymentMethod) bool {
	if pm == nil || in.IntentType != TypeMethodDelete {
		return false
	}
	adapter, ok := methodDeleteCodec(in.Rail)
	if !ok {
		return false
	}
	return adapter.MatchesCard(in, pm)
}

// existingDelete finds the card's removal by its key, so a person's retry
// reuses it: a completed one needs no provider call; an uncertain one is
// verified by executeManual, not sent again.
func (t *PaymentMethodDeleteThrough) existingDelete(ctx context.Context, pm *models.PaymentMethod) (gen.BillingProviderIntent, bool, error) {
	row, err := t.Runner.Store.GetByIdempotencyKey(ctx, MethodDeleteKey(pm.ID))
	if errors.Is(err, pgx.ErrNoRows) {
		return gen.BillingProviderIntent{}, false, nil
	}
	if err != nil {
		return row, false, err
	}
	if !deleteRecordMatches(row, pm) {
		return row, false, payments.ErrPaymentMethodDeleteUnsafe
	}
	return row, true, nil
}

// AsReleased is ctx for running id, a request-only operation a cause held,
// on the wake its release queued: it runs as the request it was.
func AsReleased(ctx context.Context, id uuid.UUID) context.Context {
	return context.WithValue(ctx, manualDeleteContextKey{}, id)
}
