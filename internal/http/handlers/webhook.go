package handlers

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/rails"
)

// WebhookQuery is a provider callback's query: CCBill names its event type
// there.
type WebhookQuery struct {
	EventType string `form:"eventType"`
}

// readLimitedWebhookBody reads the request body capped at maxBytes via
// http.MaxBytesReader. If the body exceeds the cap it writes a 413 response and
// returns ok=false so the caller stops before any further processing.
func readLimitedWebhookBody(r *httprequest.Request, maxBytes int64) ([]byte, bool) {
	if r.Request == nil || r.Request.Body == nil {
		return []byte{}, true
	}
	r.Request.Body = http.MaxBytesReader(r.Writer(), r.Request.Body, maxBytes)
	body, err := readRequestBody(r.Request.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			r.Log.WarnContext(r.Request.Context(), "webhook payload exceeded size limit", "max_bytes", maxBytes)
			r.ErrorCode(billing.CodeRequestBodyTooLarge, "webhook payload too large")
			return nil, false
		}
		r.ErrorCode(billing.CodeInternalError, "Failed to read request body")
		return nil, false
	}
	return body, true
}

// canonicalWebhookRail normalizes a webhook URL's rail segment to the rail (or
// event source) it names, honoring any custodian WebhookPathAliases.
func canonicalWebhookRail(reg *custodians.Registry, rail string) string {
	return reg.CanonicalWebhookSource(rail)
}

func Webhook(r *httprequest.Request) {
	var custReg *custodians.Registry
	if r.State != nil {
		custReg = r.State.Custodians
	}
	provider := canonicalWebhookRail(custReg, r.Param("rail"))
	var ingestor rails.WebhookIngestor
	hasIngestor := false
	if r.State != nil {
		ingestor, hasIngestor = webhooks.LookupIngestor(r.State.Rails, r.State.Custodians, models.EventSource(provider))
	}
	if r.Param("token") != "" && (!hasIngestor || !ingestor.AcceptsURLToken()) {
		r.ErrorCode(billing.CodeRouteNotFound, "")
		return
	}
	clientIP := r.ClientIP()
	r.Log.DebugContext(r.Request.Context(), "Received webhook", "provider", provider, "client_ip", clientIP)
	if r.State == nil || r.State.Config == nil {
		r.ErrorCode(billing.CodeServiceUnavailable, "Webhook processing is not configured")
		return
	}
	if handled, accepted := processWebhook(r, ingestor, hasIngestor, strings.TrimSpace(r.Param("account_id")), clientIP); handled {
		if accepted {
			r.SuccessJSON(WebhookReceipt{Status: "accepted"})
		}
		return
	}
	rejectWebhook(r)
}

// pinWebhookMerchantConn pins the resolved merchant's DB connection (the
// openrails.merchant_id GUC) for the rest of the dispatch and returns the
// release the caller must defer. A webhook resolves its merchant inside the
// handler, so MerchantDBConnMW cannot have pinned it. Nested calls are a
// no-op.
func pinWebhookMerchantConn(logger *slog.Logger, r *httprequest.Request, merchantID billing.MerchantID) (func(), bool) {
	if r == nil || r.State == nil || r.State.DB == nil || merchantID.IsZero() {
		return func() {}, true
	}
	ctx, release, err := r.State.DB.WithMerchantConn(merchant.WithID(r.Request.Context(), merchantID))
	if err != nil {
		logger.ErrorContext(ctx, "webhook: merchant db connection setup failed", logx.Err(err), "merchant_id", merchantID.String())
		r.ErrorCode(billing.CodeInternalError, "Webhook processing failed")
		return func() {}, false
	}
	r.Request = r.Request.WithContext(ctx)
	return release, true
}

