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

// publishInbox publishes n's notice with its content now, in tx.
func publishInbox(ctx context.Context, d *db.DB, tx pgx.Tx, n *models.NotificationEvent) error {
	if d.Notifications() == nil {
		return nil
	}
	if n.EventType == models.NotificationPremiumStarted && !n.Data.SubscriptionID.IsZero() {
		if err := withdrawRestoredSubscriptions(ctx, d, n.CustomerID, n.Data.SubscriptionID.UUID(), n.CreatedAt); err != nil {
			return err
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
	in := notify.Publication{RecipientID: recipient.ID, ID: key, Kind: string(n.EventType), Data: data, CreatedAt: n.CreatedAt,
		ActionRequested: billing.CustomerNotificationActionRequested(string(n.EventType))}
	return channel.Sink.Publish(ctx, []notify.Publication{in}, tx)
}

// A new subscription may restore the product older ones lost: their
// access-ended notices go. Selected from billing rows, never the inbox.
func withdrawRestoredSubscriptions(ctx context.Context, d *db.DB, customerID, subscriptionID uuid.UUID, at time.Time) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	active, err := d.Gen(ctx).ActiveCustomerSubscriptionExists(ctx, gen.ActiveCustomerSubscriptionExistsParams{MerchantID: mid.UUID(), CustomerID: customerID, SubscriptionID: subscriptionID})
	if err != nil || !active {
		return err
	}
	ids, err := d.Gen(ctx).ListRestoredProductSubscriptions(ctx, gen.ListRestoredProductSubscriptionsParams{MerchantID: mid.UUID(), CustomerID: customerID, SubscriptionID: subscriptionID, AtTime: at})
	if err != nil {
		return err
	}
	keys := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != subscriptionID {
			keys = append(keys, subscriptionIssue(id, string(models.NotificationPremiumEnded)))
		}
	}
	return notificationinbox.Withdraw(ctx, d, customerID, keys)
}

func inDunningStatus(s models.SubscriptionStatus) bool {
	return s == models.StatusPastDue || s == models.StatusAwaitingMethod
}

// clearedNotices are the keys of the notices whose state a subscription's
// change from one status to another clears: leaving dunning clears its
// payment notices (and, back to active, its access-ended one); a
// cancellation clears an ask for a card.
func clearedNotices(id uuid.UUID, from, to models.SubscriptionStatus) []string {
	var kinds []string
	switch {
	case from == to:
	case inDunningStatus(from) && !inDunningStatus(to):
		kinds = notificationinbox.PaymentIssueKinds()
		if to == models.StatusActive {
			kinds = append(kinds, string(models.NotificationPremiumEnded))
		}
	case to == models.StatusCanceled:
		kinds = []string{string(models.NotificationPaymentMethodUpdateRequired)}
	}
	keys := make([]string, len(kinds))
	for i, kind := range kinds {
		keys[i] = subscriptionIssue(id, kind)
	}
	return keys
}

// WithdrawSubscriptionPaymentNotices follows sub's change from status from,
// once saved: paid, reinstated or ended (clearedNotices).
func WithdrawSubscriptionPaymentNotices(ctx context.Context, d *db.DB, sub *models.Subscription, from models.SubscriptionStatus) error {
	return notificationinbox.Withdraw(ctx, d, sub.CustomerID, clearedNotices(sub.ID, from, sub.Status))
}

// WithdrawMethodNotice follows an accepted replacement, without asserting that
// any remaining outstanding balance has been paid.
func WithdrawMethodNotice(ctx context.Context, d *db.DB, customerID, subscriptionID uuid.UUID) error {
	return notificationinbox.Withdraw(ctx, d, customerID, []string{subscriptionIssue(subscriptionID, string(models.NotificationPaymentMethodUpdateRequired))})
}

// WithdrawInvoicePaymentNotices follows settled payment for this exact
// invoice; before is the invoice as it stood before it settled.
func WithdrawInvoicePaymentNotices(ctx context.Context, d *db.DB, before gen.BillingInvoice) error {
	return notificationinbox.WithdrawInvoice(ctx, d, before)
}
