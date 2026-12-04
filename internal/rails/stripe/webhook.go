package stripe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/webhookutil"
)

const maxWebhookBytes int64 = 256 << 10 // 256 KiB

var errWebhookUnkeyed = errors.New("no webhook signing secret is declared")

type signedDelivery struct {
	prepared webhookutil.Prepared
	creds    merchants.StripeCredentials
}

func (r *Rail) WebhookSource() models.EventSource  { return models.RailStripe.EventSource() }
func (r *Rail) TargetKind() rails.WebhookTargetKind { return rails.WebhookTargetPSP }
func (r *Rail) MaxBodyBytes() int64                { return maxWebhookBytes }
func (r *Rail) AcceptsURLToken() bool              { return false }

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
	prepared, err := prepareMultiSecret(req.Body, secrets, header, 5*time.Minute)
	return rails.WebhookCheckResult{
		Verified: signedDelivery{prepared: prepared, creds: creds},
		Keyed:    true,
		Mismatch: errors.Is(err, webhookutil.ErrWebhookSignatureInvalid),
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
	if json.Unmarshal(signed.prepared.Body, &event) != nil || event.Livemode == nil {
		return false
	}
	return *event.Livemode == config.LiveEnvironment(candidate.Rail, candidate.Environment)
}

func (r *Rail) MapRefusal(err error) rails.WebhookRefusal {
	switch {
	case errors.Is(err, errWebhookUnkeyed):
		return rails.WebhookRefusal{RejectAsUnknown: true}
	case errors.Is(err, webhookutil.ErrWebhookSignatureRequired),
		errors.Is(err, webhookutil.ErrWebhookSignatureMissing),
		errors.Is(err, webhookutil.ErrWebhookSignatureInvalid):
		return rails.WebhookRefusal{Code: billing.CodeAuthenticationRequired, Message: "Invalid webhook signature", Rejected: true}
	default:
		return rails.WebhookRefusal{Code: billing.CodeInvalidParam, Message: "Invalid webhook payload"}
	}
}

func (r *Rail) Prepare(ctx context.Context, req rails.WebhookRequest, candidate rails.WebhookCandidate, _, verified any) (rails.WebhookDispatchMessage, *rails.WebhookRefusal) {
	signed := verified.(signedDelivery)
	prepared, creds := signed.prepared, signed.creds
	// Stripe "thin" event destinations deliver a minimal payload without the
	// object. Hydrate it with the merchant's secret key into the classic
	// {data:{object}} shape so dispatch only ever sees snapshot-style events.
	if hydrated, herr := hydrateThinEvent(ctx, strings.TrimSpace(creds.SecretKey), creds.AccountID, prepared.Body, r.deps.StripeClients); herr != nil {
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
		prepared.EventID, prepared.EventType, err = webhookutil.ParseStripeEventMeta(hydrated)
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

func (r *Rail) Apply(ctx context.Context, msg rails.WebhookDispatchMessage) error {
	d := r.dispatcher()
	if d == nil {
		return fmt.Errorf("stripe webhook dispatcher is not wired")
	}
	return d.ApplyStripeWebhook(ctx, msg)
}

func (r *Rail) ReplayOrphan(ctx context.Context, eventType, _ string, body json.RawMessage) error {
	d := r.dispatcher()
	if d == nil {
		return fmt.Errorf("stripe webhook dispatcher is not wired")
	}
	return d.ReplayStripeOrphan(ctx, eventType, body)
}

// prepareMultiSecret verifies the Stripe signature against each configured
// secret, accepting the first that validates. Non-signature errors short-circuit
// since they are not secret-specific.
func prepareMultiSecret(body []byte, secrets []string, header string, tolerance time.Duration) (webhookutil.Prepared, error) {
	if len(secrets) == 0 {
		return webhookutil.PrepareStripe(body, "", header, tolerance)
	}
	var lastErr error
	for _, secret := range secrets {
		prepared, err := webhookutil.PrepareStripe(body, secret, header, tolerance)
		if err == nil {
			return prepared, nil
		}
		lastErr = err
		if !errors.Is(err, webhookutil.ErrWebhookSignatureInvalid) {
			return webhookutil.Prepared{}, err
		}
	}
	return webhookutil.Prepared{}, lastErr
}