func writeWebhookRefusal(r *httprequest.Request, refusal rails.WebhookRefusal) {
	if refusal.RejectAsUnknown {
		rejectWebhook(r)
		return
	}
	if refusal.HTTPStatus != 0 {
		r.APIError(api.NewAPIError(refusal.HTTPStatus, refusal.ErrorType, refusal.Code, refusal.Message))
		return
	}
	r.ErrorCode(refusal.Code, refusal.Message)
}

func processWebhook(r *httprequest.Request, ingestor rails.WebhookIngestor, hasIngestor bool, routeAccountID, clientIP string) (handled bool, accepted bool) {
	if routeAccountID == "" {
		r.ErrorCode(billing.CodeInvalidParam, "Webhook account_id is required")
		return true, false
	}
	if !hasIngestor {
		return false, false
	}
	req := rails.WebhookRequest{
		RouteAccountID: routeAccountID,
		URLToken:       r.Param("token"),
		ClientIP:       clientIP,
		Headers:        r.Request.Header,
	}
	// The source gate runs before the body is read.
	if refusal := ingestor.AllowSource(r.Request.Context(), req); refusal != nil {
		writeWebhookRefusal(r, *refusal)
		return true, false
	}
	if r.State == nil || r.State.Merchants == nil {
		return false, false
	}
	body, ok := readLimitedWebhookBody(r, ingestor.MaxBodyBytes())
	if !ok {
		return true, false
	}
	req.Body = body
	if ingestor.AcceptsURLToken() {
		var query WebhookQuery
		if !r.BindQuery(&query) {
			return true, false
		}
		req.QueryEventType = query.EventType
	}
	accountID, extracted, refusal := ingestor.ExtractAccountID(req)
	if refusal != nil {
		writeWebhookRefusal(r, *refusal)
		return true, false
	}
	if accountID != "" && accountID != routeAccountID {
		r.ErrorCode(billing.CodeInvalidParam, "Webhook account does not match payload")
		return true, false
	}
	if accountID == "" {
		accountID = routeAccountID
	}

	winner, verified, release, ok := routeSignedWebhook(r, ingestor, req, accountID)
	if !ok {
		return true, false
	}
	defer release()

	if ingestor.TargetKind() != rails.WebhookTargetCustodian && r.State.Merchants != nil {
		scope, found, err := r.State.Merchants.PSPScopeByID(r.Request.Context(), winner.MerchantID, winner.ID)
		if err != nil {
			r.ErrorCode(billing.CodeServiceUnavailable, "Merchant configuration unavailable")
			return true, false
		}
		if found && scope.Archived {
			r.SuccessJSON(WebhookReceipt{Status: "ignored"})
			return true, false
		}
	}

	dispatchMsg, refusal := ingestor.Prepare(r.Request.Context(), req, winner, extracted, verified)
	if refusal != nil {
		if refusal.Rejected {
			r.State.WebhookLiveness.Rejected(r.Request.Context())
		}
		writeWebhookRefusal(r, *refusal)
		return true, false
	}
	r.State.WebhookLiveness.Accepted(r.Request.Context())
	if r.State.WebhookDispatcher == nil {
		r.ErrorCode(billing.CodeInternalError, "Webhook processing unavailable")
		return true, false
	}
	msg := &webhooks.WebhookMessage{
		Rail:               dispatchMsg.Source,
		EventID:            dispatchMsg.EventID,
		EventType:          dispatchMsg.EventType,
		Payload:            dispatchMsg.Payload,
		IPAddress:          dispatchMsg.IPAddress,
		Signature:          dispatchMsg.Signature,
		SigningSecret:      dispatchMsg.SigningSecret,
		SignatureValid:     dispatchMsg.SignatureValid,
		ReceivedAt:         time.Now(), //openrails:clock webhook receipt time
		PspID:              dispatchMsg.PspID,
		CustodianAccountID: dispatchMsg.CustodianAccountID,
	}
	if err := r.State.WebhookDispatcher.Process(r.Request.Context(), msg); err != nil {
		if code := webhooks.WebhookRefusalCode(err); code != "" {
			r.SuccessJSON(WebhookReceipt{Status: "refused", Code: &code})
			return true, false
		}
		if webhooks.IsWebhookErrorNonRetryable(err) {
			return true, true
		}
		r.Log.ErrorContext(r.Request.Context(), "merchant webhook processing failed", logx.Err(err), "source", dispatchMsg.Source)
		r.ErrorCode(billing.CodeInternalError, "Webhook processing failed")
		return true, false
	}
	return true, true
}

