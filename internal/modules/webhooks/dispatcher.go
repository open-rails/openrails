package webhooks

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/identity"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/disputes"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/normalize"
)

// WebhookMessage is the runtime representation of a webhook event that needs dispatching.
// It is intentionally minimal and decoupled from any database persistence.
type WebhookMessage struct {
	Rail           string
	EventID        string
	EventType      string
	Payload        []byte
	IPAddress      string
	Signature      string
	SigningSecret  string
	SignatureValid *bool
	ReceivedAt     time.Time
	// PspID is the account_id the event was routed to, so dispatch selects
	// that account's rail client. Empty = primary.
	PspID string
	// CustodianAccountID is the custodian-native account id a custody event
	// was routed by (Basis Theory: the tenant id). Custody is not a rail, so
	// it never overloads PspID.
	CustodianAccountID string
}

// WebhookDispatcher routes verified webhook events to the rail and custodian
// ingestors registered in Rails and Custodians.
type WebhookDispatcher struct {
	Rails                        *rails.Registry
	Custodians                   *custodians.Registry
	DB                           *db.DB
	Clock                        clockwork.Clock
	PriceService                 *catalog.PriceService
	ProductService               *catalog.ProductService
	SubscriptionRepo             *subscriptions.SubscriptionRepo
	PaymentService               *payments.PaymentService
	SubscriptionLifecycleService *subscriptions.SubscriptionLifecycleService
	ProfileRepo                  *identity.Customers
	DeduplicationService         *DeduplicationService
	// RailConfigs resolves per-merchant armed rail credentials at dispatch
	// time: the only rail-credential source in this package. The merchant
	// comes from ctx; an unarmed rail fails closed.
	RailConfigs railresolve.Source
	// NMIResolver arms an NMI account's client for the reads a notice needs.
	NMIResolver       railresolve.NMIClientResolver
	CollectionService *checkout.CollectionService
	MoneyService      *checkout.MoneyService
	// ConvergeEnqueuer schedules the coalesced fetch-and-converge job the
	// Stripe/NMI subscription-state handlers enqueue.
	ConvergeEnqueuer SubscriptionConvergeEnqueuer
	// ObserveEnqueuer schedules the read of a catalog object a Stripe
	// product.* or price.* event names.
	ObserveEnqueuer ProviderObjectObserveEnqueuer
	// Disputes records disputes and fraud warnings and alerts on them.
	Disputes *disputes.Service
	Log      *slog.Logger
}

// Process runs the message through the ingestor registered for its source.
func (d *WebhookDispatcher) Process(ctx context.Context, event *WebhookMessage) error {
	if event == nil {
		return fmt.Errorf("webhook event is required")
	}
	source := models.EventSource(normalize.Lower(event.Rail))
	ingestor, ok := LookupIngestor(d.Rails, d.Custodians, source)
	if !ok {
		return fmt.Errorf("unsupported webhook rail: %s", source)
	}
	return ingestor.Apply(ctx, d, rails.WebhookDispatchMessage{
		Source:             event.Rail,
		EventID:            event.EventID,
		EventType:          event.EventType,
		Payload:            event.Payload,
		IPAddress:          event.IPAddress,
		Signature:          event.Signature,
		SigningSecret:      event.SigningSecret,
		SignatureValid:     event.SignatureValid,
		ReceivedAt:         event.ReceivedAt,
		PspID:              event.PspID,
		CustodianAccountID: event.CustodianAccountID,
	})
}

// LookupIngestor finds the webhook ingestor for source: a rail's, else a
// custodian's.
func LookupIngestor(railReg *rails.Registry, custodianReg *custodians.Registry, source models.EventSource) (rails.WebhookIngestor, bool) {
	if ing, ok := railReg.LookupWebhookIngestor(source); ok {
		return ing, true
	}
	if adapter, ok := custodianReg.LookupByWebhookSource(source); ok {
		if ing, ok := adapter.(rails.WebhookIngestor); ok {
			return ing, true
		}
	}
	return nil, false
}

// DispatchSignatureVerified reports whether the webhook message's signature
// was marked verified at HTTP ingestion.
func DispatchSignatureVerified(event rails.WebhookDispatchMessage) bool {
	return event.SignatureValid != nil && *event.SignatureValid
}

func dispatchSignatureVerified(event rails.WebhookDispatchMessage) bool {
	return DispatchSignatureVerified(event)
}
