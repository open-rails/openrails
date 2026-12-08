package disputes

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
)

// MarkDisputeUnverified flags a stored dispute as dirty so the next provider
// read re-pulls its state from the PSP.
func MarkDisputeUnverified(ctx context.Context, q *gen.Queries, merchantID, id uuid.UUID, at time.Time) (bool, error) {
	if merchantID == uuid.Nil || id == uuid.Nil || at.IsZero() {
		return false, errors.New("dispute sync status: merchant, dispute and time are required")
	}
	n, err := q.MarkDisputeUnverified(ctx, gen.MarkDisputeUnverifiedParams{
		MerchantID: merchantID,
		ID:         id,
		UpdatedAt:  at.UTC(),
	})
	return n > 0, err
}

// MarkDisputeVerified records that a provider read confirmed this dispute at
// its PSP.
func MarkDisputeVerified(ctx context.Context, q *gen.Queries, merchantID, id uuid.UUID, checkedAt time.Time) (bool, error) {
	if merchantID == uuid.Nil || id == uuid.Nil || checkedAt.IsZero() {
		return false, errors.New("dispute sync status: merchant, dispute and time are required")
	}
	n, err := q.MarkDisputeVerified(ctx, gen.MarkDisputeVerifiedParams{
		MerchantID: merchantID,
		ID:         id,
		CheckedAt:  checkedAt.UTC(),
	})
	return n > 0, err
}

// MarkDisputeUnconfirmed records that a provider read ran for this dispute but
// the provider record was missing, ambiguous, or failed to confirm.
func MarkDisputeUnconfirmed(ctx context.Context, q *gen.Queries, merchantID, id uuid.UUID, checkedAt time.Time) (bool, error) {
	if merchantID == uuid.Nil || id == uuid.Nil || checkedAt.IsZero() {
		return false, errors.New("dispute sync status: merchant, dispute and time are required")
	}
	n, err := q.MarkDisputeUnconfirmed(ctx, gen.MarkDisputeUnconfirmedParams{
		MerchantID: merchantID,
		ID:         id,
		CheckedAt:  checkedAt.UTC(),
	})
	return n > 0, err
}

// ListUnverifiedDisputes returns dirty disputes (unverified or unconfirmed)
// for a merchant's PSP, oldest first.
func ListUnverifiedDisputes(ctx context.Context, q *gen.Queries, merchantID, pspID uuid.UUID, limit int32) ([]*models.Dispute, error) {
	if merchantID == uuid.Nil || pspID == uuid.Nil {
		return nil, errors.New("dispute sync status: merchant and psp are required")
	}
	if limit <= 0 {
		limit = 100
	}
	rows, err := q.ListUnverifiedDisputes(ctx, gen.ListUnverifiedDisputesParams{
		MerchantID: merchantID,
		PspID:      pspID,
		RowLimit:   limit,
	})
	if err != nil {
		return nil, err
	}
	return models.DisputesFromGen(rows), nil
}
