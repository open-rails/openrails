package reconcile

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
	"github.com/open-rails/openrails/internal/subscriptionlog"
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
// charge not recorded yet, already refunded, or older than the 180-day
// refundability window relative to now raises nothing.
func RaiseRefundAfterCancel(ctx context.Context, database *db.DB, sub *models.Subscription, transactionID string, now time.Time) error {
	return raiseRefundAfterCancel(ctx, database, sub, transactionID, now, nil)
}

func raiseRefundAfterCancel(ctx context.Context, database *db.DB, sub *models.Subscription, transactionID string, now time.Time, scheduleActive *bool) error {
	q := database.Gen(ctx)
	rail := string(sub.Rail)
	payment, err := q.GetPaymentByPSPTransactionID(ctx, gen.GetPaymentByPSPTransactionIDParams{MerchantID: sub.MerchantID, PspID: &sub.PspID,
		Channel: string(models.ChannelRail), Rail: &rail, TransactionID: transactionID})
	if db.IsNotFound(err) {
		return nil
	} else if err != nil {
		return err
	}
	if !incidents.WithinRefundWindow(payment.OccurredAt, now) {
		return nil
	}
	// Pending refunds already reserve what remains of the charge.
	refunded, err := payments.NewPaymentService(database).GetRefundTotalByPaymentID(ctx, payment.ID)
	if err != nil || refunded >= payment.Amount {
		return err
	}
	// Never propose a refund for a charge a chargeback already decides or reversed.
	if decides, err := q.PaymentDisputeDecides(ctx, gen.PaymentDisputeDecidesParams{MerchantID: sub.MerchantID, PaymentID: payment.ID}); err != nil || decides {
		return err
	}
	if disp, err := q.GetDisputeForUpdate(ctx, gen.GetDisputeForUpdateParams{MerchantID: sub.MerchantID, PspID: sub.PspID, ProviderRef: transactionID}); err == nil && disp.Kind == string(billing.DisputeChargeback) {
		return nil
	} else if err != nil && !db.IsNotFound(err) {
		return err
	}
	endReason := ""
	if sub.EndReason != nil {
		endReason = string(*sub.EndReason)
	}
	canceled := incidents.EffectiveCancelAt(sub.Status == models.StatusEnded, sub.StartedAt, sub.CanceledAt, sub.EndedAt)
	remote := map[string]any{
		"transaction_id": transactionID,
		"amount":         strconv.FormatInt(payment.Amount, 10),
		"currency":       payment.Currency,
		"charged_at":     payment.OccurredAt.UTC().Format(time.RFC3339),
	}
	if sub.RailSubscriptionID != "" {
		remote["rail_subscription_id"] = sub.RailSubscriptionID
	}
	blast := BuildBlastRadius([]BlastRadiusInput{{
		ID:            payment.ID,
		Amount:        payment.Amount,
		Returned:      refunded,
		Currency:      payment.Currency,
		OccurredAt:    payment.OccurredAt.UTC(),
		Rail:          string(sub.Rail),
		TransactionID: transactionID,
	}}, sub.Rail == models.RailCCBill, false, time.Time{})
	local := map[string]any{
		"customer_id":     billing.CustomerID(sub.CustomerID).String(),
		"subscription_id": billing.SubscriptionID(sub.ID).String(),
		"payment_id":      billing.PaymentID(payment.ID).String(),
		"end_reason":      endReason,
		"blast_radius":    blast.EvidenceMap(),
	}
	recommend.RefundChargeOffer(billing.PaymentID(payment.ID), 0, billing.RefundChargedAfterCancel).Apply(local)
	if payment.InvoiceID != nil {
		local["invoice_id"] = billing.InvoiceID(*payment.InvoiceID).String()
	}
	if validCanceled := incidents.ValidCanceledAt(sub.StartedAt, sub.CanceledAt); validCanceled != nil {
		local["canceled_at"] = validCanceled.UTC().Format(time.RFC3339)
	}
	if sub.EndedAt != nil {
		local["ended_at"] = sub.EndedAt.UTC().Format(time.RFC3339)
	}
	if scheduleActive == nil && sub.DeletionScheduledAt != nil {
		active := true
		scheduleActive = &active
	}
	if scheduleActive != nil {
		local["schedule_active"] = *scheduleActive
	}
	f := Finding{Provider: Provider(sub.Rail), PSPID: sub.PspID, Type: FindingChargeAfterCancel, SubjectKey: "payment:" + payment.ID.String(),
		Severity: SeverityCritical, Status: FindingStatusRequiresReview, RequiresAdmin: true, RemoteEvidence: remote, LocalEvidence: local,
		RecommendedAction: incidents.ChargeAfterCancelAction(payment.Amount, payment.Currency, payment.OccurredAt, canceled, endReason, scheduleActive)}
	return raiseFinding(ctx, q, sub.MerchantID, f)
}

