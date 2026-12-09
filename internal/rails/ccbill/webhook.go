package ccbill

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"slices"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db/models"
	ccbillint "github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/iputil"
)

// maxWebhookBytes caps a delivery: CCBill form posts carry many customer and
// transaction fields.
const maxWebhookBytes int64 = 16 << 10 // 16 KiB

var (
	errWebhookToken             = errors.New("invalid ccbill webhook token")
	errWebhookPayloadInvalid    = errors.New("invalid webhook payload")
	errWebhookEventTypeMissing  = errors.New("missing webhook event type")
	errWebhookEventTypeMismatch = errors.New("webhook event type mismatch")
)

// delivery is a well-formed CCBill delivery: CCBill signs nothing.
type delivery struct {
	EventType string
	Body      []byte
}

func (r *Rail) WebhookSource() models.EventSource   { return models.RailCCBill.EventSource() }
func (r *Rail) TargetKind() rails.WebhookTargetKind { return rails.WebhookTargetPSP }
func (r *Rail) MaxBodyBytes() int64                 { return maxWebhookBytes }
func (r *Rail) AcceptsURLToken() bool               { return true }

// AllowSource is CCBill's source-IP gate: CCBill signs nothing, so the source
// address is this rail's only transport authentication.
func (r *Rail) AllowSource(ctx context.Context, req rails.WebhookRequest) *rails.WebhookRefusal {
	if !sourceAllowed(ctx, logx.Or(r.deps.Log), r.deps.WebhookSources, r.liveAccountProbe(req.RouteAccountID), req.ClientIP) {
		return &rails.WebhookRefusal{
			Code:    billing.CodeResourceAccessDenied,
			Message: "Unauthorized webhook source",
		}
	}
	return nil
}

// liveProbe answers whether the CCBill account a webhook names is live.
type liveProbe func(ctx context.Context) (merchants.LiveRailPresence, error)

// liveAccountProbe asks the merchants service whether account moves real
// money; nil (no merchants service) fails the gate closed.
func (r *Rail) liveAccountProbe(account string) liveProbe {
	svc := r.merchants()
	if svc == nil {
		return nil
	}
	account = strings.TrimSpace(account)
	return func(ctx context.Context) (merchants.LiveRailPresence, error) {
		return svc.ProbeLiveAccount(ctx, string(models.RailCCBill), account)
	}
}

// sourceAllowed accepts a delivery when EITHER:
//  1. the source is inside CCBill's documented ranges, or
//  2. both hold: the source is in sources (Deps.ProviderEndpoints'
//     CCBillWebhookSources), and the database proves the account the
//     webhook names moves no money.
//
// Anything unproven (no probe, probe error, LiveRailUnknown) refuses.
func sourceAllowed(ctx context.Context, logger *slog.Logger, sources []string, probe liveProbe, clientIP string) bool {
	if iputil.IsValidCCBillIP(logger, clientIP) {
		return true
	}
	if !iputil.IPInAnyCIDR(clientIP, sources) {
		return false
	}
	// Log only the parsed form: validates the header-derived value (no log
	// injection) and never echoes raw request bytes.
	logIP := "invalid"
	if ip := net.ParseIP(strings.TrimSpace(clientIP)); ip != nil {
		logIP = ip.String()
	}
	if probe == nil {
		logger.WarnContext(ctx, "ccbill webhook: declared allowlist entry refused - no account probe available", "client_ip", logIP)
		return false
	}
	presence, err := probe(ctx)
	if err != nil {
		logger.WarnContext(ctx, "ccbill webhook: account probe failed; refusing declared allowlist entry", logx.Err(err), "client_ip", logIP)
		return false
	}
	if presence != merchants.LiveRailAbsent {
		logger.WarnContext(ctx, "ccbill webhook: declared allowlist entry refused - the account is live or could not be ruled out", "client_ip", logIP, "live_psps", presence.String())
		return false
	}
	logger.DebugContext(ctx, "ccbill webhook: declared allowlist entry accepted - a sandbox account", "client_ip", logIP)
	return true
}

