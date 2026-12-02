package payment

import (
	"context"
	"log/slog"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/paymentmethods"
)

// initialMembershipVaultedMethodKey names a method this session vaulted from
// a card token; a declined enrollment removes it.
const initialMembershipVaultedMethodKey = "initial_membership_vaulted_method"

// discardCard removes a card a purchase saved from the buyer's token, in
// OpenRails and at the processor.
func discardCard(ctx context.Context, logger *slog.Logger, cards *paymentmethods.RailPaymentMethodService, method *models.PaymentMethod) {
	if method == nil || cards == nil {
		return
	}
	if err := cards.DiscardDeclinedCard(context.WithoutCancel(ctx), method); err != nil {
		logger.WarnContext(ctx, "discard declined card", logx.Err(err), "payment_method_id", method.ID)
	}
}

// declinedCard is the card a purchase saved from the buyer's token, read in
// the transaction that records its decline: whichever executor records the
// decline discards it once that commits. nil when it is already gone.
func declinedCard(ctx context.Context, d *db.DB, merchantID, methodID uuid.UUID) (*models.PaymentMethod, error) {
	row, err := d.Gen(ctx).GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: merchantID, ID: methodID})
	if db.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	method, err := models.PaymentMethodFromGen(row)
	if err != nil || paymentmethods.Discarded(method) {
		return nil, err
	}
	return method, nil
}

// enrollmentCard is declinedCard for an enrollment whose collection attempt
// vaulted its card from a token; nil for a card the buyer already had.
func enrollmentCard(ctx context.Context, d *db.DB, merchantID uuid.UUID, p InitialMembershipPayload) (*models.PaymentMethod, error) {
	if p.CollectionAttemptID == nil {
		return nil, nil
	}
	session, err := NewCollectionAttemptRepo(d).GetByID(ctx, *p.CollectionAttemptID)
	if err != nil {
		return nil, err
	}
	if vaulted, _ := session.RailState[initialMembershipVaultedMethodKey].(string); vaulted != p.Terms.PaymentMethodID.String() {
		return nil, nil
	}
	return declinedCard(ctx, d, merchantID, p.Terms.PaymentMethodID)
}
