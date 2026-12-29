package subscriptions

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/billingfact"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/discounts"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/notice"
	"github.com/open-rails/openrails/internal/notificationinbox"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// AccessEndedLookback bounds access-ended notices: a close older than this is
// stale news, never told.
const AccessEndedLookback = 30 * 24 * time.Hour

// AccessRenewalReminderLead is how far ahead of a renewal grace deadline the
// automatic pre-deadline reminder fires. AccessRenewalReminderMinAge prevents
// short grace waves (<= 48h) from immediately sending both notices back-to-back.
const (
	AccessRenewalReminderLead   = 48 * time.Hour
	AccessRenewalReminderMinAge = 24 * time.Hour
)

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
		if row.ErasedAt == nil {
			if err := resolveRenewalNoticesForProducts(ctx, q, customer, now, []uuid.UUID{product.UUID()}); err != nil {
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

// RecordAccessRenewalReminder emits access_renewal_reminder at most once per
// (customer, product, endsAt) when an access_renewal_required notice is still
// open (and was opened at least AccessRenewalReminderMinAge ago), the customer
// still has live non-staff free grant access for product ending within
// (now, now + AccessRenewalReminderLead], and holds neither live paid
// ownership nor a live staff grant. Any quoted discount is re-verified as
// active, unredeemed, and unexpired before being repeated in the reminder.
func RecordAccessRenewalReminder(ctx context.Context, database *db.DB, customer uuid.UUID, product billing.ProductID, now time.Time) error {
	now = now.UTC().Truncate(time.Microsecond)
	reminderCutoff := now.Add(AccessRenewalReminderLead)
	minCreatedAt := now.Add(-AccessRenewalReminderMinAge)
	return database.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := database.NewWithPgxTx(tx)
		mid, err := merchant.Require(ctx)
		if err != nil {
			return err
		}
		q := txdb.Gen(ctx)
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: customer}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		cust, err := q.GetCustomer(ctx, gen.GetCustomerParams{MerchantID: mid.UUID(), ID: customer})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		if cust.ErasedAt != nil {
			return nil
		}
		prod, err := q.GetProductByID(ctx, gen.GetProductByIDParams{MerchantID: mid.UUID(), ID: product.UUID()})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		paid, err := q.CustomerHasLivePaidProductOwnership(ctx, gen.CustomerHasLivePaidProductOwnershipParams{
			MerchantID: mid.UUID(),
			CustomerID: customer,
			ProductID:  prod.ID,
			TierGroup:  prod.TierGroup,
			Now:        now,
		})
		if err != nil || paid {
			return err
		}
		staff, err := q.CustomerHasLiveStaffGrant(ctx, gen.CustomerHasLiveStaffGrantParams{
			MerchantID: mid.UUID(),
			CustomerID: customer,
			ProductID:  prod.ID,
			TierGroup:  prod.TierGroup,
			Now:        now,
		})
		if err != nil || staff {
			return err
		}
		grants, err := q.ListLiveGrantsForProduct(ctx, gen.ListLiveGrantsForProductParams{
			MerchantID: mid.UUID(),
			CustomerID: customer,
			ProductID:  prod.ID,
		})
		if err != nil {
			return err
		}
		var (
			hasLive bool
			endsAt  time.Time
		)
		for _, g := range grants {
			if g.StartsAt.After(now) {
				continue
			}
			if g.EndsAt == nil {
				return nil
			}
			if !g.EndsAt.After(now) {
				continue
			}
			if !hasLive || g.EndsAt.After(endsAt) {
				hasLive = true
				endsAt = g.EndsAt.UTC().Truncate(time.Microsecond)
			}
		}
		if !hasLive || !endsAt.After(now) || endsAt.After(reminderCutoff) {
			return nil
		}
		// Skip if a seamless follow-on grant continues access past endsAt.
		for _, g := range grants {
			if !g.StartsAt.After(endsAt) && (g.EndsAt == nil || g.EndsAt.After(endsAt)) {
				return nil
			}
		}

		factID := uuidutil.DerivedV7(endsAt, customer, uuidutil.Name("access-renewal-reminder", prod.ID.String(), endsAt.Format(time.RFC3339Nano)))
		exists, err := q.NotificationFactExists(ctx, gen.NotificationFactExistsParams{
			MerchantID: mid.UUID(),
			ID:         billingfact.EventID(factID),
		})
		if err != nil || exists {
			return err
		}

		open, reqData, openedAt, err := notificationinbox.OpenState(ctx, q, customer, notice.Product(prod.ID, notice.AccessRenewalRequired))
		if err != nil || !open {
			return err
		}
		if openedAt.After(minCreatedAt) {
			return nil
		}

		productName := reqData.ProductName
		if productName == "" {
			productName = strings.TrimSpace(prod.DisplayName)
			if productName == "" {
				productName = prod.Key
			}
		}
		remData := models.NotificationData{
			ProductID:             billing.ProductID(prod.ID),
			ProductName:           productName,
			EndedAt:               &endsAt,
			Currency:              reqData.Currency,
			BillingIntervalMonths: reqData.BillingIntervalMonths,
			BillingIntervalHours:  reqData.BillingIntervalHours,
			RecoveryAction:        billing.NotificationRecoveryResubscribe,
		}
		if reqData.OldAmount != nil && reqData.Amount != nil && *reqData.OldAmount > *reqData.Amount {
			quoteDiscount := false
			var (
				discountDur billing.DiscountDuration
				discountExp *time.Time
			)
			if !reqData.DiscountID.IsZero() {
				d, dErr := q.GetDiscount(ctx, gen.GetDiscountParams{MerchantID: mid.UUID(), ID: reqData.DiscountID.UUID()})
				if dErr != nil && !db.IsNotFound(dErr) {
					return dErr
				}
				if dErr == nil && d.Status == string(billing.DiscountStatusActive) && (d.RedeemBy == nil || d.RedeemBy.After(now)) {
					cd, cdErr := q.GetActiveCustomerDiscountByDiscount(ctx, gen.GetActiveCustomerDiscountByDiscountParams{
						MerchantID: mid.UUID(),
						CustomerID: customer,
						DiscountID: d.ID,
					})
					if cdErr != nil && !db.IsNotFound(cdErr) {
						return cdErr
					}
					if cdErr == nil && cd.Status == string(billing.CustomerDiscountStatusActive) && (cd.ExpiresAt == nil || cd.ExpiresAt.After(now)) {
						quoteDiscount = true
						discountDur = billing.DiscountDuration(d.Duration)
						discountExp = discounts.ClampExpiresAt(cd.ExpiresAt, d.RedeemBy)
					}
				}
			} else if reqData.DiscountExpiresAt == nil || reqData.DiscountExpiresAt.After(now) {
				quoteDiscount = true
				discountDur = reqData.DiscountDuration
				discountExp = reqData.DiscountExpiresAt
			}
			if quoteDiscount {
				amt := *reqData.Amount
				old := *reqData.OldAmount
				remData.Amount = &amt
				remData.OldAmount = &old
				remData.DiscountID = reqData.DiscountID
				remData.DiscountDuration = discountDur
				if discountExp != nil {
					exp := discountExp.UTC()
					remData.DiscountExpiresAt = &exp
				}
			} else {
				reg := *reqData.OldAmount
				remData.Amount = &reg
			}
		} else if reqData.Amount != nil {
			amt := *reqData.Amount
			remData.Amount = &amt
		}

		raw, err := json.Marshal(remData)
		if err != nil {
			return err
		}
		_, err = billingfact.Record(ctx, q, billingfact.Fact{
			ID:         factID,
			MerchantID: mid.UUID(),
			CustomerID: customer,
			EventType:  string(models.NotificationAccessRenewalReminder),
			Data:       raw,
			CreatedAt:  now,
		})
		return err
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
