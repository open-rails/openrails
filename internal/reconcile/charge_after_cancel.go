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
	"github.com/open-rails/openrails/internal/findings"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/rails"
)

// One rule for a provider's charge after a subscription ended, on every rail
// and path: a member's own cancel (or the merchant's, a chargeback, an
// upgrade) stands, so the charge is recorded on the canceled subscription,
// grants nothing, and its refund is a proposal a person decides; a member's
// schedule is stopped. Any other end (no recorded reason, a failed payment,
// a lapse) is refuted by an approved charge on that same provider
// subscription, which restores it (lifecycle RenewalPaid, a claim's revival).

// chargedAfterMemberCancel handles the provider's approved charges on a
// schedule its member canceled: each is recorded on the canceled
// subscription, its refund proposed, and the schedule stopped.
func chargedAfterMemberCancel(ctx context.Context, database *db.DB, sub *models.Subscription, paid []RemoteTransaction, now time.Time) error {
	if err := retainingUnresolved(ctx, database, sub, paid, func(kept []RemoteTransaction) error {
		return database.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := backfillSubscriptionPayments(ctx, database.NewWithPgxTx(tx), sub, kept, now, defaultBackfillLookback)
			return err
		})
	}); err != nil {
		return err
	}
	for _, t := range paid {
		if err := ProposeRefundAfterCancel(ctx, database, sub, t.TransactionID, now); err != nil {
			return err
		}
	}
	return StopMemberCanceled(ctx, database, sub, now)
}

// ProposeRefundAfterCancel raises the refund of the recorded charge
// transactionID, collected on sub after it was canceled for good, as a
// proposal a person decides through pending actions; nothing is refunded
// automatically. A charge not recorded yet raises nothing.
func ProposeRefundAfterCancel(ctx context.Context, database *db.DB, sub *models.Subscription, transactionID string, now time.Time) error {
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
		"paid_at": payment.PurchasedAt.UTC().Format(time.RFC3339)}
	f := Finding{Provider: Provider(sub.Rail), PSPID: sub.PspID, Type: FindingChargeAfterCancel, SubjectKey: "payment:" + payment.ID.String(),
		Severity: SeverityCritical, Status: FindingStatusRequiresReview, RequiresAdmin: true, Source: billing.ProposalSourceVerification, RemoteEvidence: remote,
		RecommendedAction: fmt.Sprintf("the provider charged subscription %s after it was canceled (%s): the cancel stands and the charge grants nothing; approving queues its full refund",
			billing.SubscriptionID(sub.ID), cancelType)}
	rv := sub.RowVersion
	customer := billing.CustomerID(sub.CustomerID)
	f.Change = &Change{FindingChange: billing.FindingChange{Kind: billing.ChangeRefundChargeAfterCancel, Subject: transactionSubject(transactionID), CustomerID: &customer,
		From:    map[string]any{"status": string(sub.Status), "cancel_type": cancelType, "canceled_at": timeOrNil(sub.CanceledAt)},
		To:      map[string]any{"refund": map[string]any{"transaction_id": transactionID, "amount": strconv.FormatInt(payment.Amount, 10), "currency": payment.Currency}},
		Effects: billing.ChangeEffects{MovesMoney: true}, Basis: billing.ChangeBasis{RowVersion: &rv}, ObservedAt: now.UTC(),
		Evidence: billing.ChangeEvidence{Read: "by_id", Provider: remote}},
		Apply: ChangeApply{RefundCharge: &RefundChargeAction{SubscriptionID: sub.ID, Rail: rail, TransactionID: transactionID}}}
	cols, err := proposalColumns(f)
	if err != nil {
		return err
	}
	action := f.RecommendedAction
	_, err = findings.Raise(ctx, q, findings.Observation{MerchantID: sub.MerchantID, PspID: &sub.PspID,
		FindingType: string(f.Type), SubjectKey: f.SubjectKey, Status: string(f.Status), Severity: findings.SeverityCritical, RecommendedAction: &action,
		Evidence: findingEvidence(f), Change: cols.change, Source: cols.source, EvidenceDigest: cols.digest})
	return err
}

