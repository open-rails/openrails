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
	"github.com/open-rails/openrails/internal/lifecycle"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/notificationinbox"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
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

// The kinds a subscription's notices take: payment issues are keyed to the
// subscription only as a failed payment or an ask for a card.
const (
	noticeFailed = string(models.NotificationPaymentMethodFailed)
	noticeCard   = string(models.NotificationPaymentMethodUpdateRequired)
	noticeEnded  = string(models.NotificationPremiumEnded)
)

// publishInbox publishes n's notice with its content now, in tx. A start or
// a renewal that restores a product withdraws the access-ended notices of
// the subscriptions that lost it.
func publishInbox(ctx context.Context, d *db.DB, tx pgx.Tx, n *models.NotificationEvent) error {
	if d.Notifications() == nil {
		return nil
	}
	if err := withdrawRestored(ctx, d, n); err != nil {
		return err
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

// withdrawRestored withdraws, when n restores a product, the access-ended
// notices of the customer's subscriptions to it whose access is live again:
// a new subscription's older ones, and a renewal's own and older ones when
// an access end was recorded since its period began. Selected from billing
// rows and facts, never the inbox.
func withdrawRestored(ctx context.Context, d *db.DB, n *models.NotificationEvent) error {
	if n.Data.SubscriptionID.IsZero() {
		return nil
	}
	subscriptionID := n.Data.SubscriptionID.UUID()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	q := d.Gen(ctx)
	switch n.EventType {
	case models.NotificationPremiumStarted:
	case models.NotificationPremiumRenewed:
		if n.Data.PeriodStartsAt == nil {
			return nil
		}
		lapsed, err := q.PremiumEndedNotificationExistsSince(ctx, gen.PremiumEndedNotificationExistsSinceParams{MerchantID: mid.UUID(), CustomerID: n.CustomerID, Since: *n.Data.PeriodStartsAt})
		if err != nil || !lapsed {
			return err
		}
	default:
		return nil
	}
	active, err := q.ActiveCustomerSubscriptionExists(ctx, gen.ActiveCustomerSubscriptionExistsParams{MerchantID: mid.UUID(), CustomerID: n.CustomerID, SubscriptionID: subscriptionID})
	if err != nil || !active {
		return err
	}
	ids, err := q.ListRestoredProductSubscriptions(ctx, gen.ListRestoredProductSubscriptionsParams{MerchantID: mid.UUID(), CustomerID: n.CustomerID, SubscriptionID: subscriptionID, AtTime: n.CreatedAt})
	if err != nil {
		return err
	}
	keys := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != subscriptionID || n.EventType == models.NotificationPremiumRenewed {
			keys = append(keys, subscriptionIssue(id, noticeEnded))
		}
	}
	return notificationinbox.Withdraw(ctx, d, n.CustomerID, keys)
}

func inDunningStatus(s models.SubscriptionStatus) bool {
	return s == models.StatusPastDue || s == models.StatusAwaitingMethod
}

// clearedNotices are the keys of the notices sub's change from status from
// clears, of only the kinds that state could have published. A renewal paid
// or ended out of dunning or unverified clears its payment notice, and the
// ask for a card one awaiting it, or one OpenRails collects, may carry; back to
// active, its access-ended notice too, as does a canceled one restored. A card
// accepted out of awaiting_method clears the ask. A move into unverified
// clears nothing: it is no evidence. A live subscription canceled clears an
// ask for a card made in its period (cardAsked).
func clearedNotices(sub *models.Subscription, from models.SubscriptionStatus, cardAsked bool) []string {
	to := sub.Status
	var kinds []string
	unpaid := inDunningStatus(from) || from == models.StatusUnverified
	switch {
	case from == to:
	case to == models.StatusActive || to == models.StatusCanceled:
		if unpaid {
			kinds = append(kinds, noticeFailed)
			if from == models.StatusAwaitingMethod || OwnerOf(sub) != lifecycle.Provider {
				kinds = append(kinds, noticeCard)
			}
		} else if to == models.StatusCanceled && cardAsked {
			kinds = append(kinds, noticeCard)
		}
		if to == models.StatusActive && (unpaid || from == models.StatusCanceled) {
			kinds = append(kinds, noticeEnded)
		}
	case from == models.StatusAwaitingMethod && to == models.StatusPastDue:
		kinds = append(kinds, noticeCard)
	}
	keys := make([]string, len(kinds))
	for i, kind := range kinds {
		keys[i] = subscriptionIssue(sub.ID, kind)
	}
	return keys
}

// cardAsked reports an update-your-card notice recorded for sub out of
// dunning in its current period (NoticeOf's id for it).
func cardAsked(ctx context.Context, d *db.DB, sub *models.Subscription) (bool, error) {
	if sub.CurrentPeriodEndsAt == nil {
		return false, nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	end := *sub.CurrentPeriodEndsAt
	id := uuidutil.DerivedV7(end, sub.ID, string(lifecycle.NoticeUpdateMethod)+":"+end.UTC().Format(time.RFC3339Nano))
	return d.Gen(ctx).NotificationFactExists(ctx, gen.NotificationFactExistsParams{MerchantID: mid.UUID(), ID: "ntf_" + id.String()})
}

// subscriptionNoticesCleared is clearedNotices of sub's unsaved change.
func subscriptionNoticesCleared(ctx context.Context, d *db.DB, sub *models.Subscription) ([]string, error) {
	from := sub.LoadedStatus()
	if d.Notifications() == nil || from == sub.Status {
		return nil, nil
	}
	asked := false
	if sub.Status == models.StatusCanceled && from == models.StatusActive {
		var err error
		if asked, err = cardAsked(ctx, d, sub); err != nil {
			return nil, err
		}
	}
	return clearedNotices(sub, from, asked), nil
}

// WithdrawSubscriptionPaymentNotices follows a subscription's saved change:
// paid, reinstated, restored or ended (clearedNotices).
func WithdrawSubscriptionPaymentNotices(ctx context.Context, d *db.DB, customerID uuid.UUID, cleared []string) error {
	return notificationinbox.Withdraw(ctx, d, customerID, cleared)
}

// WithdrawMethodNotice follows a card accepted for sub, without asserting
// that any remaining outstanding balance has been paid. One out of
// awaiting_method had its ask withdrawn by that change and one in dunning has
// it withdrawn when it leaves; one out of dunning withdraws an ask made in its
// period.
func WithdrawMethodNotice(ctx context.Context, d *db.DB, sub *models.Subscription) error {
	if d.Notifications() == nil || !sub.Status.Live() || inDunningStatus(sub.Status) {
		return nil
	}
	asked, err := cardAsked(ctx, d, sub)
	if err != nil || !asked {
		return err
	}
	return notificationinbox.Withdraw(ctx, d, sub.CustomerID, []string{subscriptionIssue(sub.ID, noticeCard)})
}

// WithdrawInvoicePaymentNotices follows settled payment for this exact
// invoice; before is the invoice as it stood before it settled.
func WithdrawInvoicePaymentNotices(ctx context.Context, d *db.DB, before gen.BillingInvoice) error {
	return notificationinbox.WithdrawInvoice(ctx, d, before)
}
