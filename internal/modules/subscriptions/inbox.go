package subscriptions

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/entitlements"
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
// was recorded since its period began. It also resolves open access-renewal
// notices (access_renewal_required and access_renewal_reminder) across the
// restored products (including live add-on items, one-off purchases, and
// sibling products sharing the same tier_group). Selected from billing rows
// and facts, never the inbox.
func resolveRestored(ctx context.Context, d *db.DB, n *models.NotificationEvent) error {
	if n.EventType == models.NotificationOneOffPurchaseCompleted {
		return resolvePurchaseRenewalNotices(ctx, d, n)
	}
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
	productIDs, err := q.ListSubscriptionRenewalNoticeProducts(ctx, gen.ListSubscriptionRenewalNoticeProductsParams{
		MerchantID:     mid.UUID(),
		SubscriptionID: subscriptionID,
	})
	if err != nil {
		return err
	}
	refs, err := openRenewalNoticeRefs(ctx, q, n.CustomerID, productIDs)
	if err != nil {
		return err
	}
	if renewal {
		lapsed, err := q.SubscriptionEndedNotificationExistsSince(ctx, gen.SubscriptionEndedNotificationExistsSinceParams{MerchantID: mid.UUID(), CustomerID: n.CustomerID,
			ProductID: billing.ProductID(sub.ProductID).String(), Since: *n.Data.PeriodStartsAt})
		if err != nil {
			return err
		}
		if !lapsed {
			return notificationinbox.Resolve(ctx, q, n.CustomerID, n.CreatedAt, refs...)
		}
	}
	policy, err := entitlements.LoadDunningAccessPolicy(ctx, d)
	if err != nil {
		return err
	}
	ids, err := q.ListRestoredProductSubscriptions(ctx, gen.ListRestoredProductSubscriptionsParams{
		MerchantID:           mid.UUID(),
		CustomerID:           n.CustomerID,
		SubscriptionID:       subscriptionID,
		AtTime:               db.BusinessTimeOf(q, n.CreatedAt),
		SuspendDuringDunning: policy.SuspendDuringDunning,
		SuspendWhenHeld:      policy.SuspendWhenHeld,
	})
	if err != nil {
		return err
	}
	for _, id := range ids {
		if id != subscriptionID || renewal {
			refs = append(refs, notice.Subscription(id, noticeEnded))
		}
	}
	return notificationinbox.Resolve(ctx, q, n.CustomerID, n.CreatedAt, refs...)
}

func resolvePurchaseRenewalNotices(ctx context.Context, d *db.DB, n *models.NotificationEvent) error {
	var invoiceID, paymentID, productID *uuid.UUID
	if !n.Data.InvoiceID.IsZero() {
		id := n.Data.InvoiceID.UUID()
		invoiceID = &id
	}
	if !n.Data.PaymentID.IsZero() {
		id := n.Data.PaymentID.UUID()
		paymentID = &id
	}
	if !n.Data.ProductID.IsZero() {
		id := n.Data.ProductID.UUID()
		productID = &id
	}
	if invoiceID == nil && paymentID == nil && productID == nil {
		return nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	q := d.Gen(ctx)
	productIDs, err := q.ListPurchaseRenewalNoticeProducts(ctx, gen.ListPurchaseRenewalNoticeProductsParams{
		MerchantID: mid.UUID(),
		CustomerID: n.CustomerID,
		InvoiceID:  invoiceID,
		PaymentID:  paymentID,
		ProductID:  productID,
	})
	if err != nil {
		return err
	}
	return resolveRenewalNoticesForProducts(ctx, q, n.CustomerID, n.CreatedAt, productIDs)
}

func openRenewalNoticeRefs(ctx context.Context, q *gen.Queries, customerID uuid.UUID, productIDs []uuid.UUID) ([]notice.Ref, error) {
	var refs []notice.Ref
	for _, pid := range productIDs {
		for _, kind := range []string{notice.AccessRenewalRequired, notice.AccessRenewalReminder} {
			ref := notice.Product(pid, kind)
			open, err := notificationinbox.Open(ctx, q, customerID, ref)
			if err != nil {
				return nil, err
			}
			if open {
				refs = append(refs, ref)
			}
		}
	}
	return refs, nil
}

func resolveRenewalNoticesForProducts(ctx context.Context, q *gen.Queries, customerID uuid.UUID, at time.Time, productIDs []uuid.UUID) error {
	if len(productIDs) == 0 {
		return nil
	}
	refs, err := openRenewalNoticeRefs(ctx, q, customerID, productIDs)
	if err != nil || len(refs) == 0 {
		return err
	}
	return notificationinbox.Resolve(ctx, q, customerID, at, refs...)
}

func inDunningStatus(s models.SubscriptionStatus) bool {
	return s == models.StatusPastDue
}

// clearedNotices are the notices sub's change clears, of only the kinds that
// state could have published. A renewal paid or ended out of dunning clears
// its payment notice and any ask for a card made in its case; back to active,
// its access-ended notice too, as does an ended one restored. A card accepted
// out of awaiting_method clears the ask. A live subscription canceled clears
// an open ask for a card (cardAsked).
func clearedNotices(sub *models.Subscription, from models.SubscriptionStatus, fromDunning models.DunningState, cardAsked bool) []notice.Ref {
	to := sub.Status
	var kinds []string
	unpaid := inDunningStatus(from)
	canceling := to == models.StatusEnded || (sub.CancelAtPeriodEnd && !sub.LoadedCancelAtPeriodEnd())
	switch {
	case from == to && fromDunning == dunningStateOf(sub) && !canceling:
	case to == models.StatusActive || to == models.StatusEnded:
		if unpaid {
			kinds = append(kinds, noticeFailed, noticeCard)
		} else if canceling && cardAsked {
			kinds = append(kinds, noticeCard)
		}
		if to == models.StatusActive && !sub.CancelAtPeriodEnd && (unpaid || from == models.StatusEnded) {
			kinds = append(kinds, noticeEnded)
		}
	case from == models.StatusPastDue && fromDunning == models.DunningStateAwaitingMethod && to == models.StatusPastDue && !sub.IsAwaitingMethod():
		kinds = append(kinds, noticeCard)
	}
	refs := make([]notice.Ref, len(kinds))
	for i, kind := range kinds {
		refs[i] = notice.Subscription(sub.ID, kind)
	}
	return refs
}

func dunningStateOf(sub *models.Subscription) models.DunningState {
	if sub == nil || sub.DunningState == nil {
		return ""
	}
	return *sub.DunningState
}

// subscriptionNoticesCleared is clearedNotices of sub's unsaved change.
func subscriptionNoticesCleared(ctx context.Context, d *db.DB, sub *models.Subscription) ([]notice.Ref, error) {
	from, fromDunning := sub.LoadedStatus(), sub.LoadedDunningState()
	canceling := sub.CancelAtPeriodEnd && !sub.LoadedCancelAtPeriodEnd()
	if from == sub.Status && fromDunning == dunningStateOf(sub) && !canceling {
		return nil, nil
	}
	asked := false
	if (sub.Status == models.StatusEnded || canceling) && from == models.StatusActive {
		var err error
		if asked, err = notificationinbox.Open(ctx, d.Gen(ctx), sub.CustomerID, notice.Subscription(sub.ID, noticeCard)); err != nil {
			return nil, err
		}
	}
	return clearedNotices(sub, from, fromDunning, asked), nil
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
