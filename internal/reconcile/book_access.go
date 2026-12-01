package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/findings"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// Access a book supplied a provider-owned subscription is provisional: the
// first read of NMI or CCBill that dates the subscription's paid-through
// settles it (subscriptions.SettleBookAccess), and each read batch records
// the windows it shortened as one informational finding.

// FindingBookAccessShortened is one read batch's imported access windows
// that ran past the paid-through the read dated, each a record of it.
const FindingBookAccessShortened = "import.access.shortened"

// paidEvidence is what a read states of a subscription's paid-through: its
// latest charge, and the end its provider states outright.
type paidEvidence struct{ charged, stated *time.Time }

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
	evidence := map[uuid.UUID]paidEvidence{}
	for _, sub := range subs {
		r := reads[sub.ID]
		if !settled[sub.ID] || r == nil || r.Unheld || r.Snapshot == nil {
			continue
		}
		ids = append(ids, sub.ID)
		evidence[sub.ID] = paidEvidence{charged: latestCharge(r.Snapshot.Transactions)}
	}
	return settleBookAccess(ctx, d, merchantID, psp, ids, evidence, now)
}

// settleBookAccess settles the access books supplied ids against what their
// reads dated, each subscription in its own transaction with its records on
// the batch's finding, and answers those it could not settle.
func settleBookAccess(ctx context.Context, d *db.DB, merchantID, psp uuid.UUID, ids []uuid.UUID, evidence map[uuid.UUID]paidEvidence, now time.Time) ([]uuid.UUID, error) {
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
	batch := "read:" + uuidutil.NewV7().String()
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
			shortened, through, err := subscriptions.SettleBookAccess(ctx, txdb, sub, ev.charged, ev.stated, now)
			if err != nil {
				return err
			}
			for _, w := range shortened {
				if err := raiseBookAccessShortened(ctx, txdb.Gen(ctx), psp, batch, sub, w, *through); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			failed = append(failed, id)
			errs = errors.Join(errs, fmt.Errorf("settle %s's book access: %w", billing.SubscriptionID(id), err))
		}
	}
	return failed, errs
}

// raiseBookAccessShortened records a window a read shortened on its batch's
// finding: a log, closed as it is raised, that never alerts.
func raiseBookAccessShortened(ctx context.Context, q *gen.Queries, psp uuid.UUID, batch string, sub *models.Subscription, w entitlements.ShortenedAccess, paidThrough time.Time) error {
	evidence, err := json.Marshal(map[string]any{"subscription_id": billing.SubscriptionID(sub.ID).String(), "customer_id": billing.CustomerID(sub.CustomerID).String(),
		"access_id": billing.ProductAccessID(w.ID).String(), "book_ends_at": w.BookEnd, "ends_at": w.EndsAt, "paid_through": paidThrough})
	if err != nil {
		return err
	}
	action := "A read of the provider dated these imported subscriptions' paid-through: the access their book supplied past it ends there, a live one's renewal grace on top, and each window keeps the book's end. Nothing to do."
	_, err = findings.Raise(ctx, q, findings.Observation{MerchantID: sub.MerchantID, FindingType: FindingBookAccessShortened, PspID: &psp, CauseKey: batch,
		SubjectKey: "access:" + w.ID.String(), Status: findings.StatusAutoFixed, RecommendedAction: &action, Evidence: evidence})
	return err
}
