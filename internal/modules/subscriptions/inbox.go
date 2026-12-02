package subscriptions

import (
	"context"
	"time"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/lifecycle"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/notice"
	"github.com/open-rails/openrails/internal/notificationinbox"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// The kinds a subscription's notices take: payment issues are keyed to the
// subscription only as a failed payment or an ask for a card.
const (
	noticeFailed = notice.PaymentFailed
	noticeCard   = notice.UpdateMethod
	noticeEnded  = notice.AccessEnded
)

// resolveRestored resolves, when n restores a product, the access-ended
// notices of the customer's subscriptions to it whose access is live again:
// a new subscription's older ones, and a renewal's own and older ones when
// an access end was recorded since its period began. Selected from billing
// rows and facts, never the inbox.
func resolveRestored(ctx context.Context, d *db.DB, n *models.NotificationEvent) error {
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
	refs := make([]notice.Ref, 0, len(ids))
	for _, id := range ids {
		if id != subscriptionID || n.EventType == models.NotificationPremiumRenewed {
			refs = append(refs, notice.Subscription(id, noticeEnded))
		}
	}
	return notificationinbox.Resolve(ctx, q, n.CustomerID, n.CreatedAt, refs...)
}

func inDunningStatus(s models.SubscriptionStatus) bool {
	return s == models.StatusPastDue || s == models.StatusAwaitingMethod
}

// clearedNotices are the notices sub's change from status from clears, of
// only the kinds that state could have published. A renewal paid or ended out
// of dunning or unverified clears its payment notice and any ask for a card
// made in its case; back to active, its access-ended notice too, as does a
// canceled one restored. A card accepted out of awaiting_method clears the
// ask. A move into unverified clears nothing: it is no evidence. A live
// subscription canceled clears an ask for a card made in its period
// (cardAsked).
func clearedNotices(sub *models.Subscription, from models.SubscriptionStatus, cardAsked bool) []notice.Ref {
	to := sub.Status
	var kinds []string
	unpaid := inDunningStatus(from) || from == models.StatusUnverified
	switch {
	case from == to:
	case to == models.StatusActive || to == models.StatusCanceled:
		if unpaid {
			kinds = append(kinds, noticeFailed, noticeCard)
		} else if to == models.StatusCanceled && cardAsked {
			kinds = append(kinds, noticeCard)
		}
		if to == models.StatusActive && (unpaid || from == models.StatusCanceled) {
			kinds = append(kinds, noticeEnded)
		}
	case from == models.StatusAwaitingMethod && to == models.StatusPastDue:
		kinds = append(kinds, noticeCard)
	}
	refs := make([]notice.Ref, len(kinds))
	for i, kind := range kinds {
		refs[i] = notice.Subscription(sub.ID, kind)
	}
	return refs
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
func subscriptionNoticesCleared(ctx context.Context, d *db.DB, sub *models.Subscription) ([]notice.Ref, error) {
	from := sub.LoadedStatus()
	if from == sub.Status {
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

// ResolveMethodNotice follows a card accepted for sub at, without asserting
// that any remaining outstanding balance has been paid. One out of
// awaiting_method had its ask resolved by that change and one in dunning has
// it resolved when it leaves; one out of dunning resolves an ask made in its
// period.
func ResolveMethodNotice(ctx context.Context, d *db.DB, sub *models.Subscription, at time.Time) error {
	if !sub.Status.Live() || inDunningStatus(sub.Status) {
		return nil
	}
	asked, err := cardAsked(ctx, d, sub)
	if err != nil || !asked {
		return err
	}
	return notificationinbox.Resolve(ctx, d.Gen(ctx), sub.CustomerID, at, notice.Subscription(sub.ID, noticeCard))
}

// ResolveInvoicePaymentNotices follows settled payment for this exact
// invoice; before is the invoice as it stood before it settled.
func ResolveInvoicePaymentNotices(ctx context.Context, d *db.DB, before gen.BillingInvoice) error {
	return notificationinbox.ResolveInvoice(ctx, d, before)
}
