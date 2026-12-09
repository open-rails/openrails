package nmi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/booktag"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// maxWebhookBytes caps a delivery: NMI's JSON transaction webhooks are modest.
const maxWebhookBytes int64 = 64 << 10 // 64 KiB

// signedDelivery is a delivery and the secret that verified it.
type signedDelivery struct {
	delivery
	key string
}

func (r *Rail) WebhookSource() models.EventSource   { return models.RailNMI.EventSource() }
func (r *Rail) TargetKind() rails.WebhookTargetKind { return rails.WebhookTargetPSP }
func (r *Rail) MaxBodyBytes() int64                 { return maxWebhookBytes }
func (r *Rail) AcceptsURLToken() bool               { return false }

func (r *Rail) AllowSource(context.Context, rails.WebhookRequest) *rails.WebhookRefusal { return nil }

func (r *Rail) ExtractAccountID(req rails.WebhookRequest) (string, any, *rails.WebhookRefusal) {
	accountID := extractAccountID(req.Body)
	if accountID == "" {
		return "", nil, &rails.WebhookRefusal{
			Code:    billing.CodeInvalidParam,
			Message: "NMI webhook payload is missing merchant account identity",
		}
	}
	return accountID, nil, nil
}

func (r *Rail) CheckCandidate(ctx context.Context, req rails.WebhookRequest, candidate rails.WebhookCandidate) (rails.WebhookCheckResult, error) {
	svc := r.merchants()
	if svc == nil {
		return rails.WebhookCheckResult{}, errors.New("merchant configuration is not wired")
	}
	// NMI sends one signature header, `Webhook-Signature: t=<nonce>,s=<hex>`.
	header := strings.TrimSpace(req.Headers.Get("Webhook-Signature"))
	keys, err := svc.LoadNMIWebhookSecrets(ctx, candidate.MerchantID, candidate.ID)
	if err != nil {
		return rails.WebhookCheckResult{}, err
	}
	signed, err := verifyWithRing(req.Body, keys, header)
	return rails.WebhookCheckResult{
		Verified: signed,
		Keyed:    keys.HasCurrent(),
		Mismatch: errors.Is(err, errSignatureInvalid),
		Err:      err,
	}, nil
}

func verifyWithRing(body []byte, keys merchants.NMIWebhookSecrets, header string) (signedDelivery, error) {
	if len(keys.ActiveValues()) == 0 {
		return signedDelivery{}, errSecretMissing
	}
	var matched signedDelivery
	var firstErr error
	keys.Ring.VerifyFunc(keys.Now, func(secret string) bool {
		d, err := verifyDelivery(body, secret, header)
		if err == nil {
			if matched.key == "" {
				matched = signedDelivery{delivery: d, key: secret}
			}
			return true
		}
		if firstErr == nil {
			firstErr = err
		}
		return false
	})
	if matched.key != "" {
		return matched, nil
	}
	return signedDelivery{}, firstErr
}

func (r *Rail) TieBreak(rails.WebhookCandidate, any) bool { return true }

func (r *Rail) MapRefusal(_ context.Context, err error) rails.WebhookRefusal {
	switch {
	case errors.Is(err, errSecretMissing), errors.Is(err, errSignatureMissing):
		return rails.WebhookRefusal{Code: billing.CodeAuthenticationRequired, Message: "Missing webhook signature", Rejected: true}
	case errors.Is(err, errSignatureInvalid):
		return rails.WebhookRefusal{Code: billing.CodeAuthenticationRequired, Message: "Invalid webhook signature", Rejected: true}
	case errors.Is(err, errPayloadInvalid):
		return rails.WebhookRefusal{Code: billing.CodeInvalidParam, Message: "Invalid JSON data"}
	case errors.Is(err, errEventIDMissing):
		return rails.WebhookRefusal{Code: billing.CodeInvalidParam, Message: "Missing event_id in payload"}
	default:
		return rails.WebhookRefusal{Code: billing.CodeInvalidParam, Message: "Invalid webhook payload"}
	}
}

func (r *Rail) Prepare(_ context.Context, req rails.WebhookRequest, candidate rails.WebhookCandidate, _, verified any) (rails.WebhookDispatchMessage, *rails.WebhookRefusal) {
	signed := verified.(signedDelivery)
	signatureVerified := true
	return rails.WebhookDispatchMessage{
		Source:         string(models.RailNMI),
		EventID:        signed.EventID,
		EventType:      signed.EventType,
		Payload:        signed.Body,
		IPAddress:      req.ClientIP,
		Signature:      signed.Signature,
		SigningSecret:  signed.key,
		SignatureValid: &signatureVerified,
		PspID:          candidate.AccountID,
	}, nil
}

