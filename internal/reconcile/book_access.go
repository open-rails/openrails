package reconcile

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

// Access a book supplied a provider-owned subscription is provisional: the
// first read of NMI or CCBill that dates the subscription's paid-through
// settles it (subscriptions.SettleBookAccess).

// PaidEvidence is what a read states of a subscription's paid-through: its
// latest charge, and the end its provider states outright.
type PaidEvidence struct {
	Charged *time.Time
	Stated  *time.Time
}

// latestCharge is the latest successful charge among txns, nil for none. A
// reversed one counts: its reversal's access is its own flow's.
func latestCharge(txns []RemoteTransaction) *time.Time {
	var at *time.Time
	for i := range txns {
		t := &txns[i]
		if t.Success && (t.Type == TransactionTypeSale || t.Type == TransactionTypeSettlement) && !t.OccurredAt.IsZero() && (at == nil || t.OccurredAt.After(*at)) {
			at = &t.OccurredAt
		}
	}
	return at
}

// settleReadBookAccess settles what books supplied a batch's rows that their
// NMI reads settled, dated by each read's charges, and answers the rows it
// could not settle.
func settleReadBookAccess(ctx context.Context, d *db.DB, merchantID, psp uuid.UUID, subs []*models.Subscription, reads map[uuid.UUID]*PSPRead, settled map[uuid.UUID]bool, now time.Time) ([]uuid.UUID, error) {
	var ids []uuid.UUID
	evidence := map[uuid.UUID]PaidEvidence{}
	for _, sub := range subs {
		r := reads[sub.ID]
		if !settled[sub.ID] || r == nil || r.Unheld || r.Snapshot == nil || r.TransactionsDeferred {
			continue
		}
		ids = append(ids, sub.ID)
		evidence[sub.ID] = PaidEvidence{Charged: latestCharge(r.Snapshot.Transactions)}
	}
	return SettleBookAccess(ctx, d, merchantID, psp, ids, evidence, now)
}

// SettleBookAccess settles the access books supplied ids against what their
// reads dated, each subscription in its own transaction, and answers those it
// could not settle.
func SettleBookAccess(ctx context.Context, d *db.DB, merchantID, psp uuid.UUID, ids []uuid.UUID, evidence map[uuid.UUID]PaidEvidence, now time.Time) ([]uuid.UUID, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	sources := make([]string, len(ids))
	for i, id := range ids {
		sources[i] = id.String()
	}
	held, err := d.Gen(ctx).ListBookAccessHolders(ctx, gen.ListBookAccessHoldersParams{MerchantID: merchantID, Sources: sources})
	if err != nil {
		return ids, err
	}
	var failed []uuid.UUID
	var errs error
	for _, id := range held {
		ev := evidence[id]
		err := d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			txdb := d.NewWithPgxTx(tx)
			sub, err := subscriptions.NewSubscriptionRepo(txdb).GetByIDForUpdate(ctx, id)
			if err != nil {
				return err
			}
			_, _, err = subscriptions.SettleBookAccess(ctx, txdb, sub, ev.Charged, ev.Stated, now)
			return err
		})
		if err != nil {
			failed = append(failed, id)
			errs = errors.Join(errs, fmt.Errorf("settle %s's book access: %w", billing.SubscriptionID(id), err))
		}
	}
	return failed, errs
}
