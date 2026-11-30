package reconcile

import (
	"context"
	"time"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
)

// Whose records an end reason was recovered from, in its cancel feedback.
const (
	recoveredFromProvider = "reason recovered from the provider's declines"
	recoveredFromReported = "reason recovered from the declines its legacy records report"
)

// recoverEndReason gives an end of unknown reason the one its records show
// (note says whose): the subscription, its cancellation and the MRR its end
// wrote. canceledAt dates the cancel's decision when the records do. It
// reports whether the row changed.
func recoverEndReason(ctx context.Context, q *gen.Queries, sub *models.Subscription, kind models.CancelType, canceledAt *time.Time, note string) (bool, error) {
	n, err := q.RecoverEndReason(ctx, gen.RecoverEndReasonParams{CancelType: string(kind), CanceledAt: canceledAt, Note: note, MerchantID: sub.MerchantID, ID: sub.ID})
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
// payment that ended it: from one cycle before its end to a dunning window or
// a cycle after, the schedule's last attempts were declines, more than one
// (its retries spent, or two cycles unpaid), with no approved charge after
// them. One decline is no cause: a member may cancel after it.
func failedBeforeEnd(txns []RemoteTransaction, end time.Time, cycle, window time.Duration) bool {
	from, to := end.Add(-cycle), end.Add(max(window, cycle)+claimSlack)
	var declined time.Time
	declines := 0
	for _, t := range txns {
		if !t.Success && chargeAttempt(t.Type) && !t.OccurredAt.Before(from) && !t.OccurredAt.After(to) {
			declines++
			if t.OccurredAt.After(declined) {
				declined = t.OccurredAt
			}
		}
	}
	if declines < 2 {
		return false
	}
	for _, t := range txns {
		if t.Success && chargeAttempt(t.Type) && t.OccurredAt.After(declined) {
			return false
		}
	}
	return true
}
