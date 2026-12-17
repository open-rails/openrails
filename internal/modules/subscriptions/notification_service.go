package subscriptions

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/billingfact"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/notificationinbox"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// AccessEndedLookback bounds access-ended notices: a close older than this is
// stale news, never told.
const AccessEndedLookback = 30 * 24 * time.Hour

// CreateNotificationIfAbsent records notification once by its caller-supplied
// ID, with its customer message (billingfact.Record). An existing ID is
// success, which lets retrying fan-out jobs converge without duplicating
// deliveries that already succeeded. An Ongoing one recorded before updates its
// notice instead: a notice_updated fact with its content now, while the email
// stays one a case. A start or a renewal that restores a product resolves the
// access-ended notices of the subscriptions that lost it.
func CreateNotificationIfAbsent(ctx context.Context, database *db.DB, notification *models.NotificationEvent) error {
	return database.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := database.NewWithPgxTx(tx)
		fact, err := buildNotificationFact(ctx, txdb, notification)
		if err != nil {
			return err
		}
		q := txdb.Gen(ctx)
		at, err := billingfact.Record(ctx, q, fact)
		if err != nil {
			return err
		}
		if !at.IsZero() {
			notification.CreatedAt = at
			return resolveRestored(ctx, txdb, notification)
		}
		if !notification.Ongoing {
			return nil // An old fact is no news.
		}
		// The case's notice stays while its fact does; one erased or pruned
		// is gone.
		mid, err := merchant.Require(ctx)
		if err != nil {
			return err
		}
		if _, err := q.GetNotificationFactForDelivery(ctx, gen.GetNotificationFactForDeliveryParams{MerchantID: mid.UUID(), ID: "ntf_" + notification.ID.String()}); errors.Is(err, pgx.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		return notificationinbox.Update(ctx, q, notification.CustomerID, string(notification.EventType), notification.Data, notification.CreatedAt)
	})
}

// EndReasonForAccessRevoke maps an access window's revoke reason to its
// subscription_ended reason. Payment reversals keep their own reason so they
// do not send an access-ended email by default; everything else is
// access_ended.
func EndReasonForAccessRevoke(reason models.AccessRevokeReason) SubscriptionEndReason {
	switch reason {
	case models.AccessRevokeRefund:
		return SubscriptionEndReasonRefund
	case models.AccessRevokeChargeback, models.AccessRevokeFraud:
		return SubscriptionEndReasonChargeback
	default:
		return SubscriptionEndReasonAccessEnded
	}
}

// RecordAccessEnded records the customer's access-ended notice once per product and close,
// and emits subscription.ended for the named subscription when it is canceled.
func RecordAccessEnded(ctx context.Context, database *db.DB, customer uuid.UUID, product billing.ProductID, subscription billing.SubscriptionID, closedAt, now time.Time, source string, reason SubscriptionEndReason) error {
	if closedAt.Before(now.Add(-AccessEndedLookback)) {
		return nil
	}
	if reason == "" {
		reason = SubscriptionEndReasonAccessEnded
	}
	return database.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := database.NewWithPgxTx(tx)
		mid, err := merchant.Require(ctx)
		if err != nil {
			return err
		}
		q := txdb.Gen(ctx)
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: customer}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		row, err := q.GetCustomer(ctx, gen.GetCustomerParams{MerchantID: mid.UUID(), ID: customer})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		already, err := q.SubscriptionEndedNotificationExistsSince(ctx, gen.SubscriptionEndedNotificationExistsSinceParams{
			MerchantID: mid.UUID(), CustomerID: customer, ProductID: product.String(), Since: closedAt,
		})
		if err != nil {
			return err
		}
		if row.ErasedAt == nil && !already {
			if err := CreateNotificationIfAbsent(ctx, txdb, &models.NotificationEvent{
				ID:         uuidutil.DerivedV7(closedAt, customer, "access-ended:"+product.String()+":"+closedAt.Format(time.RFC3339Nano)),
				CustomerID: customer,
				EventType:  models.NotificationSubscriptionEnded,
				CreatedAt:  now,
				Data: models.NotificationData{
					Reason:         string(reason),
					EndedAt:        &closedAt,
					AccessEnded:    true,
					ProductID:      product,
					Source:         source,
					SubscriptionID: subscription,
				},
			}); err != nil {
				return err
			}
		}
		if subscription.IsZero() {
			return nil
		}
		sub, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: subscription.UUID()})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return subscriptionlog.RecordEnded(ctx, q, &sub, closedAt)
	})
}

