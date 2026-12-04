package stripe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/rails"
)

// maxWebhookBytes caps a delivery: snapshot events embed the full object.
const maxWebhookBytes int64 = 256 << 10 // 256 KiB

var errWebhookUnkeyed = errors.New("no webhook signing secret is declared")

// signedDelivery is a delivery and the credentials of the PSP that verified
// it.
type signedDelivery struct {
	delivery
	creds merchants.StripeCredentials
}

func (r *Rail) WebhookSource() models.EventSource   { return models.RailStripe.EventSource() }
func (r *Rail) TargetKind() rails.WebhookTargetKind { return rails.WebhookTargetPSP }
func (r *Rail) MaxBodyBytes() int64                 { return maxWebhookBytes }
func (r *Rail) AcceptsURLToken() bool               { return false }

func (r *Rail) AllowSource(context.Context, rails.WebhookRequest) *rails.WebhookRefusal { return nil }

// ExtractAccountID returns empty for Stripe: deliveries route by the URL
// account_id and verify account/context scope after HMAC verification.
func (r *Rail) ExtractAccountID(rails.WebhookRequest) (string, any, *rails.WebhookRefusal) {
	return "", nil, nil
}

func (r *Rail) CheckCandidate(ctx context.Context, req rails.WebhookRequest, candidate rails.WebhookCandidate) (rails.WebhookCheckResult, error) {
	svc := r.merchants()
	if svc == nil {
		return rails.WebhookCheckResult{}, errors.New("merchant configuration is not wired")
	}
	header := req.Headers.Get("Stripe-Signature")
	creds, err := svc.LoadStripeCredentialsForPSP(ctx, candidate.MerchantID, candidate.ID)
	if err != nil {
		return rails.WebhookCheckResult{}, err
	}
	var secrets []string
	if s := strings.TrimSpace(creds.WebhookSigningSecret); s != "" {
		secrets = append(secrets, s)
	}
	if s := strings.TrimSpace(creds.WebhookSigningThin); s != "" {
		secrets = append(secrets, s)
	}
	// Through an api_version rollover the superseded endpoint keeps delivering
	// with the previous secret; accepting it keeps the rollover gapless.
	if s := strings.TrimSpace(creds.WebhookSigningPrevious); s != "" {
		secrets = append(secrets, s)
	}
	if len(secrets) == 0 {
		return rails.WebhookCheckResult{Err: errWebhookUnkeyed}, nil
	}
	verified, err := verifyDeliveryAny(req.Body, secrets, header)
	return rails.WebhookCheckResult{
		Verified: signedDelivery{delivery: verified, creds: creds},
		Keyed:    true,
		Mismatch: errors.Is(err, errSignatureInvalid),
		Err:      err,
	}, nil
}

// TieBreak attributes a delivery verified by both live and test PSPs of the
// same Stripe account using the event's livemode flag.
func (r *Rail) TieBreak(candidate rails.WebhookCandidate, verified any) bool {
	signed, ok := verified.(signedDelivery)
	if !ok {
		return false
	}
	var event struct {
		Livemode *bool `json:"livemode"`
	}
	if json.Unmarshal(signed.Body, &event) != nil || event.Livemode == nil {
		return false
	}
	return *event.Livemode == config.LiveEnvironment(candidate.Rail, candidate.Environment)
}

func (r *Rail) MapRefusal(_ context.Context, err error) rails.WebhookRefusal {
	switch {
	case errors.Is(err, errWebhookUnkeyed):
		return rails.WebhookRefusal{RejectAsUnknown: true}
	case errors.Is(err, errSignatureRequired),
		errors.Is(err, errSignatureMissing),
		errors.Is(err, errSignatureInvalid):
		return rails.WebhookRefusal{Code: billing.CodeAuthenticationRequired, Message: "Invalid webhook signature", Rejected: true}
	default:
		return rails.WebhookRefusal{Code: billing.CodeInvalidParam, Message: "Invalid webhook payload"}
	}
}

