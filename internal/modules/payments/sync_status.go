package payments

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
)

// MarkPaymentMethodUnverified flags a stored payment method as dirty so the
// next provider read re-pulls its vault state from the PSP.
func MarkPaymentMethodUnverified(ctx context.Context, q *gen.Queries, merchantID, id uuid.UUID, at time.Time) (bool, error) {
	if merchantID == uuid.Nil || id == uuid.Nil || at.IsZero() {
		return false, errors.New("payment method sync status: merchant, method and time are required")
	}
	n, err := q.MarkPaymentMethodUnverified(ctx, gen.MarkPaymentMethodUnverifiedParams{
		MerchantID: merchantID,
		ID:         id,
		UpdatedAt:  at.UTC(),
	})
	return n > 0, err
}

// MarkPaymentMethodVerified records that a provider read confirmed this
// payment method at its PSP.
func MarkPaymentMethodVerified(ctx context.Context, q *gen.Queries, merchantID, id uuid.UUID, checkedAt time.Time) (bool, error) {
	if merchantID == uuid.Nil || id == uuid.Nil || checkedAt.IsZero() {
		return false, errors.New("payment method sync status: merchant, method and time are required")
	}
	n, err := q.MarkPaymentMethodVerified(ctx, gen.MarkPaymentMethodVerifiedParams{
		MerchantID: merchantID,
		ID:         id,
		CheckedAt:  checkedAt.UTC(),
	})
	return n > 0, err
}

// MarkPaymentMethodUnconfirmed records that a provider read ran for this
// payment method but the vault was missing, ambiguous, or failed to confirm.
func MarkPaymentMethodUnconfirmed(ctx context.Context, q *gen.Queries, merchantID, id uuid.UUID, checkedAt time.Time) (bool, error) {
	if merchantID == uuid.Nil || id == uuid.Nil || checkedAt.IsZero() {
		return false, errors.New("payment method sync status: merchant, method and time are required")
	}
	n, err := q.MarkPaymentMethodUnconfirmed(ctx, gen.MarkPaymentMethodUnconfirmedParams{
		MerchantID: merchantID,
		ID:         id,
		CheckedAt:  checkedAt.UTC(),
	})
	return n > 0, err
}

// ListUnverifiedPaymentMethods returns dirty payment methods (unverified or
// unconfirmed) for a merchant's PSP, oldest-updated first.
func ListUnverifiedPaymentMethods(ctx context.Context, q *gen.Queries, merchantID, pspID uuid.UUID, limit int32) ([]*models.PaymentMethod, error) {
	if merchantID == uuid.Nil || pspID == uuid.Nil {
		return nil, errors.New("payment method sync status: merchant and psp are required")
	}
	if limit <= 0 {
		limit = 100
	}
	rows, err := q.ListUnverifiedPaymentMethods(ctx, gen.ListUnverifiedPaymentMethodsParams{
		MerchantID: merchantID,
		PspID:      pspID,
		RowLimit:   limit,
	})
	if err != nil {
		return nil, err
	}
	return models.PaymentMethodsFromGen(rows)
}