func (r *Rail) ExtractAccountID(req rails.WebhookRequest) (string, any, *rails.WebhookRefusal) {
	prepared, err := readDelivery(req.Body, req.QueryEventType)
	if err != nil {
		msg := "Invalid webhook payload"
		switch {
		case errors.Is(err, errWebhookEventTypeMissing):
			msg = "Missing eventType parameter"
		case errors.Is(err, errWebhookEventTypeMismatch):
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
	hasCurrent := tokens.HasCurrent()
	switch {
	case !tokens.Declared || tokens.Duplicate:
		out.Err = errWebhookToken
	case presented == "" && hasCurrent && tokens.Required:
		// A sibling PSP of the account without a token must not take what this
		// one refuses.
		out.Veto, out.Err = true, errWebhookToken
	case presented == "":
		out.Verified = hasCurrent
	default:
		if _, ok := tokens.Ring.Verify(presented, tokens.Now); !ok {
			out.Mismatch, out.Err = true, errWebhookToken
		}
	}
	return out, nil
}

func (r *Rail) TieBreak(rails.WebhookCandidate, any) bool { return true }

func (r *Rail) MapRefusal(context.Context, error) rails.WebhookRefusal {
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
	prepared := extracted.(delivery)
	if svc := r.merchants(); svc != nil {
		if scope, found, err := svc.PSPScopeByID(ctx, candidate.MerchantID, candidate.ID); err == nil && found {
			subaccounts, _, subErr := config.CCBillSubaccounts(scope.Settings)
			if subErr == nil && len(subaccounts) > 0 {
				subacc := extractSubaccount(prepared.Body)
				if subacc == "" || !slices.Contains(subaccounts, subacc) {
					return rails.WebhookDispatchMessage{}, &rails.WebhookRefusal{
						Code:     billing.CodeInvalidParam,
						Message:  "CCBill webhook clientSubacc is not configured for this account",
						Rejected: true,
					}
				}
			}
		}
	}
	// CCBill has no signature (the source-IP allowlist and URL token
	// authenticate it), so SignatureValid stays nil: never claimed.
	return rails.WebhookDispatchMessage{
		Source:    string(models.RailCCBill),
		EventType: prepared.EventType,
		Payload:   prepared.Body,
		IPAddress: req.ClientIP,
		PspID:     candidate.AccountID,
	}, nil
}

// Apply builds the CCBill webhook service from the dispatcher and runs it.
// The CCBill client is built per merchant at dispatch time: the ctx merchant
// plus the routed account id resolve through RailConfigs. An unarmed rail or
// a resolution failure rejects the webhook, retryably, so the provider
// redelivers once the rail is armed; never default-allow.
func (r *Rail) Apply(ctx context.Context, dispatcher any, msg rails.WebhookDispatchMessage) error {
	d, ok := dispatcher.(*webhooks.WebhookDispatcher)
	if !ok || d == nil {
		return fmt.Errorf("ccbill webhook dispatcher is required")
	}
	service, err := newWebhookService(ctx, d, msg.PspID, CCBillWebhookEvent{EventType: CCBillWebhookEventType(msg.EventType), EventBody: json.RawMessage(msg.Payload)}, d.Log)
	if err != nil {
		return err
	}
	return service.HandleCCBillWebhook(ctx)
}

// ReplayOrphan replays a kept CCBill webhook event.
func (r *Rail) ReplayOrphan(ctx context.Context, dispatcher any, eventType, _ string, body json.RawMessage) error {
	d, ok := dispatcher.(*webhooks.WebhookDispatcher)
	if !ok || d == nil {
		return fmt.Errorf("ccbill webhook dispatcher is required")
	}
	account, err := d.PSPAccount(ctx)
	if err != nil {
		return err
	}
	service, err := newWebhookService(ctx, d, account, CCBillWebhookEvent{EventType: CCBillWebhookEventType(eventType), EventBody: body}, d.Log)
	if err != nil {
		return err
	}
	return service.handleCCBillWebhookDispatch(ctx)
}

func newWebhookService(ctx context.Context, d *webhooks.WebhookDispatcher, accountID string, data CCBillWebhookEvent, log *slog.Logger) (*CCBillWebhookService, error) {
	if d.RailConfigs == nil {
		return nil, fmt.Errorf("ccbill webhook rejected: rail resolution is not configured")
	}
	proc, err := d.RailConfigs.RailConfig(ctx, string(models.RailCCBill), accountID)
	if err != nil {
		return nil, fmt.Errorf("ccbill webhook rejected: %w", err)
	}
	ccbillConfig := proc.CCBill
	if ccbillConfig == nil || ccbillConfig.ClientAccNum == "" || len(ccbillConfig.Subaccounts) == 0 {
		return nil, fmt.Errorf("ccbill webhook rejected: armed account %q is missing client_accnum or configured subaccounts", proc.EffectiveAccountID())
	}
	data.EventBody = canonicalCCBillTransaction(data.EventBody)
	return &CCBillWebhookService{
		Clock:                        d.Clock,
		Data:                         data,
		DB:                           d.DB,
		CCBillClient:                 ccbillint.NewRESTClient(ccbillConfig),
		ProductService:               d.ProductService,
		PriceService:                 d.PriceService,
		SubscriptionRepo:             d.SubscriptionRepo,
		SubscriptionLifecycleService: d.SubscriptionLifecycleService,
		ProfileRepo:                  d.ProfileRepo,
		PaymentService:               d.PaymentService,
		DeduplicationService:         d.DeduplicationService,
		Collector:                    d.Collector,
		Disputes:                     d.Disputes,
		Log:                          log,
	}, nil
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
	fields["transactionId"], _ = json.Marshal(ccbillint.TransactionID(id))
	out, err := json.Marshal(fields)
	if err != nil {
		return body
	}
	return out
}

func extractAccountID(body []byte) string {
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return ""
	}
	clientAccnum := strings.TrimSpace(fmt.Sprint(payload["clientAccnum"]))
	if clientAccnum == "" || clientAccnum == "<nil>" {
		return ""
	}
	return clientAccnum
}

func extractSubaccount(body []byte) string {
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return ""
	}
	subacc := strings.TrimSpace(fmt.Sprint(payload["clientSubacc"]))
	if subacc == "" || subacc == "<nil>" {
		return ""
	}
	return subacc
}

