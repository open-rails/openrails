// Package basistheory provides the concrete Basis Theory custodian adapter
// and its outbound Basis Theory HTTP client, including inbound webhook
// ingestion, proxy charging, token capture, account updating, network token
// provisioning, and card removal. Readonly mode is enforced in the HTTP
// transport: mutating requests fail locally with ErrProviderReadOnly.
package basistheory

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/rails"
)

// maxWebhookBytes caps a delivery: Basis Theory event envelopes are small JSON.
const maxWebhookBytes int64 = 64 << 10 // 64 KiB

var defaultVerifiers WebhookVerifiers

// Deps supplies the runtime collaborators used by the Basis Theory custodian adapter.
type Deps struct {
	Transport http.RoundTripper
	Verifiers *WebhookVerifiers
	Log       *slog.Logger
}

// Custodian is the concrete Basis Theory neutral vault adapter.
type Custodian struct {
	custodians.StaticAdapter
	deps      Deps
	verifiers *WebhookVerifiers
}

// New constructs the Basis Theory custodian adapter.
func New(deps Deps) *Custodian {
	verifiers := deps.Verifiers
	if verifiers == nil && deps.Transport != nil {
		verifiers = &WebhookVerifiers{Transport: deps.Transport}
	}
	return &Custodian{
		StaticAdapter: custodians.StaticAdapterFor(models.CustodianBasisTheory),
		deps:          deps,
		verifiers:     verifiers,
	}
}

func (c *Custodian) webhookVerifiers() *WebhookVerifiers {
	if c != nil && c.verifiers != nil {
		return c.verifiers
	}
	return &defaultVerifiers
}

// WebhookKeyURL selects Basis Theory's CDN webhook public key for the
// custodian's money class.
func WebhookKeyURL(class string) string {
	if class != config.ClassLive {
		return TestWebhookKeyURL
	}
	return ProdWebhookKeyURL
}

func (c *Custodian) WebhookSource() models.EventSource   { return models.EventSourceBasisTheory }
func (c *Custodian) TargetKind() rails.WebhookTargetKind { return rails.WebhookTargetCustodian }
func (c *Custodian) MaxBodyBytes() int64                 { return maxWebhookBytes }
func (c *Custodian) AcceptsURLToken() bool               { return false }

func (c *Custodian) AllowSource(context.Context, rails.WebhookRequest) *rails.WebhookRefusal {
	return nil
}

func (c *Custodian) ExtractAccountID(req rails.WebhookRequest) (string, any, *rails.WebhookRefusal) {
	var evt Event
	if err := json.Unmarshal(req.Body, &evt); err != nil {
		return "", nil, &rails.WebhookRefusal{
			Code:    billing.CodeInvalidParam,
			Message: "Basis Theory webhook payload is missing tenant identity",
		}
	}
	tenantID := strings.TrimSpace(evt.TenantID)
	if tenantID == "" {
		return "", nil, &rails.WebhookRefusal{
			Code:    billing.CodeInvalidParam,
			Message: "Basis Theory webhook payload is missing tenant identity",
		}
	}
	return tenantID, nil, nil
}

func (c *Custodian) CheckCandidate(ctx context.Context, req rails.WebhookRequest, candidate rails.WebhookCandidate) (rails.WebhookCheckResult, error) {
	sig := req.Headers.Get(SignatureHeader)
	sigVersion := req.Headers.Get(SignatureVersionHeader)
	err := c.webhookVerifiers().For(WebhookKeyURL(candidate.Environment)).Verify(ctx, req.Body, sig, sigVersion)
	return rails.WebhookCheckResult{
		Verified: sig,
		Keyed:    true,
		Mismatch: err != nil,
		Err:      err,
	}, nil
}

func (c *Custodian) TieBreak(rails.WebhookCandidate, any) bool { return true }

// MapRefusal answers an event no candidate's key verified. A tenant in both
// money classes has a candidate per class, so one key failing is no failure.
func (c *Custodian) MapRefusal(ctx context.Context, _ error) rails.WebhookRefusal {
	logx.Or(c.deps.Log).WarnContext(ctx, "basistheory webhook signature verification failed")
	return rails.WebhookRefusal{
		Code:     billing.CodeAuthenticationRequired,
		Message:  "Invalid webhook signature",
		Rejected: true,
	}
}

func (c *Custodian) Prepare(_ context.Context, req rails.WebhookRequest, candidate rails.WebhookCandidate, _, verified any) (rails.WebhookDispatchMessage, *rails.WebhookRefusal) {
	var evt Event
	if err := json.Unmarshal(req.Body, &evt); err != nil || strings.TrimSpace(evt.ID) == "" || strings.TrimSpace(evt.Type) == "" {
		return rails.WebhookDispatchMessage{}, &rails.WebhookRefusal{
			Code:    billing.CodeInvalidParam,
			Message: "Invalid webhook payload",
		}
	}
	sig, _ := verified.(string)
	signatureVerified := true
	return rails.WebhookDispatchMessage{
		Source:             string(models.EventSourceBasisTheory),
		EventID:            evt.ID,
		EventType:          evt.Type,
		Payload:            req.Body,
		IPAddress:          req.ClientIP,
		Signature:          sig,
		SignatureValid:     &signatureVerified,
		CustodianAccountID: candidate.AccountID,
	}, nil
}

func (c *Custodian) Apply(ctx context.Context, dispatcher any, msg rails.WebhookDispatchMessage) error {
	d, ok := dispatcher.(*webhooks.WebhookDispatcher)
	if !ok || d == nil {
		return fmt.Errorf("basistheory webhook dispatcher is required")
	}
	return c.applyWebhook(ctx, d, msg)
}

var (
	_ custodians.Adapter    = (*Custodian)(nil)
	_ rails.WebhookIngestor = (*Custodian)(nil)
)
