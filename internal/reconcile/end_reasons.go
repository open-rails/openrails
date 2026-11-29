package reconcile

import (
	"context"
	"time"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
)

// recoverEndReason gives an end of unknown reason the one its provider's
// records show: the subscription, its cancellation and the MRR its end
// wrote. canceledAt dates the cancel's decision when the records do. It
// reports whether the row changed.
func recoverEndReason(ctx context.Context, q *gen.Queries, sub *models.Subscription, kind models.CancelType, canceledAt *time.Time) (bool, error) {
	n, err := q.RecoverEndReason(ctx, gen.RecoverEndReasonParams{CancelType: string(kind), CanceledAt: canceledAt, MerchantID: sub.MerchantID, ID: sub.ID})
	if err != nil || n == 0 {
		return false, err
	}
	if err := q.RecoverCancellationReason(ctx, gen.RecoverCancellationReasonParams{CancelType: string(kind), MerchantID: sub.MerchantID, SubscriptionID: sub.ID}); err != nil {
		return false, err
	}
	return true, q.RecoverMRRCause(ctx, gen.RecoverMRRCauseParams{Cause: mrrCancelCause(kind), MerchantID: sub.MerchantID, SubscriptionID: sub.ID})
}

// mrrCancelCause is billing.mrr_cancel_cause.
func mrrCancelCause(kind models.CancelType) string {
	switch kind {
	case models.CancelTypeUser:
		return "canceled"
	case models.CancelTypeMerchant:
		return "merchant_canceled"
	case models.CancelTypeChargeback:
		return "chargeback"
	case models.CancelTypeUpgrade:
		return "upgrade"
	case models.CancelTypeExpired, models.CancelTypeAbandoned:
		return "expired"
	}
	return "unknown"
}

// failedBeforeEnd reports whether the schedule's charges show the failed
// payment that ended it: a decline from one cycle before its end to a
// dunning window after, with no approved charge after the last one.
func failedBeforeEnd(txns []RemoteTransaction, end time.Time, cycle, window time.Duration) bool {
	from, to := end.Add(-cycle), end.Add(window)
	var declined time.Time
	for _, t := range txns {
		if !t.Success && chargeAttempt(t.Type) && !t.OccurredAt.Before(from) && !t.OccurredAt.After(to) && t.OccurredAt.After(declined) {
			declined = t.OccurredAt
		}
	}
	if declined.IsZero() {
		return false
	}
	for _, t := range txns {
		if t.Success && chargeAttempt(t.Type) && t.OccurredAt.After(declined) {
			return false
		}
	}
	return true
}
