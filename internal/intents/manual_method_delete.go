package intents

import (
	"context"
	"errors"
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

// ManualPaymentMethodDelete reports whether in is a request-only operation that
// background workers must not run. Card removals are ordinary durable work, so
// none are excluded.
func ManualPaymentMethodDelete(gen.BillingAction) bool { return false }

// ManualPaymentMethodDeleteTypes returns any request-only operation types
// excluded from background wakes. Empty now that method_delete is worker-run.
func ManualPaymentMethodDeleteTypes() []string { return nil }

// MethodDeleteKey is the idempotency key of a card's removal: one per card,
// whatever its vault, so the card finds its removal by it.
func MethodDeleteKey(id uuid.UUID) string { return "payment_method_delete:" + id.String() }

func methodDeleteKeyMatches(key string, id uuid.UUID) bool {
	return id != uuid.Nil && key == MethodDeleteKey(id)
}

// revivable reports a removal a retry starts again: one set aside
// (superseded) or expired before it finished. Admitting it again revives the
// same operation (EnqueueAction).
func revivable(in gen.BillingAction) bool {
	return in.Status == StatusSuperseded || in.Status == StatusExpired
}

// removalOf reports whether in is the admitted removal of card: its key names
// the card, the admission ended the card (removalEnds), and no other operation
// holds the card's erasure fence.
func removalOf(in gen.BillingAction, card gen.BillingPaymentMethod) bool {
	if !methodDeleteKeyMatches(in.IdempotencyKey, card.ID) {
		return false
	}
	if card.Status == payments.CardStatusActive || card.Status == payments.CardStatusRequiresAction {
		return false
	}
	return card.ErasedAt != nil || card.ErasureOperationID == nil || *card.ErasureOperationID == in.ID
}

// removalEnds ends a card and stamps its erasure fence in its removal's
// admitting transaction: a live card becomes removed and stops being its
// customer's default; one already final keeps its status. Erasing it from its
// vault is the removal's, and its mandates and erased_at land once the vault
// confirms (removalErased).
func removalEnds(ctx context.Context, q *gen.Queries, merchantID, methodID, operationID uuid.UUID, now time.Time) error {
	before, err := q.GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: merchantID, ID: methodID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	wasLive := err == nil && (before.Status == payments.CardStatusActive || before.Status == payments.CardStatusRequiresAction)
	n, err := q.RemovePaymentMethodForDeletion(ctx, gen.RemovePaymentMethodForDeletionParams{
		MerchantID:  merchantID,
		ID:          methodID,
		OperationID: operationID,
		Now:         now,
	})
	if err != nil {
		return err
	}
	if n > 0 && wasLive {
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

// removalErased ends the card's mandates and stamps erased_at / erased_by /
// erasure_reason once its vault confirmed the erasure, clearing the fence.
func removalErased(ctx context.Context, q *gen.Queries, merchantID, methodID uuid.UUID, by payments.ErasureOrigin, reason payments.ErasureReason, now time.Time) error {
	if _, err := payments.EndMandatesForPaymentMethod(ctx, q, merchantID, methodID, payments.MandateEndPaymentMethodRemoved, now); err != nil {
		return err
	}
	_, err := q.MarkPaymentMethodErased(ctx, gen.MarkPaymentMethodErasedParams{
		MerchantID:    merchantID,
		ID:            methodID,
		ErasedBy:      string(by),
		ErasureReason: string(reason),
		Now:           now,
	})
	return err
}

// ResolveErasureMetadata returns canonical (erased_by, erasure_reason) values
// from payload fields, falling back to the action's origin when absent.
func ResolveErasureMetadata(in gen.BillingAction, by, reason string) (payments.ErasureOrigin, payments.ErasureReason) {
	origin := payments.ErasureOrigin(by)
	if origin == "" {
		switch Origin(in.Origin) {
		case OriginUser:
			origin = payments.ErasureByCustomer
		case OriginAdmin:
			origin = payments.ErasureByStaff
		case OriginProvider:
			origin = payments.ErasureByProvider
		default:
			origin = payments.ErasureByRetention
		}
	}
	why := payments.ErasureReason(reason)
	if why == "" {
		switch origin {
		case payments.ErasureByCustomer, payments.ErasureByStaff:
			why = payments.ErasureReasonOwnerRequest
		case payments.ErasureByPurge:
			why = payments.ErasureReasonMerchantPurge
		case payments.ErasureByProvider:
			why = payments.ErasureReasonProviderDetached
		default:
			why = payments.ErasureReasonExpired
		}
	}
	return origin, why
}

// executeInline runs at most one provider mutation for an inline HTTP request.
// A previous ambiguous attempt is read back first; it is never blindly sent
// again. A fresh ambiguous response gets one readback before returning; any
// unresolved outcome is picked up and finished by the background worker.
func (t *PaymentMethodDeleteThrough) executeInline(ctx context.Context, in gen.BillingAction) (gen.BillingAction, error) {
	store := t.Runner.Store
	if store == nil || in.IntentType != TypeMethodDelete {
		return in, errors.New("payment-method deletion store unavailable")
	}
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
	row, err = t.Runner.ExecuteNowByID(ctx, row.ID)
	if err != nil || row.Status != StatusUnknownNeedsVerify {
		return row, err
	}
	return t.Runner.VerifyByID(ctx, row.ID)
}

func deleteRecordMatches(in gen.BillingAction, pm *models.PaymentMethod) bool {
	if pm == nil || in.IntentType != TypeMethodDelete {
		return false
	}
	adapter, ok := methodDeleteCodec(in.Rail)
	if !ok {
		return false
	}
	return adapter.MatchesCard(in, pm)
}

// existingDelete finds the card's removal by its key, so a retry reuses it: a
// completed one needs no provider call; an uncertain one is verified, not sent
// again.
func (t *PaymentMethodDeleteThrough) existingDelete(ctx context.Context, pm *models.PaymentMethod) (gen.BillingAction, bool, error) {
	row, err := t.Runner.Store.GetByIdempotencyKey(ctx, MethodDeleteKey(pm.ID))
	if errors.Is(err, pgx.ErrNoRows) {
		return gen.BillingAction{}, false, nil
	}
	if err != nil {
		return row, false, err
	}
	if !deleteRecordMatches(row, pm) {
		return row, false, payments.ErrPaymentMethodDeleteUnsafe
	}
	return row, true, nil
}
