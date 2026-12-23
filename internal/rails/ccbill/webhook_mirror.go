package ccbill

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// lockCCBillSubscription locks the customer in canonical spend-lock order
// before locking the CCBill subscription row for update.
func lockCCBillSubscription(ctx context.Context, d *db.DB, railSubID string) (*models.Subscription, error) {
	railSubID = strings.TrimSpace(railSubID)
	if railSubID == "" {
		return nil, errors.New("provider subscription reference is required")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	psp, err := db.RequirePSPID(ctx)
	if err != nil {
		return nil, err
	}
	q := d.Gen(ctx)
	// The repository lookup can respell the provider ID and lock the subscription.
	peek, err := q.GetSubscriptionByPSPSubID(ctx, gen.GetSubscriptionByPSPSubIDParams{
		MerchantID: mid.UUID(), PspID: psp, Rail: string(models.RailCCBill), RailSubscriptionID: railSubID,
	})
	if err != nil {
		return nil, err
	}
	if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{
		MerchantID: peek.MerchantID,
		ID:         peek.CustomerID,
	}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("failed to lock customer: %w", err)
	}
	return subscriptions.NewSubscriptionRepo(d).GetByPSPSubscriptionIDForUpdate(ctx, string(models.RailCCBill), railSubID)
}

// ccbillCanResume reports whether a canceled or ended CCBill subscription can
// be resumed without a payment inside its remaining paid period.
func ccbillCanResume(sub *models.Subscription, at time.Time) bool {
	if sub == nil || sub.EndReason == nil || sub.CurrentPeriodEndsAt == nil || !sub.CurrentPeriodEndsAt.After(at.UTC()) {
		return false
	}
	switch *sub.EndReason {
	case models.EndReasonUser, models.EndReasonMerchant, models.EndReasonDunningExhausted, models.EndReasonUnpaidCutoff, models.EndReasonUnknown:
	default:
		return false
	}
	if sub.Status == models.StatusActive && sub.CancelAtPeriodEnd {
		return true
	}
	if sub.Status == models.StatusEnded && (sub.EndedAt == nil || !sub.EndedAt.Before(*sub.CurrentPeriodEndsAt)) {
		return true
	}
	return false
}

// ccbillCancelFactTime returns at.UTC(), advancing past any existing resume or
// reinstate fact at >= at so a same-clock cancel sorts causally after it.
func ccbillCancelFactTime(ctx context.Context, q *gen.Queries, merchantID, subID uuid.UUID, at time.Time) (time.Time, error) {
	eff := at.UTC().Truncate(time.Microsecond)
	rows, err := q.ListSubscriptionFactsBySubscriptionIDs(ctx, gen.ListSubscriptionFactsBySubscriptionIDsParams{
		MerchantID:      merchantID,
		SubscriptionIds: []uuid.UUID{subID},
	})
	if err != nil {
		return time.Time{}, err
	}
	for i := range rows {
		if rows[i].FactType != subscriptionlog.FactResumeRequested && rows[i].FactType != subscriptionlog.FactReinstateRequested {
			continue
		}
		existingAt := rows[i].EffectiveAt.UTC().Truncate(time.Microsecond)
		if !existingAt.Before(eff) {
			eff = existingAt.Add(time.Microsecond)
		}
	}
	return eff, nil
}

func ccbillRecordNoticeDisputedChange(ctx context.Context, q *gen.Queries, sub *models.Subscription, endReason, reason string, at time.Time, by subscriptionlog.Attribution) error {
	decision := "notice_disputed"
	status := string(sub.Status)
	var erPtr, reasonPtr, originPtr, actorPtr, execPtr *string
	if endReason != "" {
		erPtr = &endReason
	}
	if reason != "" {
		reasonPtr = &reason
	}
	if by.Origin != "" {
		o := by.Origin
		originPtr = &o
	}
	if by.Actor != "" {
		a := by.Actor
		actorPtr = &a
	}
	if by.Executor != "" {
		e := by.Executor
		execPtr = &e
	}
	return q.InsertSubscriptionChange(ctx, gen.InsertSubscriptionChangeParams{
		MerchantID:              sub.MerchantID,
		SubscriptionID:          sub.ID,
		Kind:                    "status",
		OccurredAt:              at.UTC().Truncate(time.Microsecond),
		Decision:                &decision,
		FromStatus:              &status,
		ToStatus:                &status,
		EndReason:               erPtr,
		FromCurrentPeriodEndsAt: sub.CurrentPeriodEndsAt,
		ToCurrentPeriodEndsAt:   sub.CurrentPeriodEndsAt,
		Origin:                  originPtr,
		Actor:                   actorPtr,
		Executor:                execPtr,
		OperationID:             by.OperationID,
		Reason:                  reasonPtr,
	})
}

