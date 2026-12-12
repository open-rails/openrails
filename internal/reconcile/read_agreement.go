package reconcile

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

// ErrAgreementConflict is a schedule whose recurring agreement cites another
// storing transaction than the one its provider's history shows: it stands.
var ErrAgreementConflict = errors.New("the schedule's recurring agreement cites another storing transaction")

// readRecurringAgreement records, from a read of its provider, the recurring
// agreement of a live provider-owned NMI schedule on the card it renews on,
// in d's transaction. NMI never retries a decline: OpenRails' own recovery
// charges cite it. Its storing transaction is the schedule's earliest
// approved sale in the read's history. A live agreement that cites nothing
// takes it; one citing another stands (ErrAgreementConflict). Without an
// approved sale nothing is recorded, and a recovery waits for a card the
// customer agrees to.
// ReadRecurringAgreement records a subscription's recurring agreement from its
// observed provider transactions.
func ReadRecurringAgreement(ctx context.Context, d *db.DB, id uuid.UUID, txns []RemoteTransaction, now time.Time) error {
	return readRecurringAgreement(ctx, d, id, txns, now)
}

func readRecurringAgreement(ctx context.Context, d *db.DB, id uuid.UUID, txns []RemoteTransaction, now time.Time) error {
	sub, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, id)
	if err != nil {
		return err
	}
	if sub.CollectionPolicy != models.CollectionPolicyNMISchedule || sub.Status == models.StatusEnded || sub.CancelAtPeriodEnd {
		return nil
	}
	anchor, anchorAt := firstApprovedSale(sub.RailSubscriptionID, txns)
	if anchor == "" {
		return nil
	}
	q := d.Gen(ctx)
	live, err := q.GetLiveRecurringMandateForShare(ctx, gen.GetLiveRecurringMandateForShareParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID})
	switch {
	case err == nil && live.InitialTransactionID == nil:
		return payments.SetMandateLineage(ctx, q, sub.MerchantID, live.ID, charge.Mandate{Kind: charge.AgreementRecurring, InitialTransactionID: anchor})
	case err == nil && *live.InitialTransactionID != anchor:
		existingID := *live.InitialTransactionID
		existingAt, foundExisting, lookupErr := approvedSaleOccurredAt(ctx, q, sub, existingID, txns)
		if lookupErr != nil {
			return lookupErr
		}
		if !foundExisting {
			return fmt.Errorf("%w: mandate %s cites %s, NMI's history %s", ErrAgreementConflict, live.ID, existingID, anchor)
		}
		// Converge monotonically to the earliest approved sale (tie-break by
		// transaction ID) so partial or reverse-ordered batches never conflict.
		if anchorAt.After(existingAt) || (anchorAt.Equal(existingAt) && anchor >= existingID) {
			return nil
		}
		method := live.PaymentMethodID
		if method == nil {
			if method, err = subscriptions.PaymentMethodOf(ctx, q, sub); err != nil || method == nil {
				return err
			}
		}
		_, err = payments.ReplaceMandate(ctx, q, payments.MandateAgreement{
			MerchantID: sub.MerchantID, CustomerID: sub.CustomerID, PaymentMethodID: *method, PSPID: sub.PspID,
			Rail: string(sub.Rail), Kind: charge.AgreementRecurring, SubscriptionID: &sub.ID,
			Lineage:    &charge.Mandate{Kind: charge.AgreementRecurring, InitialTransactionID: anchor},
			AcceptedAt: now.UTC(),
		}, now)
		return err
	case err == nil:
		return nil
	case !errors.Is(err, pgx.ErrNoRows):
		return err
	}
	method, err := subscriptions.PaymentMethodOf(ctx, q, sub)
	if err != nil || method == nil {
		return err
	}
	_, err = payments.CreateMandate(ctx, q, payments.MandateAgreement{MerchantID: sub.MerchantID, CustomerID: sub.CustomerID, PaymentMethodID: *method, PSPID: sub.PspID,
		Rail: string(sub.Rail), Kind: charge.AgreementRecurring, SubscriptionID: &sub.ID, Lineage: &charge.Mandate{Kind: charge.AgreementRecurring, InitialTransactionID: anchor}})
	return err
}

// approvedSaleOccurredAt resolves the timestamp of an approved sale transaction
// id cited by a live mandate: first from txns, else from billing.payments.
func approvedSaleOccurredAt(ctx context.Context, q *gen.Queries, sub *models.Subscription, txnID string, txns []RemoteTransaction) (time.Time, bool, error) {
	for i := range txns {
		t := &txns[i]
		if (t.Type != TransactionTypeSale && t.Type != TransactionTypeSettlement) || !t.Success {
			continue
		}
		if strings.TrimSpace(t.TransactionID) == txnID && !t.OccurredAt.IsZero() {
			return t.OccurredAt.UTC(), true, nil
		}
	}
	rail := string(sub.Rail)
	p, err := q.GetPaymentByPSPTransactionID(ctx, gen.GetPaymentByPSPTransactionIDParams{
		MerchantID: sub.MerchantID, PspID: &sub.PspID,
		Channel: string(models.ChannelRail), Rail: &rail, TransactionID: txnID,
	})
	if db.IsNotFound(err) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	if !payments.IsCharge(&p) || p.OccurredAt.IsZero() {
		return time.Time{}, false, nil
	}
	return p.OccurredAt.UTC(), true, nil
}

// firstApprovedSale is the schedule's earliest approved sale among txns, ""
// when there is none.
func firstApprovedSale(schedule string, txns []RemoteTransaction) (string, time.Time) {
	var first *RemoteTransaction
	for i := range txns {
		t := &txns[i]
		if (t.Type != TransactionTypeSale && t.Type != TransactionTypeSettlement) || !t.Success || strings.TrimSpace(t.TransactionID) == "" {
			continue
		}
		if s := strings.TrimSpace(t.SubscriptionID); s != "" && s != strings.TrimSpace(schedule) {
			continue
		}
		if first == nil || t.OccurredAt.Before(first.OccurredAt) ||
			(t.OccurredAt.Equal(first.OccurredAt) && strings.TrimSpace(t.TransactionID) < strings.TrimSpace(first.TransactionID)) {
			first = t
		}
	}
	if first == nil {
		return "", time.Time{}
	}
	return strings.TrimSpace(first.TransactionID), first.OccurredAt.UTC()
}
