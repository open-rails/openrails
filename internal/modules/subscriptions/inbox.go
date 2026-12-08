package subscriptions

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/notice"
	"github.com/open-rails/openrails/internal/notificationinbox"
)

// The kinds a subscription's notices take: payment issues are keyed to the
// subscription only as a failed payment or an ask for a card.
const (
	noticeFailed = notice.PaymentFailed
	noticeCard   = notice.UpdateMethod
	noticeEnded  = notice.AccessEnded
)

// resolveRestored resolves, when n restores a product, the access-ended
// notices of the customer's subscriptions to it whose access is live again
// on the business clock, which places access: a new subscription's older
// ones, and a renewal's own and older ones when an access end of its product
// was recorded since its period began. Selected from billing rows and facts,
// never the inbox.
func resolveRestored(ctx context.Context, d *db.DB, n *models.NotificationEvent) error {
	renewal := n.EventType == models.NotificationSubscriptionRenewed
	switch {
	case n.Data.SubscriptionID.IsZero(), renewal && n.Data.PeriodStartsAt == nil:
		return nil
	case !renewal && n.EventType != models.NotificationSubscriptionStarted:
		return nil
	}
	subscriptionID := n.Data.SubscriptionID.UUID()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	q := d.Gen(ctx)
	sub, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{ID: subscriptionID, MerchantID: mid.UUID()})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil || sub.CustomerID != n.CustomerID || sub.Status != string(models.StatusActive) || sub.CancelAtPeriodEnd {
		return err
	}
	if renewal {
		lapsed, err := q.SubscriptionEndedNotificationExistsSince(ctx, gen.SubscriptionEndedNotificationExistsSinceParams{MerchantID: mid.UUID(), CustomerID: n.CustomerID,
			ProductID: billing.ProductID(sub.ProductID).String(), Since: *n.Data.PeriodStartsAt})
		if err != nil || !lapsed {
			return err
		}
	}
	ids, err := q.ListRestoredProductSubscriptions(ctx, gen.ListRestoredProductSubscriptionsParams{MerchantID: mid.UUID(), CustomerID: n.CustomerID, SubscriptionID: subscriptionID,
		AtTime: db.BusinessTimeOf(q, n.CreatedAt)})
	if err != nil {
		return err
	}
	refs := make([]notice.Ref, 0, len(ids))
	for _, id := range ids {
		if id != subscriptionID || renewal {
			refs = append(refs, notice.Subscription(id, noticeEnded))
		}
	}
	return notificationinbox.Resolve(ctx, q, n.CustomerID, n.CreatedAt, refs...)
}

func inDunningStatus(s models.SubscriptionStatus) bool {
	return s == models.StatusPastDue
}

// clearedNotices are the notices sub's change clears, of only the kinds that
// state could have published. A renewal paid or ended out of dunning or
// unverified clears its payment notice and any ask for a card made in its
// case; back to active (verified), its access-ended notice too, as does an
// ended one restored. A card accepted out of awaiting_method clears the ask.
// A move into unverified clears nothing: it is no evidence. A live
// subscription canceled clears an open ask for a card (cardAsked).
func clearedNotices(sub *models.Subscription, from models.SubscriptionStatus, fromSub models.SubscriptionSubStatus, fromSync models.SyncStatus, cardAsked bool) []notice.Ref {
	to := sub.Status
	toSync := sub.SyncStatus
	if toSync == "" {
		toSync = models.SyncStatusVerified
	}
	if toSync != models.SyncStatusVerified && to != models.StatusEnded {
		return nil // moving into unverified/unconfirmed clears nothing
	}
	var kinds []string
	unpaid := inDunningStatus(from) || (fromSync != "" && fromSync != models.SyncStatusVerified)
	canceling := to == models.StatusEnded || (sub.CancelAtPeriodEnd && !sub.LoadedCancelAtPeriodEnd())
	switch {
	case from == to && fromSub == subStatusOf(sub) && fromSync == toSync && !canceling:
	case to == models.StatusActive || to == models.StatusEnded:
		if unpaid {
			kinds = append(kinds, noticeFailed, noticeCard)
		} else if canceling && cardAsked {
			kinds = append(kinds, noticeCard)
		}
		if to == models.StatusActive && !sub.CancelAtPeriodEnd && (unpaid || from == models.StatusEnded) {
			kinds = append(kinds, noticeEnded)
		}
	case from == models.StatusPastDue && fromSub == models.SubStatusAwaitingMethod && to == models.StatusPastDue && !sub.IsAwaitingMethod():
		kinds = append(kinds, noticeCard)
	}
	refs := make([]notice.Ref, len(kinds))
	for i, kind := range kinds {
		refs[i] = notice.Subscription(sub.ID, kind)
	}
	return refs
}

func subStatusOf(sub *models.Subscription) models.SubscriptionSubStatus {
	if sub == nil || sub.SubStatus == nil {
		return ""
	}
	return *sub.SubStatus
}

// subscriptionNoticesCleared is clearedNotices of sub's unsaved change.
func subscriptionNoticesCleared(ctx context.Context, d *db.DB, sub *models.Subscription) ([]notice.Ref, error) {
	from, fromSub, fromSync := sub.LoadedStatus(), sub.LoadedSubStatus(), sub.LoadedSyncStatus()
	toSync := sub.SyncStatus
	if toSync == "" {
		toSync = models.SyncStatusVerified
	}
	canceling := sub.CancelAtPeriodEnd && !sub.LoadedCancelAtPeriodEnd()
	if from == sub.Status && fromSub == subStatusOf(sub) && fromSync == toSync && !canceling {
		return nil, nil
	}
	asked := false
	if (sub.Status == models.StatusEnded || canceling) && from == models.StatusActive {
		var err error
		if asked, err = notificationinbox.Open(ctx, d.Gen(ctx), sub.CustomerID, notice.Subscription(sub.ID, noticeCard)); err != nil {
			return nil, err
		}
	}
	return clearedNotices(sub, from, fromSub, fromSync, asked), nil
}

// ResolveMethodNotice follows a card accepted for sub at, without asserting
// that any remaining outstanding balance has been paid. One out of
// awaiting_method had its ask resolved by that change and one in dunning has
// it resolved when it leaves; one out of dunning resolves an open ask for a
// card, and records nothing when none is open.
func ResolveMethodNotice(ctx context.Context, d *db.DB, sub *models.Subscription, at time.Time) error {
	if !sub.Status.Live() || inDunningStatus(sub.Status) {
		return nil
	}
	ref := notice.Subscription(sub.ID, noticeCard)
	open, err := notificationinbox.Open(ctx, d.Gen(ctx), sub.CustomerID, ref)
	if err != nil || !open {
		return err
	}
	return notificationinbox.Resolve(ctx, d.Gen(ctx), sub.CustomerID, at, ref)
}

// ResolveInvoicePaymentNotices follows settled payment for this exact
// invoice; before is the invoice as it stood before it settled.
func ResolveInvoicePaymentNotices(ctx context.Context, d *db.DB, before gen.BillingInvoice) error {
	return notificationinbox.ResolveInvoice(ctx, d, before)
}