// RaiseRefundsAfterCancel raises the refund incident of every charge
// recorded on sub after it was canceled for good, and makes sure a member's
// schedule is stopped: for a rail whose charges are recorded by its own
// bills (Stripe). Idempotent per charge.
func RaiseRefundsAfterCancel(ctx context.Context, database *db.DB, sub *models.Subscription, now time.Time, scheduleActive *bool) error {
	canceled := incidents.EffectiveCancelAt(sub.Status == models.StatusEnded, sub.StartedAt, sub.CanceledAt, sub.EndedAt)
	if (sub.Status != models.StatusEnded && !sub.CancelAtPeriodEnd) || canceled == nil || sub.EndReason == nil || !finalCancelForRefund(string(*sub.EndReason)) {
		return nil
	}
	rows, err := database.Gen(ctx).ListRecordedSubscriptionCharges(ctx, gen.ListRecordedSubscriptionChargesParams{MerchantID: sub.MerchantID,
		SubscriptionIds: []uuid.UUID{sub.ID}, Since: *canceled})
	if err != nil {
		return err
	}
	charged := false
	for _, r := range rows {
		if r.Status != "succeeded" || !r.OccurredAt.After(*canceled) || !incidents.WithinRefundWindow(r.OccurredAt, now) {
			continue
		}
		if err := raiseRefundAfterCancel(ctx, database, sub, r.TransactionID, now, scheduleActive); err != nil {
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
	if sub.EndReason == nil || *sub.EndReason != models.EndReasonUser || (sub.Status != models.StatusEnded && !sub.CancelAtPeriodEnd) {
		return nil
	}
	if _, ok := intents.ProviderCancelType(sub); !ok {
		return nil
	}
	if bookOnly, err := subscriptionlog.BookOnlyNMIEnd(ctx, database, sub, now); err != nil || bookOnly {
		return err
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
	subID := billing.SubscriptionID(sub.ID)
	pspID := billing.PSPID(sub.PspID)
	dunningState := ""
	if sub.DunningState != nil {
		dunningState = string(*sub.DunningState)
	}
	endReason := ""
	if sub.EndReason != nil {
		endReason = string(*sub.EndReason)
	}
	localEv := map[string]any{
		"drift_class":     string(DriftClassStillBillingCanceledSolo),
		"subscription_id": subID.String(),
		"local_subscription": LocalSubscriptionSnapshot{
			SubscriptionID: subID,
			Status:         string(sub.Status),
			DunningState:   dunningState,
			EndReason:      endReason,
			EndedAt:        sub.EndedAt,
		}.EvidenceMap(),
	}
	recommend.NewOffers(recommend.ActionCancelProviderSchedule, map[string]recommend.ActionOffer{
		recommend.ActionCancelProviderSchedule: recommend.CancelProviderScheduleParams(pspID, sub.RailSubscriptionID, subID),
		recommend.ActionAdoptOrRevive:          recommend.AdoptOrReviveParams(subID, pspID, sub.RailSubscriptionID),
	}).Apply(localEv)
	f := Finding{Provider: Provider(sub.Rail), PSPID: sub.PspID, Type: FindingOrphanedSchedule, SubjectKey: sub.ID.String(),
		Severity: SeverityHigh, Status: FindingStatusAdminRequired, RequiresAdmin: true,
		RemoteEvidence:    map[string]any{"rail_subscription_id": sub.RailSubscriptionID},
		LocalEvidence:     localEv,
		RecommendedAction: "the member canceled this subscription and its provider charged it since; cancel_provider_schedule stops the schedule at the provider or adopt_or_revive revives it locally."}
	return raiseFinding(ctx, q, sub.MerchantID, f)
}