func resolveWebhookCandidates(ctx context.Context, r *httprequest.Request, ingestor rails.WebhookIngestor, accountID string) ([]rails.WebhookCandidate, error) {
	source := string(ingestor.WebhookSource())
	if ingestor.TargetKind() == rails.WebhookTargetCustodian {
		custs, err := r.State.Merchants.ResolveCustodiansByIdentity(ctx, source, accountID)
		if err != nil {
			return nil, err
		}
		out := make([]rails.WebhookCandidate, 0, len(custs))
		for _, c := range custs {
			out = append(out, rails.WebhookCandidate{
				ID:          c.ID,
				MerchantID:  c.MerchantID,
				Rail:        c.Kind,
				Environment: c.Environment,
				AccountID:   c.AccountID,
			})
		}
		return out, nil
	}
	psps, err := r.State.Merchants.ResolvePSPsByAccount(ctx, source, accountID)
	if err != nil {
		return nil, err
	}
	out := make([]rails.WebhookCandidate, 0, len(psps))
	for _, p := range psps {
		out = append(out, rails.WebhookCandidate{
			ID:          p.ID,
			MerchantID:  p.MerchantID,
			Rail:        p.Rail,
			Environment: p.Environment,
			AccountID:   p.AccountID,
		})
	}
	return out, nil
}

// pinCandidateContext pins the candidate's merchant and id. A custodian pins
// no PSP id: it may back several PSPs, and its event is about the instrument,
// so anything enqueued for it is custodian-addressed, never one of its PSPs.
func pinCandidateContext(ctx context.Context, targetKind rails.WebhookTargetKind, cand rails.WebhookCandidate) context.Context {
	ctx = merchant.WithID(ctx, cand.MerchantID)
	if targetKind == rails.WebhookTargetCustodian {
		return db.WithCustodianID(ctx, cand.ID)
	}
	return db.WithPSPID(ctx, cand.ID)
}

