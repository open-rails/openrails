package merchants

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
)

// A deleted merchant's customers cannot cancel (every route refuses it), so
// its rebills are held while it is deleted: no retry, renewal, usage
// collection or Solana pull it starts runs. Cancels, refunds and what
// customers start are not held. A restore releases only the hold the
// deletion set, so a hold an operator placed stays.
const (
	deletionHoldBy     = "merchant directory"
	deletionHoldReason = "the merchant is deleted: its customers cannot cancel, so its rebills are held"
)

// holdRebillsForDeletion holds id's rebills before its deletion; a merchant
// already held, or deleted again, writes nothing.
func (s *Service) holdRebillsForDeletion(ctx context.Context, id billing.MerchantID) error {
	held := true
	return s.database.MerchantTx(merchant.WithID(ctx, id), func(ctx context.Context, tx pgx.Tx) error {
		_, _, err := controls.Set(ctx, gen.New(tx), id.UUID(), controls.Change{RebillsHeld: &held}, deletionHoldBy, deletionHoldReason, s.now())
		return err
	})
}

// releaseDeletionHold releases id's rebills when id is live and the hold its
// deletion set is still the last change of its controls; a hold another
// change followed stays, and is logged.
func (s *Service) releaseDeletionHold(ctx context.Context, id billing.MerchantID) error {
	released, kept := false, ""
	err := s.database.MerchantTx(merchant.WithID(ctx, id), func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if err := q.LockMerchantControls(ctx, id.UUID()); err != nil {
			return err
		}
		// A delete that ran since keeps the hold.
		if row, err := q.GetPlatformMerchant(ctx, id.UUID()); err != nil || row.DeletedAt != nil {
			return err
		}
		current, err := controls.Load(ctx, q, id.UUID())
		if err != nil || !current.RebillsHeld {
			return err
		}
		if current.ChangedBy != deletionHoldBy || current.Reason != deletionHoldReason {
			kept = current.Reason
			return nil
		}
		_, _, err = controls.Set(ctx, q, id.UUID(), controls.Change{RebillsHeld: &released}, deletionHoldBy, "the merchant is restored", s.now())
		return err
	})
	if err != nil {
		return fmt.Errorf("merchant %s restored, its rebills still held: %w", id, err)
	}
	if kept != "" && s.Log != nil {
		// Another change of the controls came after the deletion's hold: an
		// operator releases the rebills when they should run again.
		s.Log.WarnContext(ctx, "merchant restored with its rebills still held; release them with the merchant controls", "merchant_id", id.String(), "last_change", kept)
	}
	return nil
}
