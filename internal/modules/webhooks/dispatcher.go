package webhooks

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/identity"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/disputes"
	"github.com/open-rails/openrails/internal/modules/money"
	"github.com/open-rails/openrails/internal/modules/payment"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/normalize"
	"github.com/open-rails/openrails/internal/shared/sigverify"
	"github.com/open-rails/openrails/internal/shared/timeutil"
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

// WebhookDispatcher routes verified webhook events to rail- and custodian-specific
// processors registered in Rails and Custodians.
type WebhookDispatcher struct {
	Rails                        *rails.Registry
	Custodians                   *custodians.Registry
	StripeClients                *stripeapi.Factory
	Config                       *billing.Config
	DB                           *db.DB
	Clock                        clockwork.Clock
	PriceService                 *catalog.PriceService
	ProductService               *catalog.ProductService
	NotificationService          *subscriptions.NotificationService
	SubscriptionRepo             *subscriptions.SubscriptionRepo
	PaymentService               *payments.PaymentService
	SubscriptionLifecycleService *subscriptions.SubscriptionLifecycleService
	ProfileRepo                  *identity.Customers
	DeduplicationService         *DeduplicationService
	RailCustomerService          *payments.RailCustomerService
	// RailConfigs resolves per-merchant armed rail credentials at dispatch
	// time: the only rail-credential source in this package. The merchant
	// comes from ctx; an unarmed rail fails closed.
	RailConfigs railresolve.Source
	// NMIResolver arms an NMI account's client for the reads a notice needs.
	NMIResolver       railresolve.NMIClientResolver
	CollectionService *payment.CollectionService
	MoneyService      *money.MoneyService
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

func (d *WebhookDispatcher) lookupIngestor(source models.EventSource) (rails.WebhookIngestor, bool) {
	if ing, ok := d.Rails.LookupWebhookIngestor(source); ok {
		return ing, true
	}
	if adapter, ok := d.Custodians.LookupByWebhookSource(source); ok {
		if ing, ok := adapter.(rails.WebhookIngestor); ok {
			return ing, true
		}
	}
	return nil, false
}

// Process resolves the registered WebhookIngestor for the message's source and
// runs its Apply.
func (d *WebhookDispatcher) Process(ctx context.Context, event *WebhookMessage) error {
	if event == nil {
		return fmt.Errorf("webhook event is required")
	}
	source := models.EventSource(normalize.Lower(event.Rail))
	ingestor, ok := d.lookupIngestor(source)
	if !ok {
		return fmt.Errorf("unsupported webhook rail: %s", source)
	}
	return ingestor.Apply(ctx, rails.WebhookDispatchMessage{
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

// ApplyCCBillWebhook builds the CCBill webhook service from the dispatcher and
// runs it. The CCBill client is built per merchant at dispatch time: the ctx
// merchant plus the routed account id resolve through RailConfigs. An unarmed
// rail or a resolution failure rejects the webhook, retryably, so the provider
// redelivers once the rail is armed; never default-allow.
func (d *WebhookDispatcher) ApplyCCBillWebhook(ctx context.Context, event rails.WebhookDispatchMessage) error {
	service, err := d.ccbillService(ctx, event.PspID, CCBillWebhookEvent{EventType: CCBillWebhookEventType(event.EventType), EventBody: json.RawMessage(event.Payload)}, d.Log)
	if err != nil {
		return err
	}
	return service.HandleCCBillWebhook(ctx)
}

// ccbillService is the CCBill webhook service for one event to the routed
// account.
func (d *WebhookDispatcher) ccbillService(ctx context.Context, accountID string, data CCBillWebhookEvent, log *slog.Logger) (*CCBillWebhookService, error) {
	if d.RailConfigs == nil {
		return nil, fmt.Errorf("ccbill webhook rejected: rail resolution is not configured")
	}
	proc, err := d.RailConfigs.RailConfig(ctx, string(models.RailCCBill), accountID)
	if err != nil {
		return nil, fmt.Errorf("ccbill webhook rejected: %w", err)
	}
	ccbillConfig := proc.ToCCBillConfig()
	if ccbillConfig.ClientAccNum == "" || ccbillConfig.ClientSubAcc == "" {
		return nil, fmt.Errorf("ccbill webhook rejected: armed account %q is not a valid clientAccnum-clientSubacc pair", proc.EffectiveAccountID())
	}
	data.EventBody = canonicalCCBillTransaction(data.EventBody)
	return &CCBillWebhookService{
		Clock:                        d.Clock,
		Data:                         data,
		DB:                           d.DB,
		CCBillClient:                 ccbill.NewRESTClient(ccbillConfig),
		ProductService:               d.ProductService,
		PriceService:                 d.PriceService,
		NotificationService:          d.NotificationService,
		SubscriptionRepo:             d.SubscriptionRepo,
		SubscriptionLifecycleService: d.SubscriptionLifecycleService,
		ProfileRepo:                  d.ProfileRepo,
		PaymentService:               d.PaymentService,
		DeduplicationService:         d.DeduplicationService,
		CollectionService:            d.CollectionService,
		MoneyService:                 d.MoneyService,
		Disputes:                     d.Disputes,
		Log:                          log,
	}, nil
}

// ApplyNMIWebhook verifies the queued NMI signature, guards against replayed
// aged events, then builds and runs the NMI webhook service.
func (d *WebhookDispatcher) ApplyNMIWebhook(ctx context.Context, event rails.WebhookDispatchMessage) error {
	if !dispatchSignatureVerified(event) {
		return MarkWebhookErrorNonRetryable(fmt.Errorf("nmi webhook signature was not verified before processing"))
	}
	secret := strings.TrimSpace(event.SigningSecret)
	if secret == "" {
		return MarkWebhookErrorNonRetryable(fmt.Errorf("nmi queued webhook signature verification failed: nmi webhook secret not configured"))
	}
	if err := sigverify.VerifyNMI(secret, event.Signature, event.Payload); err != nil {
		return MarkWebhookErrorNonRetryable(fmt.Errorf("nmi queued webhook signature verification failed: %w", err))
	}
	var payload NMIWebhookEvent
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		return fmt.Errorf("parse nmi webhook payload: %w", err)
	}
	// NMI's signature has no time, so a captured delivery verifies forever;
	// its event_id is deduplicated only while webhook_events keeps it. One
	// dated before that is a replay, applied never, and a person is told.
	now := timeutil.FirstClock(d.Clock).Now()
	if at, dated := nmiEventDate(payload.EventBody); dated && at.Before(now.Add(-WebhookEventRetention)) {
		logx.Or(d.Log).WarnContext(ctx, "NMI webhook refused as a replay", "event_id", payload.EventID, "event_type", payload.EventType, "dated_at", at)
		if err := incidents.RecordWebhookReplay(ctx, d.DB, now, incidents.WebhookReplay{Provider: string(models.RailNMI), EventID: payload.EventID, EventType: string(payload.EventType), DatedAt: at}); err != nil {
			return fmt.Errorf("record refused nmi replay %s: %w", payload.EventID, err)
		}
		return MarkWebhookErrorNonRetryable(fmt.Errorf("nmi webhook %s is dated %s, before its replay record would be kept: refused as a replay", payload.EventID, at.Format(time.RFC3339)))
	}

	service := d.nmiWebhookService()
	service.Data, service.Rail, service.Log = payload, event.Source, d.Log
	return service.HandleNMIWebhook(ctx)
}

func (d *WebhookDispatcher) nmiWebhookService() *NMIWebhookService {
	return &NMIWebhookService{
		DB:                           d.DB,
		PriceService:                 d.PriceService,
		ProductService:               d.ProductService,
		Rail:                         string(models.RailNMI),
		SubscriptionRepo:             d.SubscriptionRepo,
		PaymentService:               d.PaymentService,
		MoneyService:                 d.MoneyService,
		DeduplicationService:         d.DeduplicationService,
		SubscriptionLifecycleService: d.SubscriptionLifecycleService,
		ConvergeEnqueuer:             d.ConvergeEnqueuer,
		NMIResolver:                  d.NMIResolver,
		Clock:                        d.Clock,
		Disputes:                     d.Disputes,
		Log:                          d.Log,
	}
}

// ApplyStripeWebhook builds the Stripe webhook service from the dispatcher and
// runs it. Stripe is verified at HTTP ingestion (before optional thin-event
// hydration); re-verifying the hydrated body here would reject valid thin
// events because the signed bytes changed, so Apply trusts the ingestion-set
// SignatureValid flag.
func (d *WebhookDispatcher) ApplyStripeWebhook(ctx context.Context, event rails.WebhookDispatchMessage) error {
	if !dispatchSignatureVerified(event) {
		return MarkWebhookErrorNonRetryable(fmt.Errorf("stripe webhook signature was not verified before processing"))
	}
	var paymentState *payments.HTTPStripePaymentStateReader
	if stripeEventNeedsPaymentState(event.EventType) {
		if d.RailConfigs == nil {
			return fmt.Errorf("stripe webhook rejected: rail resolution is not configured")
		}
		proc, err := d.RailConfigs.RailConfig(ctx, string(models.RailStripe), event.PspID)
		if err != nil {
			return fmt.Errorf("stripe webhook rejected: %w", err)
		}
		if proc == nil || proc.Stripe == nil || strings.TrimSpace(proc.Stripe.SecretKey) == "" {
			return fmt.Errorf("stripe webhook rejected: routed account %q has no secret key", event.PspID)
		}
		reader := payments.NewHTTPStripePaymentStateReader(proc.Stripe.SecretKey)
		reader.HTTPClient = d.StripeClients.ReadOnlyClient(0)
		paymentState = reader
	}
	service := d.stripeService(paymentState, d.Log)
	return service.HandleStripeWebhook(ctx, event.Payload)
}

// stripeService is the Stripe webhook service, reading payment state with
// paymentState when an event needs it.
func (d *WebhookDispatcher) stripeService(paymentState *payments.HTTPStripePaymentStateReader, log *slog.Logger) *StripeWebhookService {
	return &StripeWebhookService{
		DB:                           d.DB,
		PriceService:                 d.PriceService,
		ProductService:               d.ProductService,
		SubscriptionRepo:             d.SubscriptionRepo,
		SubscriptionLifecycleService: d.SubscriptionLifecycleService,
		PaymentService:               d.PaymentService,
		MoneyService:                 d.MoneyService,
		DeduplicationService:         d.DeduplicationService,
		RailCustomerService:          d.RailCustomerService,
		CollectionService:            d.CollectionService,
		Clock:                        d.Clock,
		ConvergeEnqueuer:             d.ConvergeEnqueuer,
		ObserveEnqueuer:              d.ObserveEnqueuer,
		StripePaymentState:           paymentState,
		Disputes:                     d.Disputes,
		Log:                          log,
	}
}

func stripeEventNeedsPaymentState(eventType string) bool {
	switch strings.TrimSpace(eventType) {
	case "charge.succeeded",
		"payment_method.attached",
		"payment_method.detached",
		"payment_method.automatically_updated",
		"payment_method.updated",
		"customer.updated",
		"customer.subscription.updated",
		"customer.subscription.deleted":
		return true
	default:
		return false
	}
}

func dispatchSignatureVerified(event rails.WebhookDispatchMessage) bool {
	return event.SignatureValid != nil && *event.SignatureValid
}

// canonicalCCBillTransaction spells the body's transactionId as
// ccbill.TransactionID does, so a callback and a DataLink read name one
// charge alike.
func canonicalCCBillTransaction(body json.RawMessage) json.RawMessage {
	var fields map[string]json.RawMessage
	var id string
	if json.Unmarshal(body, &fields) != nil || json.Unmarshal(fields["transactionId"], &id) != nil {
		return body
	}
	fields["transactionId"], _ = json.Marshal(ccbill.TransactionID(id))
	out, err := json.Marshal(fields)
	if err != nil {
		return body
	}
	return out
}
