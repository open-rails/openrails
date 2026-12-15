package eventlog

import (
	"fmt"

	shared "github.com/open-rails/helpers/eventlog"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
)

// hostTypes are the types the event stream carries: every billing.HostEventType.
var hostTypes = map[string]bool{}

func init() {
	for _, t := range []billing.HostEventType{
		billing.HostEventPaymentSettled, billing.HostEventPaymentRefunded, billing.HostEventPaymentFailed,
		billing.HostEventDelinquencyGrace, billing.HostEventDelinquencyEntered, billing.HostEventDelinquencyCleared,
		billing.HostEventProductEntitlementsChanged,
		billing.HostEventInvoiceCreated, billing.HostEventInvoiceFinalized, billing.HostEventInvoicePaid, billing.HostEventInvoiceRequiresAction,
		billing.HostEventInvoicePaymentFailed, billing.HostEventInvoiceMarkedUncollectible, billing.HostEventInvoiceVoided,
		billing.HostEventSubscriptionCreated, billing.HostEventSubscriptionUpdated, billing.HostEventSubscriptionRenewed, billing.HostEventSubscriptionCanceled,
		billing.HostEventSubscriptionPastDue, billing.HostEventSubscriptionResumed, billing.HostEventSubscriptionEnded,
		billing.HostEventDisputeCreated, billing.HostEventDisputeUpdated, billing.HostEventDisputeClosed,
		billing.HostEventCustomerCreated, billing.HostEventCustomerUpdated, billing.HostEventCustomerErased,
		billing.HostEventPaymentMethodAttached, billing.HostEventPaymentMethodDetached, billing.HostEventPaymentMethodUpdated,
		billing.HostEventCreditGrantCreated, billing.HostEventCreditGrantRevoked, billing.HostEventCreditGrantExpired,
		billing.HostEventCreditNoteCreated,
		billing.HostEventCommitCreated, billing.HostEventCommitInstallmentInvoiced, billing.HostEventCommitShortfallInvoiced, billing.HostEventCommitCanceled, billing.HostEventCommitCompleted,
		billing.HostEventCheckoutSessionCreated, billing.HostEventCheckoutSessionCompleted, billing.HostEventCheckoutSessionExpired,
		billing.HostEventMandateRevoked, billing.HostEventBalanceLow, billing.HostEventBalanceDepleted, billing.HostEventReceivableHigh,
		billing.HostEventPSPStale, billing.HostEventPSPRecovered,
		billing.HostEventIncidentOpened, billing.HostEventIncidentUpdated, billing.HostEventIncidentResolved,
	} {
		hostTypes[string(t)] = true
	}
}

// notificationReplacements name the host event a customer notification type
// the stream once carried is now read as.
var notificationReplacements = map[models.NotificationEventType]billing.HostEventType{
	models.NotificationSubscriptionStarted:           billing.HostEventSubscriptionCreated,
	models.NotificationSubscriptionRenewed:           billing.HostEventSubscriptionRenewed,
	models.NotificationSubscriptionEnded:             billing.HostEventSubscriptionEnded,
	models.NotificationSubscriptionCanceled:          billing.HostEventSubscriptionCanceled,
	models.NotificationSubscriptionChanged:           billing.HostEventSubscriptionUpdated,
	models.NotificationPaymentMethodAutoUpdated:      billing.HostEventPaymentMethodUpdated,
	models.NotificationPaymentAuthenticationRequired: billing.HostEventInvoiceRequiresAction,
	models.NotificationRefundCompleted:               billing.HostEventPaymentRefunded,
	models.NotificationAccountDelinquent:             billing.HostEventDelinquencyEntered,
	models.NotificationAccountDelinquencyClosed:      billing.HostEventDelinquencyCleared,
	models.NotificationAgreementRevoked:              billing.HostEventMandateRevoked,
	models.NotificationBalanceLow:                    billing.HostEventBalanceLow,
	models.NotificationBalanceDepleted:               billing.HostEventBalanceDepleted,
	models.NotificationReceivableHigh:                billing.HostEventReceivableHigh,
}

// normalizeQuery is the shared normalization, refusing a type the stream
// never carries: a cursor filtered on it would skip every fact.
func normalizeQuery(q shared.Query) (shared.Query, error) {
	q, err := shared.Normalize(q)
	if err != nil {
		return q, err
	}
	for _, t := range q.Types {
		if hostTypes[t] {
			continue
		}
		if to, ok := notificationReplacements[models.NotificationEventType(t)]; ok {
			return q, fmt.Errorf("%w: type %s is a customer notification; the event stream carries %s", shared.ErrInvalidQuery, t, to)
		}
		return q, fmt.Errorf("%w: the event stream carries no type %s", shared.ErrInvalidQuery, t)
	}
	return q, nil
}
