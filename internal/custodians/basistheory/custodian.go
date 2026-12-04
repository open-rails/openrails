// Package basistheory provides the concrete Basis Theory custodian adapter,
// including inbound Basis Theory webhook ingestion.
package basistheory

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/models"
	btint "github.com/open-rails/openrails/internal/integrations/basistheory"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/rails"
)

// maxWebhookBytes caps a delivery: Basis Theory event envelopes are small JSON.
const maxWebhookBytes int64 = 64 << 10 // 64 KiB

var defaultVerifiers btint.WebhookVerifiers

// Deps supplies the runtime collaborators used by the Basis Theory custodian adapter.
type Deps struct {
	Verifiers    *btint.WebhookVerifiers
	DispatcherFn func() *webhooks.WebhookDispatcher
	Log          *slog.Logger
}

// Custodian is the concrete Basis Theory neutral vault adapter.
type Custodian struct {
	custodians.StaticAdapter
	deps Deps
}

// New constructs the Basis Theory custodian adapter.
func New(deps Deps) *Custodian {
	return &Custodian{
		StaticAdapter: custodians.StaticAdapterFor(models.CustodianBasisTheory),
		deps:          deps,
	}
}

func (c *Custodian) verifiers() *btint.WebhookVerifiers {
	if c != nil && c.deps.Verifiers != nil {
		return c.deps.Verifiers
	}
	return &defaultVerifiers
}

func (c *Custodian) dispatcher() *webhooks.WebhookDispatcher {
	if c == nil || c.deps.DispatcherFn == nil {
		return nil
	}
	return c.deps.DispatcherFn()
}

func (c *Custodian) WebhookSource() models.EventSource   { return models.EventSourceBasisTheory }
func (c *Custodian) TargetKind() rails.WebhookTargetKind { return rails.WebhookTargetCustodian }
func (c *Custodian) MaxBodyBytes() int64                 { return maxWebhookBytes }
func (c *Custodian) AcceptsURLToken() bool               { return false }

func (c *Custodian) AllowSource(context.Context, rails.WebhookRequest) *rails.WebhookRefusal {
	return nil
}

func (c *Custodian) ExtractAccountID(req rails.WebhookRequest) (string, any, *rails.WebhookRefusal) {
	var evt btint.Event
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
	sig := req.Headers.Get(btint.SignatureHeader)
	sigVersion := req.Headers.Get(btint.SignatureVersionHeader)
	err := c.verifiers().For(webhooks.BasisTheoryWebhookKeyURL(candidate.Environment)).Verify(ctx, req.Body, sig, sigVersion)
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
	var evt btint.Event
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

func (c *Custodian) Apply(ctx context.Context, msg rails.WebhookDispatchMessage) error {
	d := c.dispatcher()
	if d == nil {
		return fmt.Errorf("basistheory webhook dispatcher is not wired")
	}
	return d.ApplyBasisTheoryWebhook(ctx, msg)
}

var (
	_ custodians.Adapter    = (*Custodian)(nil)
	_ rails.WebhookIngestor = (*Custodian)(nil)
)
