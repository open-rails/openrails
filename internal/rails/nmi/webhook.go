package nmi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/webhookutil"
)

const maxWebhookBytes int64 = 64 << 10 // 64 KiB

type signedDelivery struct {
	prepared webhookutil.Prepared
	key      string
}

func (r *Rail) WebhookSource() models.EventSource  { return models.RailNMI.EventSource() }
func (r *Rail) TargetKind() rails.WebhookTargetKind { return rails.WebhookTargetPSP }
func (r *Rail) MaxBodyBytes() int64                { return maxWebhookBytes }
func (r *Rail) AcceptsURLToken() bool              { return false }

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
	key := keys.Current
	prepared, err := webhookutil.PrepareNMI(string(models.RailNMI), req.Body, key, header)
	// The rotated-out secret verifies only inside its bounded overlap.
	if errors.Is(err, webhookutil.ErrNMIWebhookSignatureInvalid) && strings.TrimSpace(keys.Previous) != "" {
		if again, againErr := webhookutil.PrepareNMI(string(models.RailNMI), req.Body, keys.Previous, header); againErr == nil {
			prepared, err, key = again, nil, keys.Previous
		}
	}
	return rails.WebhookCheckResult{
		Verified: signedDelivery{prepared: prepared, key: key},
		Keyed:    strings.TrimSpace(keys.Current) != "",
		Mismatch: errors.Is(err, webhookutil.ErrNMIWebhookSignatureInvalid),
		Err:      err,
	}, nil
}

func (r *Rail) TieBreak(rails.WebhookCandidate, any) bool { return true }

func (r *Rail) MapRefusal(err error) rails.WebhookRefusal {
	switch {
	case errors.Is(err, webhookutil.ErrNMIWebhookSecretMissing),
		errors.Is(err, webhookutil.ErrNMIWebhookSignatureMissing):
		return rails.WebhookRefusal{Code: billing.CodeAuthenticationRequired, Message: "Missing webhook signature", Rejected: true}
	case errors.Is(err, webhookutil.ErrNMIWebhookSignatureInvalid):
		return rails.WebhookRefusal{Code: billing.CodeAuthenticationRequired, Message: "Invalid webhook signature", Rejected: true}
	case errors.Is(err, webhookutil.ErrWebhookPayloadInvalid):
		return rails.WebhookRefusal{Code: billing.CodeInvalidParam, Message: "Invalid JSON data"}
	case errors.Is(err, webhookutil.ErrWebhookEventIDMissing):
		return rails.WebhookRefusal{Code: billing.CodeInvalidParam, Message: "Missing event_id in payload"}
	default:
		return rails.WebhookRefusal{Code: billing.CodeInvalidParam, Message: "Invalid webhook payload"}
	}
}

func (r *Rail) Prepare(_ context.Context, req rails.WebhookRequest, candidate rails.WebhookCandidate, _, verified any) (rails.WebhookDispatchMessage, *rails.WebhookRefusal) {
	signed := verified.(signedDelivery)
	signatureVerified := true
	return rails.WebhookDispatchMessage{
		Source:         signed.prepared.Rail,
		EventID:        signed.prepared.EventID,
		EventType:      signed.prepared.EventType,
		Payload:        signed.prepared.Body,
		IPAddress:      req.ClientIP,
		Signature:      signed.prepared.Signature,
		SigningSecret:  signed.key,
		SignatureValid: &signatureVerified,
		PspID:          candidate.AccountID,
	}, nil
}

func (r *Rail) Apply(ctx context.Context, msg rails.WebhookDispatchMessage) error {
	d := r.dispatcher()
	if d == nil {
		return fmt.Errorf("nmi webhook dispatcher is not wired")
	}
	return d.ApplyNMIWebhook(ctx, msg)
}

func (r *Rail) ReplayOrphan(ctx context.Context, eventType, key string, body json.RawMessage) error {
	d := r.dispatcher()
	if d == nil {
		return fmt.Errorf("nmi webhook dispatcher is not wired")
	}
	return d.ReplayNMIOrphan(ctx, eventType, key, body)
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
			ID webhooks.Stringish `json:"id"`
		} `json:"merchant"`
	}
	if err := json.Unmarshal(envelope.EventBody, &payload); err != nil || payload.Merchant == nil {
		return ""
	}
	return payload.Merchant.ID.Trimmed()
}
