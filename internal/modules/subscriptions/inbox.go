package subscriptions

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/notificationinbox"
	"github.com/open-rails/user-intelligence/notify"
)

// inboxKey selects deliberate notices, independently of the retained event log.
func inboxKey(n *models.NotificationEvent) (string, bool) {
	kind := string(n.EventType)
	switch {
	case notificationinbox.IsPaymentIssue(kind):
		if n.Data.Source == "customer_checkout" || n.Data.Source == "customer_subscription_change" {
			return "", false
		}
	case n.EventType == models.NotificationPremiumEnded:
		if !n.Data.AccessEnded {
			return "", false
		}
	case n.EventType == models.NotificationPremiumRenewed:
		if !n.Data.DowngradeApplied {
			return "", false
		}
		return "event:" + n.ID.String(), true
	default:
		return "", false
	}
	if !n.Data.SubscriptionID.IsZero() {
		return subscriptionIssue(n.Data.SubscriptionID.UUID(), kind), true
	}
	if !n.Data.InvoiceID.IsZero() {
		return invoiceIssue(n.Data.InvoiceID.UUID(), kind), true
	}
	return "event:" + n.ID.String(), true
}

func subscriptionIssue(id uuid.UUID, kind string) string {
	return notificationinbox.IssueKey("subscription", id, kind)
}
func invoiceIssue(id uuid.UUID, kind string) string {
	return notificationinbox.IssueKey("invoice", id, kind)
}

func publishInbox(ctx context.Context, d *db.DB, tx pgx.Tx, n *models.NotificationEvent) error {
	if d.Notifications() == nil {
		return nil
	}
	if !n.Data.SubscriptionID.IsZero() {
		switch n.EventType {
		case models.NotificationPremiumStarted, models.NotificationPremiumRenewed:
			if err := withdrawRestoredSubscription(ctx, d, n.CustomerID, n.Data.SubscriptionID.UUID(), n.CreatedAt); err != nil {
				return err
			}

		}
	}
	key, selected := inboxKey(n)
	if !selected {
		return nil
	}
	channel, recipient, err := notificationinbox.Recipient(ctx, d, n.CustomerID)
	if err != nil || channel == nil {
		return err
	}
	data, err := json.Marshal(n.Data)
	if err != nil {
		return err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	revision, err := issueRevision(ctx, tx, mid.UUID(), n.CustomerID, key, n.ID)
	if err != nil {
		return err
	}
	in := notify.Publication{RecipientID: recipient.ID, ID: key, Revision: revision,
		Kind: string(n.EventType), Data: data, CreatedAt: n.CreatedAt,
		ActionRequested: billing.CustomerNotificationActionRequested(string(n.EventType))}
	return channel.Sink.Publish(ctx, []notify.Publication{in}, tx)
}

// A new subscription may restore the same product that an older one lost.
// Select those identities from authoritative billing rows, never the inbox.
func withdrawRestoredSubscription(ctx context.Context, d *db.DB, customerID, subscriptionID uuid.UUID, at time.Time) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	active, err := d.Gen(ctx).ActiveCustomerSubscriptionExists(ctx, gen.ActiveCustomerSubscriptionExistsParams{MerchantID: mid.UUID(), CustomerID: customerID, SubscriptionID: subscriptionID})
	if err != nil || !active {
		return err
	}
	if err := WithdrawSubscriptionPaymentNotices(ctx, d, customerID, subscriptionID); err != nil {
		return err
	}
	ids, err := d.Gen(ctx).ListRestoredProductSubscriptions(ctx, gen.ListRestoredProductSubscriptionsParams{MerchantID: mid.UUID(), CustomerID: customerID, SubscriptionID: subscriptionID, AtTime: at})
	if err != nil {
		return err
	}
	keys := make([]string, 0, len(ids))
	for _, id := range ids {
		keys = append(keys, subscriptionIssue(id, "premium_ended"))
	}
	return notificationinbox.Withdraw(ctx, d, customerID, keys)
}

// issueRevision serializes all producers of one exact issue, even if their
// domain transitions lock different source rows. Repeated withdrawals reuse the
// same tombstone; new source facts advance the revision and may reopen it.
func issueRevision(ctx context.Context, tx pgx.Tx, merchantID, customerID uuid.UUID, key string, sourceEvent uuid.UUID) (int64, error) {
	if err := notificationinbox.RequireOrdering(ctx, tx, merchantID); err != nil {
		return 0, err
	}
	var event *uuid.UUID
	if sourceEvent != uuid.Nil {
		event = &sourceEvent
	}
	return gen.New(tx).PublishNotificationIssue(ctx, gen.PublishNotificationIssueParams{MerchantID: merchantID, CustomerID: customerID, IssueKey: key, SourceEvent: event})
}

// WithdrawSubscriptionPaymentNotices follows confirmed payment or reinstatement.
// The caller has already updated the subscription in the same transaction.
func WithdrawSubscriptionPaymentNotices(ctx context.Context, d *db.DB, customerID, subscriptionID uuid.UUID) error {
	keys := make([]string, 0, len(notificationinbox.PaymentIssueKinds()))
	for _, kind := range notificationinbox.PaymentIssueKinds() {
		keys = append(keys, subscriptionIssue(subscriptionID, kind))
	}
	return notificationinbox.Withdraw(ctx, d, customerID, keys)
}

// WithdrawMethodNotice follows an accepted replacement, without asserting that
// any remaining outstanding balance has been paid.
func WithdrawMethodNotice(ctx context.Context, d *db.DB, customerID, subscriptionID uuid.UUID) error {
	return notificationinbox.Withdraw(ctx, d, customerID, []string{subscriptionIssue(subscriptionID, "payment_method_update_required")})
}

// WithdrawInvoicePaymentNotices follows settled payment for this exact invoice.
func WithdrawInvoicePaymentNotices(ctx context.Context, d *db.DB, customerID, invoiceID uuid.UUID) error {
	keys := make([]string, 0, len(notificationinbox.PaymentIssueKinds()))
	for _, kind := range notificationinbox.PaymentIssueKinds() {
		keys = append(keys, invoiceIssue(invoiceID, kind))
	}
	return notificationinbox.Withdraw(ctx, d, customerID, keys)
}