// Apply verifies the dispatched delivery's signature again with the secret
// that verified it, refuses aged replays, and applies it directly.
func (r *Rail) Apply(ctx context.Context, dispatcher any, msg rails.WebhookDispatchMessage) error {
	d, ok := dispatcher.(*webhooks.WebhookDispatcher)
	if !ok || d == nil {
		return fmt.Errorf("nmi webhook dispatcher is required")
	}
	secret := strings.TrimSpace(msg.SigningSecret)
	if secret == "" {
		return webhooks.MarkWebhookErrorNonRetryable(fmt.Errorf("nmi queued webhook signature verification failed: %w", errSecretMissing))
	}
	if err := verifySignature(secret, msg.Signature, msg.Payload); err != nil {
		return webhooks.MarkWebhookErrorNonRetryable(fmt.Errorf("nmi queued webhook signature verification failed: %w", err))
	}
	if !webhooks.DispatchSignatureVerified(msg) {
		return webhooks.MarkWebhookErrorNonRetryable(fmt.Errorf("nmi webhook signature was not verified before processing"))
	}
	var payload NMIWebhookEvent
	if err := json.Unmarshal(msg.Payload, &payload); err != nil {
		return fmt.Errorf("parse nmi webhook payload: %w", err)
	}
	// NMI's signature has no time, so a captured delivery verifies forever;
	// its event_id is deduplicated only while webhook_events keeps it. One
	// dated before that is a replay, applied never, and a person is told.
	now := timeutil.FirstClock(d.Clock).Now()
	if at, dated := nmiEventDate(payload.EventBody); dated && at.Before(now.Add(-webhooks.WebhookEventRetention)) {
		logx.Or(d.Log).WarnContext(ctx, "NMI webhook refused as a replay", "event_id", payload.EventID, "event_type", payload.EventType, "dated_at", at)
		if err := incidents.RecordWebhookReplay(ctx, d.DB, now, incidents.WebhookReplay{Provider: string(models.RailNMI), EventID: payload.EventID, EventType: string(payload.EventType), DatedAt: at}); err != nil {
			return fmt.Errorf("record refused nmi replay %s: %w", payload.EventID, err)
		}
		return webhooks.MarkWebhookErrorNonRetryable(fmt.Errorf("nmi webhook %s is dated %s, before its replay record would be kept: refused as a replay", payload.EventID, at.Format(time.RFC3339)))
	}

	service := r.newWebhookService(d)
	service.Data, service.Rail, service.Log = payload, msg.Source, d.Log
	return service.HandleNMIWebhook(ctx)
}

func (r *Rail) ReplayOrphan(ctx context.Context, dispatcher any, eventType, key string, body json.RawMessage) error {
	d, ok := dispatcher.(*webhooks.WebhookDispatcher)
	if !ok || d == nil {
		return fmt.Errorf("nmi webhook dispatcher is required")
	}
	service := r.newWebhookService(d)
	service.Data = NMIWebhookEvent{EventID: key, EventType: eventType, EventBody: body}
	return service.handleWebhook(ctx)
}

func (r *Rail) newWebhookService(d *webhooks.WebhookDispatcher) *NMIWebhookService {
	return &NMIWebhookService{
		DB:                           d.DB,
		PriceService:                 d.PriceService,
		ProductService:               d.ProductService,
		Rail:                         string(models.RailNMI),
		SubscriptionRepo:             d.SubscriptionRepo,
		PaymentService:               d.PaymentService,
		DeduplicationService:         d.DeduplicationService,
		SubscriptionLifecycleService: d.SubscriptionLifecycleService,
		ConvergeEnqueuer:             d.ConvergeEnqueuer,
		NMIResolver:                  r.armer(),
		Clock:                        d.Clock,
		Disputes:                     d.Disputes,
		Log:                          d.Log,
	}
}

// nmiBookID reads the book id from a webhook's merchant-defined fields, which
// NMI sends as an object by field id; anything else reads as none.
func nmiBookID(raw json.RawMessage) string {
	var fields map[string]any
	if json.Unmarshal(raw, &fields) != nil {
		return ""
	}
	value, _ := fields[booktag.NMIFieldID].(string)
	return strings.TrimSpace(value)
}

func extractAccountID(body []byte) string {
	var envelope struct {
		EventBody json.RawMessage `json:"event_body"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil || len(envelope.EventBody) == 0 {
		return ""
	}
	var payload struct {
		Merchant *struct {
			ID rails.Stringish `json:"id"`
		} `json:"merchant"`
	}
	if err := json.Unmarshal(envelope.EventBody, &payload); err != nil || payload.Merchant == nil {
		return ""
	}
	return payload.Merchant.ID.Trimmed()
}