// readDelivery normalizes a CCBill body (a form post becomes JSON) and checks
// the query's event type against the body's.
func readDelivery(body []byte, eventType string) (delivery, error) {
	normalizedBody, err := normalizePayload(body)
	if err != nil {
		return delivery{}, fmt.Errorf("%w: %v", errWebhookPayloadInvalid, err)
	}
	eventType = strings.TrimSpace(eventType)
	if eventType == "" {
		return delivery{}, errWebhookEventTypeMissing
	}
	if bodyEventType, ok, err := bodyEventType(normalizedBody); err != nil {
		return delivery{}, fmt.Errorf("%w: %v", errWebhookPayloadInvalid, err)
	} else if ok && !strings.EqualFold(strings.TrimSpace(bodyEventType), eventType) {
		return delivery{}, fmt.Errorf("%w: query eventType %q does not match body eventType %q", errWebhookEventTypeMismatch, eventType, bodyEventType)
	}
	return delivery{EventType: eventType, Body: normalizedBody}, nil
}

func bodyEventType(body []byte) (string, bool, error) {
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		return "", false, nil
	}
	var payload map[string]interface{}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", false, err
	}
	value, ok := payload["eventType"]
	if !ok || value == nil {
		return "", false, nil
	}
	return strings.TrimSpace(fmt.Sprint(value)), true, nil
}

func normalizePayload(body []byte) ([]byte, error) {
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		return body, nil
	}
	if body[0] == '{' || body[0] == '[' {
		return body, nil
	}
	values, err := url.ParseQuery(string(body))
	if err != nil {
		return nil, err
	}
	payload := make(map[string]string, len(values))
	for key, val := range values {
		if len(val) > 0 {
			payload[key] = val[0]
		}
	}
	return json.Marshal(payload)
}
