package ccbill

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/webhookutil"
	"github.com/open-rails/openrails/internal/webhookauth"
)

const maxWebhookBytes int64 = 16 << 10 // 16 KiB

var errWebhookToken = errors.New("invalid ccbill webhook token")

func (r *Rail) WebhookSource() models.EventSource  { return models.RailCCBill.EventSource() }
func (r *Rail) TargetKind() rails.WebhookTargetKind { return rails.WebhookTargetPSP }
func (r *Rail) MaxBodyBytes() int64                { return maxWebhookBytes }
func (r *Rail) AcceptsURLToken() bool              { return true }

func (r *Rail) AllowSource(ctx context.Context, req rails.WebhookRequest) *rails.WebhookRefusal {
	var probe webhookauth.LiveRailProbe
	if req.LiveAccountProbe != nil {
		probe = func(ctx context.Context) (merchants.LiveRailPresence, error) {
			state, err := req.LiveAccountProbe(ctx)
			return merchants.LiveRailPresence(state), err
		}
	} else if svc := r.merchants(); svc != nil {
		account := strings.TrimSpace(req.RouteAccountID)
		probe = func(ctx context.Context) (merchants.LiveRailPresence, error) {
			return svc.ProbeLiveAccount(ctx, "ccbill", account)
		}
	}
	if !webhookauth.CCBillIPAllowed(ctx, r.deps.Log, r.deps.WebhookSources, probe, req.ClientIP) {
		return &rails.WebhookRefusal{
			Code:    billing.CodeResourceAccessDenied,
			Message: "Unauthorized webhook source",
		}
	}
	return nil
}

func (r *Rail) ExtractAccountID(req rails.WebhookRequest) (string, any, *rails.WebhookRefusal) {
	prepared, err := webhookutil.PrepareCCBill(req.Body, req.QueryEventType)
	if err != nil {
		msg := "Invalid webhook payload"
		switch {
		case errors.Is(err, webhookutil.ErrWebhookEventTypeMissing):
			msg = "Missing eventType parameter"
		case errors.Is(err, webhookutil.ErrWebhookEventTypeMismatch):
			msg = "Webhook event type mismatch"
		}
		return "", nil, &rails.WebhookRefusal{Code: billing.CodeInvalidParam, Message: msg}
	}
	accountID := extractAccountID(prepared.Body)
	if accountID == "" {
		return "", nil, &rails.WebhookRefusal{
			Code:    billing.CodeInvalidParam,
			Message: "CCBill webhook payload is missing client account identity",
		}
	}
	return accountID, prepared, nil
}

func (r *Rail) CheckCandidate(ctx context.Context, req rails.WebhookRequest, candidate rails.WebhookCandidate) (rails.WebhookCheckResult, error) {
	svc := r.merchants()
	if svc == nil {
		return rails.WebhookCheckResult{}, errors.New("merchant configuration is not wired")
	}
	tokens, err := svc.LoadCCBillWebhookTokens(ctx, candidate.MerchantID, candidate.ID)
	if err != nil {
		return rails.WebhookCheckResult{}, err
	}
	out := rails.WebhookCheckResult{Keyed: tokens.Declared}
	presented := req.URLToken
	switch {
	case !tokens.Declared || tokens.Duplicate:
		out.Err = errWebhookToken
	case presented == "" && tokens.Current != "" && tokens.Required:
		// A sibling PSP of the account without a token must not take what this
		// one refuses.
		out.Veto, out.Err = true, errWebhookToken
	case presented == "":
		out.Verified = tokens.Current != ""
	case !tokenMatches(presented, tokens.Current) && !tokenMatches(presented, tokens.Previous):
		out.Mismatch, out.Err = true, errWebhookToken
	}
	return out, nil
}

func (r *Rail) TieBreak(rails.WebhookCandidate, any) bool { return true }

func (r *Rail) MapRefusal(error) rails.WebhookRefusal {
	return rails.WebhookRefusal{
		Code:     billing.CodeAuthenticationRequired,
		Message:  "Invalid webhook token",
		Rejected: true,
	}
}

func (r *Rail) Prepare(ctx context.Context, req rails.WebhookRequest, candidate rails.WebhookCandidate, extracted, verified any) (rails.WebhookDispatchMessage, *rails.WebhookRefusal) {
	if tokenless, _ := verified.(bool); tokenless {
		logx.Or(r.deps.Log).WarnContext(ctx, "ccbill webhook accepted without its webhook token: require_webhook_token is false", "account_id", candidate.AccountID)
	}
	prepared := extracted.(webhookutil.Prepared)
	// CCBill has no signature (the source-IP allowlist and URL token
	// authenticate it), so SignatureValid stays nil: never claimed.
	return rails.WebhookDispatchMessage{
		Source:    string(models.RailCCBill),
		EventID:   prepared.EventID,
		EventType: prepared.EventType,
		Payload:   prepared.Body,
		IPAddress: req.ClientIP,
		Signature: prepared.Signature,
		PspID:     candidate.AccountID,
	}, nil
}

func (r *Rail) Apply(ctx context.Context, msg rails.WebhookDispatchMessage) error {
	d := r.dispatcher()
	if d == nil {
		return fmt.Errorf("ccbill webhook dispatcher is not wired")
	}
	return d.ApplyCCBillWebhook(ctx, msg)
}

func (r *Rail) ReplayOrphan(ctx context.Context, eventType, _ string, body json.RawMessage) error {
	d := r.dispatcher()
	if d == nil {
		return fmt.Errorf("ccbill webhook dispatcher is not wired")
	}
	return d.ReplayCCBillOrphan(ctx, eventType, body)
}

// tokenMatches compares digests, so the time taken reveals nothing of want,
// its length included.
func tokenMatches(presented, want string) bool {
	if want == "" {
		return false
	}
	a, b := sha256.Sum256([]byte(presented)), sha256.Sum256([]byte(want))
	return subtle.ConstantTimeCompare(a[:], b[:]) == 1
}

func extractAccountID(body []byte) string {
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return ""
	}
	clientAccnum := strings.TrimSpace(fmt.Sprint(payload["clientAccnum"]))
	clientSubacc := strings.TrimSpace(fmt.Sprint(payload["clientSubacc"]))
	if clientAccnum == "" || clientAccnum == "<nil>" {
		return ""
	}
	if clientSubacc == "" || clientSubacc == "<nil>" {
		return clientAccnum
	}
	return clientAccnum + "-" + clientSubacc
}
