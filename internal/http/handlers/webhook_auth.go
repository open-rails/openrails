package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/shared/iputil"
)

// LiveRailProbe answers "is this live?": the CCBill account a webhook names,
// or a request's merchant. A nil probe, an error, or LiveRailUnknown all mean
// "assume yes".
type LiveRailProbe func(ctx context.Context) (merchants.LiveRailPresence, error)

// CCBillIPAllowed is the CCBill webhook source-IP gate. CCBill signs nothing,
// so the source IP is this rail's only transport authentication.
//
// Accepted when EITHER:
//  1. the source is inside CCBill's documented ranges, or
//  2. both hold: the source is in sources (Deps.ProviderEndpoints'
//     CCBillWebhookSources), and the database proves the account the
//     webhook names moves no money.
//
// Anything unproven (no probe, probe error, LiveRailUnknown) refuses.
func CCBillIPAllowed(ctx context.Context, logger *slog.Logger, sources []string, probe LiveRailProbe, clientIP string) bool {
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

var (
	errWebhookEventIDMissing      = errors.New("missing webhook event id")
	errWebhookEventTypeMissing    = errors.New("missing webhook event type")
	errWebhookPayloadInvalid      = errors.New("invalid webhook payload")
	errWebhookEventTypeMismatch   = errors.New("webhook event type mismatch")
	errWebhookSignatureInvalid    = errors.New("invalid webhook signature")
	errWebhookSignatureMissing    = errors.New("missing webhook signature")
	errWebhookSignatureRequired   = errors.New("webhook signature required")
	errNMIWebhookSecretMissing    = errors.New("nmi webhook secret not configured")
	errNMIWebhookSignatureMissing = errors.New("missing webhook signature")
	errNMIWebhookSignatureInvalid = errors.New("invalid webhook signature")
)

type preparedWebhook struct {
	Rail              string
	EventID           string
	EventType         string
	Body              []byte
	Signature         string
	SignatureVerified bool
}

// canonicalWebhookRail normalizes a webhook URL's rail segment to the rail (or
// event source) it names.
func canonicalWebhookRail(rail string) string {
	rail = strings.Trim(strings.ToLower(rail), " /")
	// A Basis Theory event's source is the custodian itself, not a rail.
	if rail == "basistheory" {
		return string(models.EventSourceBasisTheory)
	}
	return rail
}

func prepareCCBillWebhook(body []byte, eventType string) (preparedWebhook, error) {
	normalizedBody, err := normalizeCCBillPayload(body)
	if err != nil {
		return preparedWebhook{}, fmt.Errorf("%w: %v", errWebhookPayloadInvalid, err)
	}

	eventType = strings.TrimSpace(eventType)
	if eventType == "" {
		return preparedWebhook{}, errWebhookEventTypeMissing
	}
	if bodyEventType, ok, err := ccbillBodyEventType(normalizedBody); err != nil {
		return preparedWebhook{}, fmt.Errorf("%w: %v", errWebhookPayloadInvalid, err)
	} else if ok && !strings.EqualFold(strings.TrimSpace(bodyEventType), eventType) {
		return preparedWebhook{}, fmt.Errorf("%w: query eventType %q does not match body eventType %q", errWebhookEventTypeMismatch, eventType, bodyEventType)
	}

	return preparedWebhook{
		Rail:      subscriptions.RailCCBill,
		EventType: eventType,
		Body:      normalizedBody,
	}, nil
}

func ccbillBodyEventType(body []byte) (string, bool, error) {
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

func prepareStripeWebhook(body []byte, secret, header string, tolerance time.Duration) (preparedWebhook, error) {
	if strings.TrimSpace(secret) == "" {
		return preparedWebhook{}, errWebhookSignatureRequired
	}

	header = strings.TrimSpace(header)
	if header == "" {
		return preparedWebhook{}, errWebhookSignatureMissing
	}

	if err := webhooks.VerifyStripe(secret, header, body, tolerance); err != nil {
		return preparedWebhook{}, fmt.Errorf("%w: %v", errWebhookSignatureInvalid, err)
	}

	eventID, eventType, err := parseStripeEventMeta(body)
	if err != nil {
		return preparedWebhook{}, fmt.Errorf("%w: %v", errWebhookPayloadInvalid, err)
	}

	return preparedWebhook{
		Rail:              subscriptions.RailStripe,
		EventID:           eventID,
		EventType:         eventType,
		Body:              body,
		Signature:         header,
		SignatureVerified: true,
	}, nil
}

func prepareNMIWebhook(rail string, body []byte, secret, header string) (preparedWebhook, error) {
	signature, err := validateNMISignature(secret, body, header)
	if err != nil {
		return preparedWebhook{}, err
	}

	var payload struct {
		EventID   string `json:"event_id"`
		EventType string `json:"event_type"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return preparedWebhook{}, fmt.Errorf("%w: %v", errWebhookPayloadInvalid, err)
	}

	payload.EventID = strings.TrimSpace(payload.EventID)
	if payload.EventID == "" {
		return preparedWebhook{}, errWebhookEventIDMissing
	}

	return preparedWebhook{
		// The caller canonicalizes the rail segment before it gets here.
		Rail:              strings.ToLower(strings.TrimSpace(rail)),
		EventID:           payload.EventID,
		EventType:         strings.TrimSpace(payload.EventType),
		Body:              body,
		Signature:         signature,
		SignatureVerified: true,
	}, nil
}

func parseStripeEventMeta(body []byte) (string, string, error) {
	var payload struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", "", err
	}
	if strings.TrimSpace(payload.ID) == "" || strings.TrimSpace(payload.Type) == "" {
		return "", "", fmt.Errorf("missing event id or type")
	}
	return payload.ID, payload.Type, nil
}

func normalizeCCBillPayload(body []byte) ([]byte, error) {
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

func validateNMISignature(secret string, body []byte, phpHeader string) (string, error) {
	if strings.TrimSpace(secret) == "" {
		return "", errNMIWebhookSecretMissing
	}

	phpHeader = strings.TrimSpace(phpHeader)
	if phpHeader != "" {
		if err := webhooks.VerifyNMI(secret, phpHeader, body); err != nil {
			return "", fmt.Errorf("%w: %v", errNMIWebhookSignatureInvalid, err)
		}
		return phpHeader, nil
	}

	return "", errNMIWebhookSignatureMissing
}