func ccbillEndedNotice(sub *models.Subscription, ended subscriptions.SubscriptionEndReason) *models.NotificationEvent {
	return &models.NotificationEvent{
		ID:         uuidutil.NewV7(),
		CustomerID: sub.CustomerID,
		EventType:  models.NotificationSubscriptionEnded,
		Data: models.NotificationData{
			SubscriptionID: billing.SubscriptionID(sub.ID),
			ProductID:      billing.ProductID(sub.ProductID),
			Reason:         string(ended),
		},
	}
}

func ccbillPaymentFailedNotice(sub *models.Subscription, data models.NotificationData) *models.NotificationEvent {
	data.SubscriptionID = billing.SubscriptionID(sub.ID)
	data.ProductID = billing.ProductID(sub.ProductID)
	data.RetryStatus, data.RecoveryAction = billing.NotificationRetryUnknown, billing.NotificationRecoveryContactSupport
	if data.NextAttemptAt != nil {
		next := data.NextAttemptAt.UTC()
		data.NextAttemptAt = &next
		data.RetryStatus, data.RecoveryAction = billing.NotificationRetryScheduled, billing.NotificationRecoveryUpdatePaymentMethod
	}
	return &models.NotificationEvent{
		ID:         uuidutil.NewV7(),
		CustomerID: sub.CustomerID,
		EventType:  models.NotificationPaymentMethodFailed,
		Data:       data,
	}
}

// recordNotices persists event facts with the domain change, never after commit.
func (s *CCBillWebhookService) recordNotices(ctx context.Context, d *db.DB, notes ...*models.NotificationEvent) error {
	for _, n := range notes {
		if n == nil {
			continue
		}
		n.ID = uuidutil.DerivedV7(uuidutil.TimeOf(n.Data.SubscriptionID.UUID()), db.PSPIDFromContext(ctx), s.Data.EventType+":"+s.stableDedupeEventKey()+":"+n.CustomerID.String()+":"+string(n.EventType)+":"+n.Data.SubscriptionID.String())
		n.CreatedAt = s.now()
		if err := subscriptions.CreateNotificationIfAbsent(ctx, d, n); err != nil {
			return fmt.Errorf("record CCBill notification: %w", err)
		}
	}
	return nil
}

// ccbillReactivationUnapplied is the provider.unapplied subject of
// memberships CCBill reactivated that the lifecycle cannot resume (no paid
// period left, or a chargeback).
const ccbillReactivationUnapplied = "ccbill_reactivation"

func raiseCCBillIncident(ctx context.Context, d *db.DB, sub *models.Subscription, subject, action string, evidence map[string]any) error {
	evidence["subscription_id"] = billing.SubscriptionID(sub.ID).String()
	evidence["rail_subscription_id"] = sub.RailSubscriptionID
	evidence["local_status"] = string(sub.Status)
	raw, err := json.Marshal(evidence)
	if err != nil {
		return err
	}
	_, err = incidents.Raise(ctx, d.Gen(ctx), incidents.Incident{Merchant: sub.MerchantID, Type: incidents.ProviderUnapplied, Subject: subject,
		Action: action, Evidence: raw}, incidents.Item{Key: "subscription:" + sub.ID.String(), Body: raw})
	return err
}

// lifecycleIn is the lifecycle service bound to the caller's transaction, so a
// core writer runs under the row lock the handler already holds.
func (s *CCBillWebhookService) lifecycleIn(d *db.DB) *subscriptions.SubscriptionLifecycleService {
	lc := subscriptions.NewSubscriptionLifecycleService(d, nil, nil, nil, payments.NewPaymentService(d, s.Clock), s.Clock)
	if s.SubscriptionLifecycleService != nil {
		lc.SetConfig(s.SubscriptionLifecycleService.Config)
	}
	lc.SetProviderCancelScheduler(intents.NewProviderCancelScheduler(d, intents.OriginProvider, "CCBill reported a refund, void or chargeback; CCBill must stop rebilling"))
	return lc
}