// routeSignedWebhook resolves the PSP or custodian an account-routed delivery
// belongs to and pins the winner's merchant, its id and the merchant's DB
// connection; release must be deferred (see pinWebhookMerchantConn). An
// account may be a live and a non-live PSP (a Stripe acct_ is both), and a
// custodian tenant one in each money class, so the delivery belongs to the one
// whose secrets verify it: every candidate is checked, one none verifies is
// refused, and one several verify is attributed by TieBreak or not at all.
func routeSignedWebhook(r *httprequest.Request, ingestor rails.WebhookIngestor, req rails.WebhookRequest, accountID string) (rails.WebhookCandidate, any, func(), bool) {
	noop := func() {}
	ctx := r.Request.Context()
	source := string(ingestor.WebhookSource())
	isCustodian := ingestor.TargetKind() == rails.WebhookTargetCustodian
	fields := []any{"rail", source, "account_id", accountID}
	resolutionMsg := "PSP resolution failed"
	if isCustodian {
		fields = []any{"custodian", source, "account_id", accountID}
		resolutionMsg = "Custodian resolution failed"
	}

	candidates, err := resolveWebhookCandidates(ctx, r, ingestor, accountID)
	if err != nil {
		r.Log.With(fields...).ErrorContext(ctx, "webhook resolution failed", logx.Err(err))
		r.ErrorCode(billing.CodeInternalError, resolutionMsg)
		return rails.WebhookCandidate{}, nil, noop, false
	}
	if len(candidates) == 0 {
		r.State.WebhookLiveness.Unresolved(ctx, source)
		rejectWebhook(r)
		return rails.WebhookCandidate{}, nil, noop, false
	}

	checks := make([]rails.WebhookCheckResult, len(candidates))
	var won []int
	vetoed := -1
	for i, cand := range candidates {
		c, err := ingestor.CheckCandidate(merchant.WithID(ctx, cand.MerchantID), req, cand)
		if err != nil {
			if errors.Is(err, merchants.ErrConfigUnavailable) {
				r.ErrorCode(billing.CodeServiceUnavailable, "Merchant configuration temporarily unavailable, retry")
			} else {
				r.Log.With(fields...).ErrorContext(ctx, "merchant webhook: load secrets failed", logx.Err(err))
				r.ErrorCode(billing.CodeInternalError, "Credential load failed")
			}
			return rails.WebhookCandidate{}, nil, noop, false
		}
		checks[i] = c
		if c.Veto && vetoed < 0 {
			vetoed = i
		}
		if c.Err == nil {
			won = append(won, i)
		}
	}
	if vetoed >= 0 {
		won = nil
	}
	if len(won) > 1 {
		won = slices.DeleteFunc(won, func(i int) bool { return !ingestor.TieBreak(candidates[i], checks[i].Verified) })
	}

	switch len(won) {
	case 1:
		cand := candidates[won[0]]
		r.Request = r.Request.WithContext(pinCandidateContext(ctx, ingestor.TargetKind(), cand))
		release, ok := pinWebhookMerchantConn(r.Log, r, cand.MerchantID)
		if !ok {
			return rails.WebhookCandidate{}, nil, noop, false
		}
		return cand, checks[won[0]].Verified, release, true
	case 0:
		report := -1
		for i, c := range checks {
			if c.Keyed && (report < 0 || checks[report].Mismatch && !c.Mismatch) {
				report = i
			}
		}
		if vetoed >= 0 {
			report = vetoed
		}
		if report < 0 {
			warnUndeclaredWebhook(r.Log, source, accountID)
			report = 0
		}
		refusal := ingestor.MapRefusal(ctx, checks[report].Err)
		if refusal.Rejected {
			for _, cand := range candidates {
				r.State.WebhookLiveness.Rejected(pinCandidateContext(ctx, ingestor.TargetKind(), cand))
			}
		}
		writeWebhookRefusal(r, refusal)
		return rails.WebhookCandidate{}, nil, noop, false
	default:
		r.Log.With(fields...).ErrorContext(ctx, "webhook refused: the delivery verifies for multiple candidates, so it cannot be attributed unambiguously")
		r.ErrorCode(billing.CodeInternalError, resolutionMsg)
		return rails.WebhookCandidate{}, nil, noop, false
	}
}

func readRequestBody(body io.ReadCloser) ([]byte, error) {
	if body == nil {
		return []byte{}, nil
	}
	defer body.Close()
	return io.ReadAll(body)
}

// warnUndeclaredWebhook says why an event for one of the merchant's accounts
// is refused: no declared credentials verify it, so it is never recorded.
func warnUndeclaredWebhook(logger *slog.Logger, rail, accountID string) {
	logger.Warn("webhook refused: the account has no declared webhook signing secret (undeclared or missing), so its events are not recorded", "rail", rail, "account_id", accountID)
}

// rejectWebhook answers an unknown account, an unconfigured secret and a bad
// signature identically, so a webhook route never reveals which provider
// accounts a deployment serves.
func rejectWebhook(r *httprequest.Request) {
	r.ErrorCode(billing.CodeAuthenticationRequired, "Invalid webhook signature")
}

// WebhookReceipt answers a provider's webhook: accepted, or refused with the
// registered code of a refusal the provider should not retry.
type WebhookReceipt struct {
	Status string  `json:"status"`
	Code   *string `json:"code"`
}
