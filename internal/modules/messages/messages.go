// Package messages tells customers their billing facts. Each fact (a
// notification event) queues its notice job in the transaction that records
// it (billingfact.Record); the job decides whether the fact is told, writes
// its message.Message and delivers it to the merchant's notice destination:
// published, naming the customer by id only, to the merchant document's
// endpoint or the embedded host's notify.Publisher, whose receiver holds the
// customer's contact; or sent by the built-in notifier (Direct), which greets
// the customer and sends through the deployment's sender (Deps.Email) to the
// address its contact directory holds. OpenRails keeps no record of what it
// told.
package messages

import (
	"log/slog"
	"slices"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/open-rails/helpers/message"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/abusestate"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/identity"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/notice"
	"github.com/open-rails/openrails/internal/notificationinbox"
)

const (
	// RateCap is how many messages one customer is sent per RateWindow;
	// more wait for the next window.
	RateCap    = 10
	RateWindow = time.Hour
	// MaxWait bounds how long a message waits out the cap or a failing
	// sender, from its fact's recording: one older is dropped.
	MaxWait = 48 * time.Hour
)

// defaults is whether each event type sends a message until the merchant
// says otherwise; byDefault refines some of them by the fact.
var defaults = map[models.NotificationEventType]bool{
	models.NotificationOneOffPurchaseCompleted:       true,
	models.NotificationRefundCompleted:               true,
	models.NotificationSubscriptionStarted:           true,
	models.NotificationPaymentMethodFailed:           true,
	models.NotificationPaymentAuthenticationRequired: true,
	models.NotificationPaymentMethodUpdateRequired:   true,
	models.NotificationSubscriptionCanceled:          true,
	models.NotificationInvoiceCollectionStopped:      true,
	models.NotificationSubscriptionRepriceScheduled:  true,
	models.NotificationDuplicateBillingResolved:      true,

	models.NotificationSubscriptionRenewed:             false,
	models.NotificationSubscriptionRenewalUpcoming:     false,
	models.NotificationSubscriptionEnded:               false,
	models.NotificationPaymentMethodAutoUpdated:        false,
	models.NotificationAccountDelinquent:               false,
	models.NotificationAccountDelinquencyClosed:        false,
	models.NotificationUsageCharged:                    false,
	models.NotificationBalanceLow:                      false,
	models.NotificationBalanceDepleted:                 false,
	models.NotificationReceivableHigh:                  false,
	models.NotificationInvoiceDue:                      false,
	models.NotificationInvoiceOverdue:                  false,
	models.NotificationSubscriptionPlanChangeScheduled: false,
	models.NotificationSubscriptionChanged:             false,
	models.NotificationAgreementRevoked:                false,
}

// Known reports whether eventType is a notification event type a message
// can be about.
func Known(eventType string) bool {
	_, ok := defaults[models.NotificationEventType(eventType)]
	return ok
}

// EventTypes are the event types messages can be about, in order.
func EventTypes() []string {
	out := make([]string, 0, len(defaults))
	for t := range defaults {
		out = append(out, string(t))
	}
	slices.Sort(out)
	return out
}

// confirmedEndings are the reasons whose subscription_ended sends an email by
// default: the customer's cancellation, failed payments', staff's or an access
// end (including a lapsed or provider-absent subscription). An ending caused by
// a refund, a chargeback or a provider-side cancel sends none by default.
var confirmedEndings = []subscriptions.SubscriptionEndReason{
	subscriptions.SubscriptionEndReasonUserCancel, subscriptions.SubscriptionEndReasonAdmin,
	subscriptions.SubscriptionEndReasonExpired, subscriptions.SubscriptionEndReasonNonRecoverable,
	subscriptions.SubscriptionEndReasonAccessEnded,
}

// checkoutSources are the payment issues a customer meets in checkout,
// where the page told them already; they tell none.
var checkoutSources = []string{"customer_checkout", "customer_subscription_change"}

// byDefault is whether a fact of eventType with data sends its message when
// the merchant does not say.
func byDefault(eventType string, data models.NotificationData) bool {
	kind := models.NotificationEventType(eventType)
	switch {
	case kind == models.NotificationSubscriptionEnded:
		return slices.Contains(confirmedEndings, subscriptions.SubscriptionEndReason(data.Reason))
	case kind == models.NotificationSubscriptionRenewalUpcoming:
		return data.Reason == subscriptions.RenewalReminderReasonAnnual
	case notice.IsPaymentIssue(eventType) && slices.Contains(checkoutSources, data.Source):
		return false
	case kind == models.NotificationPaymentMethodFailed && data.RecoveryAction == billing.NotificationRecoveryResubscribe:
		// The failure that ended a subscription: its ending confirms it.
		return false
	}
	return defaults[kind]
}

// Enabled reports whether s sends the message of a fact of eventType with
// data direct: the merchant's enabled, else the default.
func Enabled(s billing.MessageSettings, eventType string, data models.NotificationData) bool {
	return Published(s, eventType, data, false)
}

// Published reports whether s publishes the notice of a fact of eventType
// with data: the merchant's enabled, else the default, which publishes every
// fact that changes an ongoing notice (notice.Of: changesNotice) as well.
func Published(s billing.MessageSettings, eventType string, data models.NotificationData, changesNotice bool) bool {
	if e, ok := s.Events[eventType]; ok && e.Enabled != nil {
		return *e.Enabled
	}
	return changesNotice || byDefault(eventType, data)
}

// Service tells customers their billing facts.
type Service struct {
	DB *db.DB
	// Email is the direct destination's sender; nil sends nothing.
	Email message.Sender
	// Destinations are the merchants' publishing destinations; a merchant
	// without one is sent direct.
	Destinations *notificationinbox.Channels
	// Recipients is where the built-in notifier reaches customers: the
	// host's directory (Deps.Contacts), then its own contacts.
	Recipients identity.Notifier
	Profiles   *merchantconfig.Store
	// Abuse counts each customer's messages against RateCap.
	Abuse *abusestate.Store
	Clock clockwork.Clock
	Log   *slog.Logger
}