func (r *Rail) Prepare(ctx context.Context, req rails.WebhookRequest, candidate rails.WebhookCandidate, _, verified any) (rails.WebhookDispatchMessage, *rails.WebhookRefusal) {
	signed := verified.(signedDelivery)
	prepared, creds := signed.delivery, signed.creds
	// Stripe "thin" event destinations deliver a minimal payload without the
	// object. Hydrate it with the merchant's secret key into the classic
	// {data:{object}} shape so dispatch only ever sees snapshot-style events.
	if hydrated, herr := hydrateThinEvent(ctx, strings.TrimSpace(creds.SecretKey), creds.AccountID, prepared.Body, r.stripeClients()); herr != nil {
		if errors.Is(herr, errWebhookAccountMismatch) {
			return rails.WebhookDispatchMessage{}, &rails.WebhookRefusal{
				HTTPStatus: http.StatusBadRequest,
				ErrorType:  billing.ErrorTypeInvalidRequest,
				Code:       billing.CodeWebhookAccountMismatch,
				Message:    "Webhook account does not match payload",
				Rejected:   true,
			}
		}
		logx.Or(r.deps.Log).ErrorContext(ctx, "failed to hydrate thin stripe event", logx.Err(herr))
		return rails.WebhookDispatchMessage{}, &rails.WebhookRefusal{
			Code:    billing.CodeServiceUnavailable,
			Message: "the provider event could not be read; retry",
		}
	} else if hydrated != nil {
		var err error
		prepared.Body = hydrated
		prepared.EventID, prepared.EventType, err = eventMeta(hydrated)
		if err != nil {
			return rails.WebhookDispatchMessage{}, &rails.WebhookRefusal{
				Code:    billing.CodeServiceUnavailable,
				Message: "the provider event could not be read; retry",
			}
		}
	}
	signatureVerified := true
	return rails.WebhookDispatchMessage{
		Source:         string(models.RailStripe),
		EventID:        prepared.EventID,
		EventType:      prepared.EventType,
		Payload:        prepared.Body,
		IPAddress:      req.ClientIP,
		Signature:      prepared.Signature,
		SignatureValid: &signatureVerified,
		PspID:          candidate.AccountID,
	}, nil
}

// Apply runs the Stripe webhook service directly. Stripe is verified at HTTP
// ingestion (before optional thin-event hydration); re-verifying the hydrated
// body here would reject valid thin events because the signed bytes changed,
// so it trusts the ingestion-set SignatureValid flag.
func (r *Rail) Apply(ctx context.Context, dispatcher any, msg rails.WebhookDispatchMessage) error {
	d, ok := dispatcher.(*webhooks.WebhookDispatcher)
	if !ok || d == nil {
		return fmt.Errorf("stripe webhook dispatcher is required")
	}
	if !webhooks.DispatchSignatureVerified(msg) {
		return webhooks.MarkWebhookErrorNonRetryable(fmt.Errorf("stripe webhook signature was not verified before processing"))
	}
	var paymentState *payments.HTTPStripePaymentStateReader
	if stripeEventNeedsPaymentState(msg.EventType) {
		if d.RailConfigs == nil {
			return fmt.Errorf("stripe webhook rejected: rail resolution is not configured")
		}
		proc, err := d.RailConfigs.RailConfig(ctx, string(models.RailStripe), msg.PspID)
		if err != nil {
			return fmt.Errorf("stripe webhook rejected: %w", err)
		}
		if proc == nil || proc.Stripe == nil || strings.TrimSpace(proc.Stripe.SecretKey) == "" {
			return fmt.Errorf("stripe webhook rejected: routed account %q has no secret key", msg.PspID)
		}
		reader := payments.NewHTTPStripePaymentStateReader(proc.Stripe.SecretKey)
		reader.HTTPClient = r.stripeClients().ReadOnlyClient(0)
		paymentState = reader
	}
	service := newWebhookService(d, paymentState, d.Log)
	return service.HandleStripeWebhook(ctx, msg.Payload)
}

// ReplayOrphan replays a kept Stripe dispute or early-fraud-warning event.
func (r *Rail) ReplayOrphan(ctx context.Context, dispatcher any, eventType, _ string, body json.RawMessage) error {
	d, ok := dispatcher.(*webhooks.WebhookDispatcher)
	if !ok || d == nil {
		return fmt.Errorf("stripe webhook dispatcher is required")
	}
	service := newWebhookService(d, nil, d.Log)
	switch {
	case strings.HasPrefix(eventType, "charge.dispute."):
		return service.handleDispute(ctx, eventType, body)
	case strings.HasPrefix(eventType, "radar.early_fraud_warning."):
		return service.handleEarlyFraudWarning(ctx, body)
	}
	return fmt.Errorf("replay stripe %s: no such kept event", eventType)
}

func newWebhookService(d *webhooks.WebhookDispatcher, paymentState *payments.HTTPStripePaymentStateReader, log *slog.Logger) *StripeWebhookService {
	return &StripeWebhookService{
		DB:                           d.DB,
		PriceService:                 d.PriceService,
		ProductService:               d.ProductService,
		SubscriptionRepo:             d.SubscriptionRepo,
		SubscriptionLifecycleService: d.SubscriptionLifecycleService,
		PaymentService:               d.PaymentService,
		MoneyService:                 d.MoneyService,
		DeduplicationService:         d.DeduplicationService,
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
