package shipping

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

const (
	webhookHeaderID        = "webhook-id"
	webhookHeaderTimestamp = "webhook-timestamp"
	webhookHeaderSignature = "webhook-signature"
	maxWebhookResponseSize = 1 << 20 // 1 MiB
)

// WebhookCalculator implements billing.ShippingCalculator over a standalone
// Standard-Webhooks-signed HTTP POST endpoint for deployments without a custom
// in-process Go ShippingCalculator.
type WebhookCalculator struct {
	url           string
	signingSecret string
	timeout       time.Duration
	client        *http.Client
	now           func() time.Time
}

// WebhookOption configures optional test/transport overrides on WebhookCalculator.
type WebhookOption func(*WebhookCalculator)

var (
	webhookTransportOnce sync.Once
	webhookTransport     *http.Transport
)

// sharedWebhookTransport returns the single SSRF-guarded transport shared by
// shipping webhook calculators so per-quote PrecomputeExternalShipping calls
// pool connections instead of leaking idle transports.
func sharedWebhookTransport() *http.Transport {
	webhookTransportOnce.Do(func() {
		webhookTransport = config.EndpointPolicy.Transport(10 * time.Second)
	})
	return webhookTransport
}

// WithWebhookHTTPClient overrides the HTTP client used by WebhookCalculator
// (defaults to a client using config.EndpointPolicy over a shared transport).
func WithWebhookHTTPClient(client *http.Client) WebhookOption {
	return func(w *WebhookCalculator) {
		if client != nil {
			w.client = client
		}
	}
}

// WithWebhookClock overrides the clock used for webhook-timestamp signing.
func WithWebhookClock(now func() time.Time) WebhookOption {
	return func(w *WebhookCalculator) {
		if now != nil {
			w.now = now
		}
	}
}

// NewWebhookCalculator constructs a signed HTTP shipping calculator from a
// validated ShippingWebhookConfig.
func NewWebhookCalculator(cfg billing.ShippingWebhookConfig, opts ...WebhookOption) (*WebhookCalculator, error) {
	norm, err := ValidateWebhookConfig(&cfg, "shipping.webhook")
	if err != nil {
		return nil, err
	}
	timeout := time.Duration(norm.TimeoutSeconds) * time.Second
	w := &WebhookCalculator{
		url:           norm.URL,
		signingSecret: norm.SigningSecret,
		timeout:       timeout,
		now:           time.Now, //openrails:clock default signing timestamp when no clock is supplied
	}
	for _, opt := range opts {
		if opt != nil {
			opt(w)
		}
	}
	if w.client == nil {
		w.client = config.EndpointPolicy.ClientWithTransport(timeout, sharedWebhookTransport())
	}
	return w, nil
}

// Quote POSTs req as JSON signed with Standard Webhooks HMAC-SHA256 headers
// (webhook-id, webhook-timestamp, webhook-signature) and decodes the
// ShippingQuoteResult JSON response.
func (w *WebhookCalculator) Quote(ctx context.Context, req billing.ShippingQuoteRequest) (billing.ShippingQuoteResult, error) {
	if w == nil {
		return billing.ShippingQuoteResult{}, errors.New("shipping webhook: nil calculator")
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return billing.ShippingQuoteResult{}, fmt.Errorf("shipping webhook: marshal request: %w", err)
	}
	msgID := "msg_" + uuidutil.NewV7().String()
	ts := w.now().UTC()
	sig := billing.SignStandardWebhook(msgID, ts, payload, w.signingSecret)
	if sig == "" {
		return billing.ShippingQuoteResult{}, errors.New("shipping webhook: failed to sign request")
	}

	callCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		callCtx, cancel = context.WithTimeout(ctx, w.timeout)
		defer cancel()
	}

	httpReq, err := http.NewRequestWithContext(callCtx, http.MethodPost, w.url, bytes.NewReader(payload))
	if err != nil {
		return billing.ShippingQuoteResult{}, fmt.Errorf("shipping webhook: build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("User-Agent", "OpenRails-Shipping/1.0")
	httpReq.Header.Set(webhookHeaderID, msgID)
	httpReq.Header.Set(webhookHeaderTimestamp, strconv.FormatInt(ts.Unix(), 10))
	httpReq.Header.Set(webhookHeaderSignature, sig)

	resp, err := w.client.Do(httpReq)
	if err != nil {
		return billing.ShippingQuoteResult{}, fmt.Errorf("shipping webhook: post failed: %w", err)
	}
	defer resp.Body.Close()

	limited := io.LimitReader(resp.Body, maxWebhookResponseSize+1)
	body, err := io.ReadAll(limited)
	if err != nil {
		return billing.ShippingQuoteResult{}, fmt.Errorf("shipping webhook: read response: %w", err)
	}
	if len(body) > maxWebhookResponseSize {
		return billing.ShippingQuoteResult{}, fmt.Errorf("shipping webhook: response exceeds %d bytes", maxWebhookResponseSize)
	}
	if resp.StatusCode != http.StatusOK {
		return billing.ShippingQuoteResult{}, fmt.Errorf("shipping webhook: unexpected status %d", resp.StatusCode)
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return billing.ShippingQuoteResult{}, errors.New("shipping webhook: empty response body")
	}

	var result billing.ShippingQuoteResult
	if err := json.Unmarshal(body, &result); err != nil {
		return billing.ShippingQuoteResult{}, fmt.Errorf("shipping webhook: decode response: %w", err)
	}
	// Strip surrounding whitespace on quote_id before handing to parseExternalResult.
	result.QuoteID = strings.TrimSpace(result.QuoteID)
	return result, nil
}