// ProposeRefundsAfterCancel raises the refund proposal of every charge
// recorded on sub after it was canceled for good, and makes sure a member's
// schedule is stopped: for a rail whose charges are recorded by its own
// bills (Stripe). Idempotent per charge.
func ProposeRefundsAfterCancel(ctx context.Context, database *db.DB, sub *models.Subscription, now time.Time) error {
	if sub.Status != models.StatusCanceled || sub.CanceledAt == nil || sub.CancelType == nil ||
		!chargedAfterCancel(string(sub.Status), string(*sub.CancelType), sub.CanceledAt, sub.CanceledAt.Add(time.Microsecond)) {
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
		if err := ProposeRefundAfterCancel(ctx, database, sub, r.TransactionID, now); err != nil {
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
// stop is a proposal instead.
func StopMemberCanceled(ctx context.Context, database *db.DB, sub *models.Subscription, now time.Time) error {
	if sub.CancelType == nil || *sub.CancelType != models.CancelTypeUser || sub.Status != models.StatusCanceled {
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
		return proposeScheduleStop(ctx, database.Gen(ctx), sub, now)
	}
	return err
}

// proposeScheduleStop raises the stop of a member's canceled schedule as a
// proposal, when it cannot be queued at once.
func proposeScheduleStop(ctx context.Context, q *gen.Queries, sub *models.Subscription, now time.Time) error {
	remote := map[string]any{"rail_subscription_id": sub.RailSubscriptionID}
	f := Finding{Provider: Provider(sub.Rail), PSPID: sub.PspID, Type: FindingOrphanedSchedule, SubjectKey: sub.ID.String(),
		Severity: SeverityHigh, Status: FindingStatusAdminRequired, RequiresAdmin: true, RemoteEvidence: remote, Source: billing.ProposalSourceVerification,
		RecommendedAction: "the member canceled this subscription and its provider charged it since; approving stops the schedule at the provider."}
	rv := sub.RowVersion
	customer := billing.CustomerID(sub.CustomerID)
	f.Change = &Change{FindingChange: billing.FindingChange{Kind: billing.ChangeCancelProviderSchedule, Subject: subscriptionSubject(sub.ID), CustomerID: &customer,
		From:    map[string]any{"status": string(sub.Status), "current_period_ends_at": timeOrNil(sub.CurrentPeriodEndsAt)},
		To:      map[string]any{"provider_schedule": "canceled"},
		Effects: billing.ChangeEffects{ProviderWrite: true}, Basis: billing.ChangeBasis{RowVersion: &rv}, ObservedAt: now.UTC(),
		Evidence: billing.ChangeEvidence{Read: "by_id", Provider: remote}},
		Apply: ChangeApply{CancelSchedule: &CancelScheduleAction{SubscriptionID: sub.ID}}}
	cols, err := proposalColumns(f)
	if err != nil {
		return err
	}
	action := f.RecommendedAction
	_, err = findings.Raise(ctx, q, findings.Observation{MerchantID: sub.MerchantID, PspID: &sub.PspID,
		FindingType: string(f.Type), SubjectKey: f.SubjectKey, Status: string(f.Status), RecommendedAction: &action,
		Evidence: findingEvidence(f), Change: cols.change, Source: cols.source, EvidenceDigest: cols.digest})
	return err
}

// retainingUnresolved runs one subscription's backfill, setting aside each
// receipt no accepted bill can hold: it stays a durable finding and the rest
// land. A failed attempt rolls back before the next.
func retainingUnresolved(ctx context.Context, database *db.DB, sub *models.Subscription, txns []RemoteTransaction, run func([]RemoteTransaction) error) error {
	for {
		err := run(txns)
		var unresolved *UnresolvedReceiptError
		if !errors.As(err, &unresolved) {
			return err
		}
		kept := make([]RemoteTransaction, 0, len(txns))
		for _, t := range txns {
			if (t.TransactionID != unresolved.TransactionID && (sub.Rail != models.RailNMI || t.OriginalTransactionID != unresolved.TransactionID)) || !rails.SameSubscription(string(sub.Rail), t.SubscriptionID, sub.RailSubscriptionID) {
				kept = append(kept, t)
			}
		}
		if len(kept) == len(txns) {
			return err
		}
		if err := recordUnresolvedReceipt(ctx, database.Gen(ctx), sub, unresolved); err != nil {
			return err
		}
		txns = kept
	}
}
