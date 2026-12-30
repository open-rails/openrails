// Package notice maps a merchant's billing facts to the customer notices they
// make. A notice is told under a deterministic key: one-time ones (a receipt)
// under their fact's, ongoing ones (a payment issue, an access end) under
// their subscription's or invoice's, where a notice_updated fact replaces the
// content and a notice_resolved fact withdraws it. Each fact is delivered by
// its own job (openrails.customer_notice), queued with it; its sequence is the
// fact's recorded_at, strictly increasing per merchant in commit order.
package notice

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
)

// The facts of an ongoing notice's new content and of its resolution. Neither
// sends an email.
const (
	Updated  = "notice_updated"
	Resolved = "notice_resolved"
)

// IsNoticeFact reports whether eventType is a notice's update or resolution.
func IsNoticeFact(eventType string) bool { return eventType == Updated || eventType == Resolved }

// JobKind delivers one fact to its merchant's notice destination.
const JobKind = "openrails.customer_notice"

// Attempts bounds the tries a direct send spends. Anything else a notice
// waits for (its destination, the merchant's configuration, the database or
// the directory) holds it without spending them.
const Attempts = 10

// Args is one fact's delivery, one per fact: its event id in its merchant's
// log, whether the merchant's writes were readonly when it was recorded, and
// whether the fact moved real money then (livemode: false for a fact on a
// test PSP, as Stripe marks a test event). A customer's erasure (EventID its
// customer.erased fact) names in Erased the keys of the notices its
// customer's facts made, which it withdraws.
type Args struct {
	MerchantID uuid.UUID `json:"merchant_id"`
	EventID    string    `json:"event_id"`
	ReadOnly   bool      `json:"readonly,omitempty"`
	Livemode   bool      `json:"livemode"`
	Erased     []string  `json:"erased,omitempty"`
}

func (Args) Kind() string { return JobKind }

// InsertOpts makes one job per fact, completed ones included.
func (Args) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: "billing", MaxAttempts: Attempts, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{
		rivertype.JobStateAvailable, rivertype.JobStateCompleted, rivertype.JobStatePending,
		rivertype.JobStateRetryable, rivertype.JobStateRunning, rivertype.JobStateScheduled}}}
}

// OneTimeFact reports whether a fact of eventType that changes no ongoing
// notice (Of) tells once: every fact but a notice's update or resolution.
func OneTimeFact(eventType string, changesNotice bool) bool {
	return !changesNotice && !IsNoticeFact(eventType)
}

// Change is what one fact does to one notice.
type Change struct {
	// Key is the notice's deterministic id at its destination.
	Key string
	// Kind is the notice's kind: its first fact's event type.
	Kind      string
	Withdrawn bool
}

// ID is the notice keyed key of merchant as a destination knows it: one
// destination may take many merchants' notices.
func ID(merchant uuid.UUID, key string) string { return merchant.String() + ":" + key }

// Ongoing reports whether c's notice is state under its subscription's or
// invoice's key, which later facts update or withdraw.
func (c Change) Ongoing() bool { return !strings.HasPrefix(c.Key, eventPrefix) }

const eventPrefix = "event:"

// OneTime is the notice a fact of eventType, logged as eventID (ntf_<id>),
// tells once under its own key.
func OneTime(eventType, eventID string) Change {
	return Change{Key: eventPrefix + strings.TrimPrefix(eventID, "ntf_"), Kind: eventType}
}

// The kinds a subscription's, invoice's, or product's ongoing notices take.
const (
	PaymentFailed         = "payment_method_failed"
	UpdateMethod          = "payment_method_update_required"
	AuthenticationNeeded  = "payment_authentication_required"
	CollectionStopped     = "invoice_collection_stopped"
	AccessEnded           = "subscription_ended"
	AccessRenewalRequired = "access_renewal_required"
	AccessRenewalReminder = "access_renewal_reminder"
)

const (
	subscriptionRenewed   = "subscription_renewed"
	checkoutSource        = "customer_checkout"
	subscriptionChangeSrc = "customer_subscription_change"
)

// PaymentIssueKinds are the actionable billing kinds a notice tells.
func PaymentIssueKinds() []string {
	return []string{PaymentFailed, UpdateMethod, AuthenticationNeeded, CollectionStopped}
}

func IsPaymentIssue(kind string) bool { return slices.Contains(PaymentIssueKinds(), kind) }

// SubscriptionKey is the notice of kind about a subscription.
func SubscriptionKey(id uuid.UUID, kind string) string {
	return "subscription:" + id.String() + ":" + kind
}

// InvoiceKey is the notice of kind about an invoice.
func InvoiceKey(id uuid.UUID, kind string) string { return "invoice:" + id.String() + ":" + kind }

// AccessRenewalKey is the notice of kind, an access renewal's or its
// reminder's, about product under its fact's noticeID (without the ntf_
// prefix). Each recorded offer or reminder has its own key so a destination
// always emails it, while its notice_resolved fact names the same noticeID to
// withdraw it.
func AccessRenewalKey(product uuid.UUID, kind, noticeID string) string {
	return "product:" + product.String() + ":" + kind + ":" + noticeID
}

