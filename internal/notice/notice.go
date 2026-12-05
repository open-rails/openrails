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
	"github.com/open-rails/helpers/message"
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

// The kinds a subscription's or an invoice's notices take.
const (
	PaymentFailed        = "payment_method_failed"
	UpdateMethod         = "payment_method_update_required"
	AuthenticationNeeded = "payment_authentication_required"
	CollectionStopped    = "invoice_collection_stopped"
	AccessEnded          = "subscription_ended"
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
		key, ok := subjectKey(data, data.NoticeKind)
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
	case kind == subscriptionRenewed && eventType != Updated:
		if !data.DowngradeApplied {
			return Change{}, false
		}
		return OneTime(kind, eventID), true
	default:
		return Change{}, false
	}
	if key, ok := subjectKey(data, kind); ok {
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

// subjectKey is the notice of kind about the subscription or invoice data
// names.
func subjectKey(data models.NotificationData, kind string) (string, bool) {
	switch {
	case kind == "":
		return "", false
	case !data.SubscriptionID.IsZero():
		return SubscriptionKey(data.SubscriptionID.UUID(), kind), true
	case !data.InvoiceID.IsZero():
		return InvoiceKey(data.InvoiceID.UUID(), kind), true
	}
	return "", false
}

// Ref names one notice: its kind about a subscription or an invoice.
type Ref struct {
	Subscription uuid.UUID
	Invoice      uuid.UUID
	Kind         string
}

// Subscription is the notice of kind about subscription id.
func Subscription(id uuid.UUID, kind string) Ref { return Ref{Subscription: id, Kind: kind} }

// Invoice is the notice of kind about invoice id.
func Invoice(id uuid.UUID, kind string) Ref { return Ref{Invoice: id, Kind: kind} }

// Key is the notice's id at its destination.
func (r Ref) Key() string {
	if r.Subscription != uuid.Nil {
		return SubscriptionKey(r.Subscription, r.Kind)
	}
	return InvoiceKey(r.Invoice, r.Kind)
}

// Data is what a notice_resolved fact of r carries.
func (r Ref) Data() models.NotificationData {
	return models.NotificationData{NoticeKind: r.Kind, SubscriptionID: billing.SubscriptionID(r.Subscription), InvoiceID: billing.InvoiceID(r.Invoice)}
}

// Delivery is what the notice job knows of the notice it hands its
// merchant's publisher, beyond the notice itself: what a publisher that
// sends messages direct needs, and the readonly posture a publisher that
// keeps the notice's state holds it for.
type Delivery struct {
	// EventID is the fact's (ntf_<id>), a direct message's id.
	EventID string
	// Age is how long ago the fact was recorded, on the database's clock: a
	// direct message's age.
	Age time.Duration
	// Send: a direct message tells this notice: its case's first fact, of
	// an event type the merchant sends, recorded while its writes were not
	// readonly. An update, a resolution or a publication only an inbox
	// shows is not sent.
	Send bool
	// ReadOnly: the merchant's writes are readonly now; a publisher that
	// keeps the notice's state holds it, a direct one sends nothing.
	ReadOnly bool
	// From is a direct message's sender: the merchant profile's from_email.
	From *message.Address
	// Issuer is the customer's issuer, "" for the host's own users.
	Issuer string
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
