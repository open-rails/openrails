package subscriptions

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/billingfact"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/notificationinbox"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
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

// RecordAccessEnded records the customer's access-ended notice once per product and close,
// and emits subscription.ended for the ended subscription when named.
func RecordAccessEnded(ctx context.Context, database *db.DB, customer uuid.UUID, product billing.ProductID, subscription billing.SubscriptionID, closedAt, now time.Time, source string) error {
	if closedAt.Before(now.Add(-AccessEndedLookback)) {
		return nil
	}
	return database.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := database.NewWithPgxTx(tx)
		if err := CreateNotificationIfAbsent(ctx, txdb, &models.NotificationEvent{
			ID:         uuidutil.DerivedV7(closedAt, customer, "access-ended:"+product.String()+":"+closedAt.Format(time.RFC3339Nano)),
			CustomerID: customer,
			EventType:  models.NotificationSubscriptionEnded,
			CreatedAt:  now,
			Data: models.NotificationData{
				Reason:         string(SubscriptionEndReasonAccessEnded),
				EndedAt:        &closedAt,
				AccessEnded:    true,
				ProductID:      product,
				Source:         source,
				SubscriptionID: subscription,
			},
		}); err != nil {
			return err
		}
		if subscription.IsZero() {
			return nil
		}
		mid, err := merchant.Require(ctx)
		if err != nil {
			return err
		}
		q := txdb.Gen(ctx)
		sub, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: subscription.UUID()})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		ended := closedAt.UTC()
		ev := billing.SubscriptionHostEvent{
			SubscriptionID:        subscription,
			CustomerID:            billing.CustomerID(sub.CustomerID),
			ProductID:             billing.ProductID(sub.ProductID),
			Status:                billing.SubscriptionStatus(sub.Status),
			Quantity:              sub.Quantity,
			CurrentPeriodStartsAt: sub.CurrentPeriodStartsAt,
			CurrentPeriodEndsAt:   sub.CurrentPeriodEndsAt,
			CanceledAt:            sub.CanceledAt,
			EndedAt:               &ended,
		}
		if sub.CancelType != nil {
			ev.CancelType = billing.CancelType(*sub.CancelType)
		}
		raw, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		return hostevents.Record(ctx, q, hostevents.Fact{
			MerchantID:  sub.MerchantID,
			EventType:   string(billing.HostEventSubscriptionEnded),
			SubjectType: "subscription",
			SubjectID:   sub.ID,
			OccurredAt:  ended,
			Data:        raw,
			DedupeKey:   "subscription.ended:" + sub.ID.String(),
		})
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
	access, err := database.Gen(ctx).SubscriptionNotificationAccess(ctx, gen.SubscriptionNotificationAccessParams{
		MerchantID: mid.UUID(), CustomerID: n.CustomerID, SubscriptionID: n.Data.SubscriptionID.UUID().String(), AtTime: n.CreatedAt,
	})
	if err != nil {
		return err
	}
	if access.Retained || access.ClosedAt.IsZero() {
		n.EventType = models.NotificationSubscriptionCanceled
		n.Data.AccessEnded = false
		n.Data.EndedAt = nil
		if !access.RetainedUntil.IsZero() {
			at := access.RetainedUntil.UTC()
			n.Data.EndedAt = &at
		}
		return nil
	}
	at := access.ClosedAt.UTC()
	n.Data.AccessEnded, n.Data.EndedAt = true, &at
	return nil
}