// Of is the change a fact of eventType with data, logged as eventID
// (ntf_<id>), makes to an ongoing notice; false when it changes none, a fact
// that tells once included (OneTime). Payment issues a customer met in
// checkout or a plan change, where the page told them, and endings that ended
// no access change none; an applied downgrade is told on its own, never
// updated or resolved.
func Of(eventType string, data models.NotificationData, eventID string) (Change, bool) {
	kind := eventType
	switch eventType {
	case Resolved:
		key, ok := subjectKey(data, data.NoticeKind, data.NoticeID)
		return Change{Key: key, Kind: data.NoticeKind, Withdrawn: true}, ok
	case Updated:
		kind = data.NoticeKind
	}
	switch {
	case IsPaymentIssue(kind):
		if data.Source == checkoutSource || data.Source == subscriptionChangeSrc {
			return Change{}, false
		}
	case kind == AccessEnded:
		if !data.AccessEnded {
			return Change{}, false
		}
	case kind == AccessRenewalRequired || kind == AccessRenewalReminder:
		// Its product and fact id key it.
	case kind == subscriptionRenewed && eventType != Updated:
		if !data.DowngradeApplied {
			return Change{}, false
		}
		return OneTime(kind, eventID), true
	default:
		return Change{}, false
	}
	noticeID := data.NoticeID
	if !IsNoticeFact(eventType) {
		if (kind == AccessRenewalRequired || kind == AccessRenewalReminder) && data.EndedAt == nil {
			return OneTime(kind, eventID), true
		}
		noticeID = strings.TrimPrefix(eventID, "ntf_")
	}
	if key, ok := subjectKey(data, kind, noticeID); ok {
		return Change{Key: key, Kind: kind}, true
	}
	if eventType == Updated {
		return Change{}, false
	}
	return OneTime(kind, eventID), true
}

// Told is the change a fact of eventType with data, logged as eventID, makes
// to the notice it tells: an ongoing notice's (Of), else its own one-time
// notice; false for a notice's update or resolution that changes none.
func Told(eventType string, data models.NotificationData, eventID string) (Change, bool) {
	if c, ok := Of(eventType, data, eventID); ok {
		return c, true
	}
	if IsNoticeFact(eventType) {
		return Change{}, false
	}
	return OneTime(eventType, eventID), true
}

// subjectKey is the notice of kind about the subscription, invoice, or product
// data names. For access-renewal notices, noticeID is the fact id (without
// ntf_) of the notice being published or resolved.
func subjectKey(data models.NotificationData, kind, noticeID string) (string, bool) {
	switch {
	case kind == "":
		return "", false
	case !data.SubscriptionID.IsZero():
		return SubscriptionKey(data.SubscriptionID.UUID(), kind), true
	case !data.InvoiceID.IsZero():
		return InvoiceKey(data.InvoiceID.UUID(), kind), true
	case (kind == AccessRenewalRequired || kind == AccessRenewalReminder) && !data.ProductID.IsZero() && noticeID != "":
		return AccessRenewalKey(data.ProductID.UUID(), kind, noticeID), true
	}
	return "", false
}

// Ref names one notice: its kind about a subscription, an invoice, or
// product's access ending at EndsAt under NoticeID.
type Ref struct {
	Subscription uuid.UUID
	Invoice      uuid.UUID
	Product      uuid.UUID
	EndsAt       time.Time
	NoticeID     string
	Kind         string
}

// Subscription is the notice of kind about subscription id.
func Subscription(id uuid.UUID, kind string) Ref { return Ref{Subscription: id, Kind: kind} }

// Invoice is the notice of kind about invoice id.
func Invoice(id uuid.UUID, kind string) Ref { return Ref{Invoice: id, Kind: kind} }

// AccessRenewal is the notice of kind about product's access ending at endsAt,
// identified by noticeID (its fact id without the ntf_ prefix).
func AccessRenewal(product uuid.UUID, kind string, endsAt time.Time, noticeID string) Ref {
	return Ref{Product: product, EndsAt: endsAt, NoticeID: noticeID, Kind: kind}
}

// Key is the notice's id at its destination.
func (r Ref) Key() string {
	switch {
	case r.Subscription != uuid.Nil:
		return SubscriptionKey(r.Subscription, r.Kind)
	case r.Product != uuid.Nil:
		return AccessRenewalKey(r.Product, r.Kind, r.NoticeID)
	}
	return InvoiceKey(r.Invoice, r.Kind)
}

// Data is what a notice_resolved fact of r carries.
func (r Ref) Data() models.NotificationData {
	data := models.NotificationData{
		NoticeKind:     r.Kind,
		NoticeID:       r.NoticeID,
		SubscriptionID: billing.SubscriptionID(r.Subscription),
		InvoiceID:      billing.InvoiceID(r.Invoice),
	}
	if r.Product != uuid.Nil {
		data.ProductID, data.EndedAt = billing.ProductID(r.Product), &r.EndsAt
	}
	return data
}

// Delivery is what the notice job knows of the notice it hands its
// merchant's publisher, beyond the notice itself: its fact ID (for the
// endpoint circuit probe) and the customer's issuer (for destination routing).
type Delivery struct {
	// EventID is the fact's (ntf_<id>).
	EventID string
	// Issuer is the customer's issuer, "" for the host's own users.
	Issuer string
	// Send is whether this fact triggers a direct customer email (as opposed to
	// an inbox-only update or a fact suppressed by default/merchant settings).
	Send bool
}

type deliveryKey struct{}

// WithDelivery carries d to the publisher ctx is given to.
func WithDelivery(ctx context.Context, d Delivery) context.Context {
	return context.WithValue(ctx, deliveryKey{}, d)
}

// DeliveryOf is what the notice job carried on ctx; false outside one.
func DeliveryOf(ctx context.Context) (Delivery, bool) {
	d, ok := ctx.Value(deliveryKey{}).(Delivery)
	return d, ok
}
