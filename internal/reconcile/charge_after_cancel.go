package reconcile

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
)

// One rule for a provider's charge after a subscription ended, on every rail
// and path: a member's own cancel (or the merchant's, a chargeback, an
// upgrade) stands, so the charge is recorded on the canceled subscription,
// grants nothing, and its refund is a person's (refund_charge); a member's
// schedule is stopped. Any other end (no recorded reason, a failed payment,
// a lapse) is refuted by an approved charge on that same provider
// subscription, which restores it (lifecycle RenewalPaid, a claim's revival).

// RaiseRefundAfterCancel raises the recorded charge transactionID, collected
// on sub after it was canceled for good, as the incident whose refund a
// person approves (refund_charge); nothing is refunded automatically. A
// charge not recorded yet, or refunded, raises nothing.
func RaiseRefundAfterCancel(ctx context.Context, database *db.DB, sub *models.Subscription, transactionID string) error {
	q := database.Gen(ctx)
	rail := string(sub.Rail)
	payment, err := q.GetPaymentByPSPTransactionID(ctx, gen.GetPaymentByPSPTransactionIDParams{MerchantID: sub.MerchantID, PspID: &sub.PspID,
		Channel: string(models.ChannelRail), Rail: &rail, TransactionID: transactionID})
	if db.IsNotFound(err) {
		return nil
	} else if err != nil {
		return err
	}
	// Pending refunds already reserve what remains of the charge.
	refunded, err := payments.NewPaymentService(database).GetRefundTotalByPaymentID(ctx, payment.ID)
	if err != nil || refunded >= payment.Amount {
		return err
	}
	cancelType := ""
	if sub.CancelType != nil {
		cancelType = string(*sub.CancelType)
	}
	remote := map[string]any{"transaction_id": transactionID, "amount": strconv.FormatInt(payment.Amount, 10), "currency": payment.Currency,
		"paid_at": payment.OccurredAt.UTC().Format(time.RFC3339)}
	local := map[string]any{"subscription_id": billing.SubscriptionID(sub.ID).String(), "cancel_type": cancelType,
		recommend.EvidenceKey: recommend.RefundChargeRec(billing.PaymentID(payment.ID), 0, billing.RefundChargedAfterCancel).Map()}
	f := Finding{Provider: Provider(sub.Rail), PSPID: sub.PspID, Type: FindingChargeAfterCancel, SubjectKey: "payment:" + payment.ID.String(),
		Severity: SeverityCritical, Status: FindingStatusRequiresReview, RequiresAdmin: true, RemoteEvidence: remote, LocalEvidence: local,
		RecommendedAction: fmt.Sprintf("the provider charged subscription %s after it was canceled (%s): the cancel stands and the charge grants nothing; refund_charge refunds it in full",
			billing.SubscriptionID(sub.ID), cancelType)}
	return raiseFinding(ctx, q, sub.MerchantID, f)
}

// RaiseRefundsAfterCancel raises the refund incident of every charge
// recorded on sub after it was canceled for good, and makes sure a member's
// schedule is stopped: for a rail whose charges are recorded by its own
// bills (Stripe). Idempotent per charge.
func RaiseRefundsAfterCancel(ctx context.Context, database *db.DB, sub *models.Subscription, now time.Time) error {
	if (sub.Status != models.StatusCanceled && !sub.CancelAtPeriodEnd) || sub.CanceledAt == nil || sub.CancelType == nil ||
		!chargedAfterCancel(string(sub.Status), sub.CancelAtPeriodEnd, string(*sub.CancelType), sub.CanceledAt, sub.CanceledAt.Add(time.Microsecond)) {
		return nil
	}
	rows, err := database.Gen(ctx).ListRecordedSubscriptionCharges(ctx, gen.ListRecordedSubscriptionChargesParams{MerchantID: sub.MerchantID,
		SubscriptionIds: []uuid.UUID{sub.ID}, Since: *sub.CanceledAt})
	if err != nil {
		return err
	}
	charged := false
	for _, r := range rows {
		if r.Status != "succeeded" || !r.OccurredAt.After(*sub.CanceledAt) {
			continue
		}
		if err := RaiseRefundAfterCancel(ctx, database, sub, r.TransactionID); err != nil {
			return err
		}
		charged = true
	}
	if !charged {
		return nil
	}
	return StopMemberCanceled(ctx, database, sub, now)
}

// StopMemberCanceled makes sure the provider stops billing a schedule its
// member canceled: the stop is queued (the merchant's write posture gates
// it). When the customer's product slot is another live subscription's, the
// stop is a person's instead (cancel_provider_schedule).
func StopMemberCanceled(ctx context.Context, database *db.DB, sub *models.Subscription, now time.Time) error {
	if sub.CancelType == nil || *sub.CancelType != models.CancelTypeUser || (sub.Status != models.StatusCanceled && !sub.CancelAtPeriodEnd) {
		return nil
	}
	if _, ok := intents.ProviderCancelType(sub); !ok {
		return nil
	}
	err := database.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return intents.NewProviderCancelScheduler(database.NewWithPgxTx(tx), intents.OriginSystem, "the member canceled; the provider charged it since").
			ScheduleProviderCancel(ctx, sub, now)
	})
	if pgErr := (*pgconn.PgError)(nil); errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return raiseScheduleStop(ctx, database.Gen(ctx), sub)
	}
	return err
}

// raiseScheduleStop raises the stop of a member's canceled schedule as a
// person's, when it cannot be queued at once.
func raiseScheduleStop(ctx context.Context, q *gen.Queries, sub *models.Subscription) error {
	f := Finding{Provider: Provider(sub.Rail), PSPID: sub.PspID, Type: FindingOrphanedSchedule, SubjectKey: sub.ID.String(),
		Severity: SeverityHigh, Status: FindingStatusAdminRequired, RequiresAdmin: true,
		RemoteEvidence:    map[string]any{"rail_subscription_id": sub.RailSubscriptionID},
		LocalEvidence:     map[string]any{"subscription_id": billing.SubscriptionID(sub.ID).String()},
		RecommendedAction: "the member canceled this subscription and its provider charged it since; cancel_provider_schedule stops the schedule at the provider."}
	return raiseFinding(ctx, q, sub.MerchantID, f)
}