func buildNotificationFact(ctx context.Context, database *db.DB, notification *models.NotificationEvent) (billingfact.Fact, error) {
	if err := db.EnsureCustomerRow(ctx, database.Qx(ctx), uuid.Nil, notification.CustomerID); err != nil {
		return billingfact.Fact{}, err
	}
	if err := qualifyMembershipAccessNotification(ctx, database, notification); err != nil {
		return billingfact.Fact{}, err
	}
	data, err := notification.DataJSONB()
	if err != nil {
		return billingfact.Fact{}, err
	}
	tid, err := merchant.Require(ctx)
	if err != nil {
		return billingfact.Fact{}, err
	}
	return billingfact.Fact{
		ID:         notification.ID,
		MerchantID: tid.UUID(),
		CustomerID: notification.CustomerID,
		EventType:  string(notification.EventType),
		Data:       data,
		CreatedAt:  notification.CreatedAt,
	}, nil
}

// qualifyMembershipAccessNotification qualifies an end fact against the grants
// in the same transaction. A canceled renewal cannot claim that retained paid
// access ended.
func qualifyMembershipAccessNotification(ctx context.Context, database *db.DB, n *models.NotificationEvent) error {
	if n.EventType != models.NotificationSubscriptionEnded || n.Data.SubscriptionID.IsZero() {
		return nil
	}
	if n.CreatedAt.IsZero() {
		return errors.New("membership end notification requires its observed time")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	q := database.Gen(ctx)
	policy, err := entitlements.LoadDunningAccessPolicy(ctx, database)
	if err != nil {
		return err
	}
	access, err := q.SubscriptionNotificationAccess(ctx, gen.SubscriptionNotificationAccessParams{
		MerchantID:           mid.UUID(),
		CustomerID:           n.CustomerID,
		SubscriptionID:       n.Data.SubscriptionID.UUID(),
		AtTime:               n.CreatedAt,
		SuspendDuringDunning: policy.SuspendDuringDunning,
		SuspendWhenHeld:      policy.SuspendWhenHeld,
	})
	if err != nil {
		return err
	}
	if access.Retained {
		n.EventType = models.NotificationSubscriptionCanceled
		n.Data.AccessEnded = false
		n.Data.EndedAt = nil
		if !access.RetainedUntil.IsZero() {
			at := access.RetainedUntil.UTC()
			n.Data.EndedAt = &at
		}
		return nil
	}
	if access.ClosedAt.IsZero() {
		if n.Data.AccessEnded && !n.Data.ProductID.IsZero() {
			live, err := q.HasLiveProductAccess(ctx, gen.HasLiveProductAccessParams{
				MerchantID:           mid.UUID(),
				CustomerID:           n.CustomerID,
				ProductID:            n.Data.ProductID.UUID(),
				AtTime:               n.CreatedAt,
				SuspendDuringDunning: policy.SuspendDuringDunning,
				SuspendWhenHeld:      policy.SuspendWhenHeld,
			})
			if err != nil {
				return err
			}
			if !live {
				if n.Data.EndedAt == nil {
					at := n.CreatedAt.UTC()
					n.Data.EndedAt = &at
				}
				return nil
			}
		}
		n.EventType = models.NotificationSubscriptionCanceled
		n.Data.AccessEnded = false
		n.Data.EndedAt = nil
		return nil
	}
	at := access.ClosedAt.UTC()
	if !n.Data.AccessEnded || n.Data.EndedAt == nil || !n.Data.EndedAt.After(at) {
		n.Data.EndedAt = &at
	}
	n.Data.AccessEnded = true
	return nil
}
