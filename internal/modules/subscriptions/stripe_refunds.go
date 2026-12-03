package subscriptions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/railresolve"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

var ErrStripeRefundTargetMissing = errors.New("stripe refundable transaction id is missing")

// StripeRefundMetadataKey tags every refund OpenRails creates with the intent
// ledger idempotency key, so the verifier can re-find the refund via reads
// (GET /v1/refunds) when the create's outcome was ambiguous.
const StripeRefundMetadataKey = "openrails_idempotency_key"

// StripeAPICallError is a non-2xx response from the Stripe API: the request
// definitively reached Stripe and was answered. StatusCode lets money-mover
// intent handlers classify the failure (4xx clean refusal vs 429 throttling
// vs 5xx ambiguity) instead of guessing from message text.
type StripeAPICallError struct {
	StatusCode int
	Message    string
	// Type and Code are Stripe's error.type and error.code.
	Type, Code string
}

func (e *StripeAPICallError) Error() string { return e.Message }

// KeyConflict reports Stripe refusing the request over its idempotency key:
// another request with the key is executing (409 idempotency_key_in_use) or
// the key names other parameters (idempotency_error). Neither says what the
// key's own request did.
func (e *StripeAPICallError) KeyConflict() bool {
	return e.StatusCode == http.StatusConflict || e.Code == "idempotency_key_in_use" || e.Type == "idempotency_error"
}

// stripeCallError is the typed error of a Stripe answer of status with body.
func stripeCallError(status int, body []byte, fallback string) *StripeAPICallError {
	var out struct {
		Error struct {
			Type string `json:"type"`
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &out)
	msg := ParseStripeAPIError(body)
	if msg == "" {
		msg = fallback
	}
	return &StripeAPICallError{StatusCode: status, Message: msg, Type: out.Error.Type, Code: out.Error.Code}
}

type StripeRefundService struct {
	StripeClients *stripeapi.Factory
	Config        *billing.Config
	Rails         railresolve.Source
}

type RefundParams struct {
	ChargeID string
	// Amount is Stripe minor units; 0 = full refund.
	Amount         moneyutil.Cents
	Reason         string
	IdempotencyKey string
}

type RefundResult struct {
	ID            string            `json:"id"`
	Amount        int64             `json:"amount"`
	Currency      string            `json:"currency"`
	ChargeID      string            `json:"charge"`
	PaymentIntent string            `json:"payment_intent"`
	Status        string            `json:"status"`
	Reason        string            `json:"reason"`
	FailureReason string            `json:"failure_reason"`
	Metadata      map[string]string `json:"metadata"`
}

func (s *StripeRefundService) CreateRefund(ctx context.Context, params RefundParams) (*RefundResult, error) {
	if s == nil {
		return nil, fmt.Errorf("stripe refund service is not initialized")
	}
	_, secretKey, err := RequireStripeSecretKey(ctx, s.Rails)
	if err != nil {
		return nil, err
	}

	chargeID := strings.TrimSpace(params.ChargeID)
	if chargeID == "" {
		return nil, errors.New("charge_id or payment_intent_id is required")
	}

	values := url.Values{}
	if strings.HasPrefix(chargeID, "pi_") {
		values.Set("payment_intent", chargeID)
	} else {
		values.Set("charge", chargeID)
	}
	if params.Amount > 0 {
		values.Set("amount", strconv.FormatInt(int64(params.Amount), 10))
	}

	reason := strings.TrimSpace(params.Reason)
	if reason != "" {
		switch reason {
		case "duplicate", "fraudulent", "requested_by_customer":
			values.Set("reason", reason)
		default:
			values.Set("reason", "requested_by_customer")
		}
	}

	idempotencyKey := strings.TrimSpace(params.IdempotencyKey)
	if idempotencyKey == "" {
		idempotencyKey = StripeRefundIdempotencyKey(chargeID, int64(params.Amount), reason)
	}
	// Metadata mirror of the idempotency key: the Idempotency-Key header
	// dedupes the WRITE, the metadata makes the refund re-findable via reads.
	values.Set("metadata["+StripeRefundMetadataKey+"]", idempotencyKey)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, stripeapi.APIBase+"/v1/refunds", strings.NewReader(values.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+secretKey)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	stripeapi.SetIdempotencyKey(req, idempotencyKey)

	client := s.StripeClients.Client(30 * time.Second)
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("stripe refund request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read stripe refund response: %w", err)
	}
	if resp.StatusCode >= 400 {
		return nil, stripeCallError(resp.StatusCode, body, fmt.Sprintf("stripe refund failed (%d)", resp.StatusCode))
	}

	var result RefundResult
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("failed to parse stripe refund response: %w", err)
	}

	return &result, nil
}

// StripeRefundIdempotencyKey content-addresses one logical refund: the same
// (charge, amount, reason) is one provider mutation, however many times it is
// asked for. This is both the Stripe Idempotency-Key default and the intent
// ledger idempotency_key for stripe_refund intents.
func StripeRefundIdempotencyKey(chargeID string, amount int64, reason string) string {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "unspecified"
	}
	return fmt.Sprintf("openrails-refund:%s:%d:%s", strings.TrimSpace(chargeID), amount, reason)
}

func ResolveStripeRefundTarget(payment *models.Payment) (string, error) {
	if chargeID := strings.TrimSpace(metadataStringValue(payment.Metadata, "stripe_charge_id")); strings.HasPrefix(chargeID, "ch_") {
		return chargeID, nil
	}
	if paymentIntentID := strings.TrimSpace(metadataStringValue(payment.Metadata, "stripe_payment_intent_id")); strings.HasPrefix(paymentIntentID, "pi_") {
		return paymentIntentID, nil
	}

	transactionID := strings.TrimSpace(payment.TransactionID)
	if strings.HasPrefix(transactionID, "ch_") || strings.HasPrefix(transactionID, "pi_") {
		return transactionID, nil
	}

	return "", fmt.Errorf("%w: payment %s requires Stripe charge/payment_intent id (ch_... or pi_...) in metadata or transaction_id", ErrStripeRefundTargetMissing, payment.ID)
}

func metadataStringValue(metadata map[string]any, key string) string {
	v, ok := metadata[key]
	if !ok {
		return ""
	}
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return s
}

// FindRefundByIdempotencyKey re-discovers a refund via READS: lists the
// charge's (or payment intent's) refunds and matches the metadata mirror of
// the idempotency key. An incomplete lookup returns an error.
func (s *StripeRefundService) FindRefundByIdempotencyKey(ctx context.Context, chargeID, idempotencyKey string) (*RefundResult, bool, error) {
	idempotencyKey = strings.TrimSpace(idempotencyKey)
	if idempotencyKey == "" {
		return nil, false, errors.New("charge_id and idempotency key are required")
	}
	var found *RefundResult
	err := s.eachRefund(ctx, chargeID, func(re RefundResult) bool {
		if re.Metadata[StripeRefundMetadataKey] == idempotencyKey {
			found = &re
			return false
		}
		return true
	})
	return found, found != nil, err
}

// ListChargeRefunds is every refund Stripe lists of the charge (or payment
// intent), all pages; an incomplete read is an error.
func (s *StripeRefundService) ListChargeRefunds(ctx context.Context, chargeID string) ([]RefundResult, error) {
	var out []RefundResult
	err := s.eachRefund(ctx, chargeID, func(re RefundResult) bool {
		out = append(out, re)
		return true
	})
	return out, err
}

// GetRefund reads one refund by its id.
func (s *StripeRefundService) GetRefund(ctx context.Context, refundID string) (*RefundResult, error) {
	if s == nil {
		return nil, fmt.Errorf("stripe refund service is not initialized")
	}
	_, secretKey, err := RequireStripeSecretKey(ctx, s.Rails)
	if err != nil {
		return nil, err
	}
	refundID = strings.TrimSpace(refundID)
	if !strings.HasPrefix(refundID, "re_") && !strings.HasPrefix(refundID, "pyr_") {
		return nil, fmt.Errorf("%q is not a Stripe refund id", refundID)
	}
	body, err := s.get(ctx, "/v1/refunds/"+url.PathEscape(refundID), secretKey, "stripe refund read")
	if err != nil {
		return nil, err
	}
	var result RefundResult
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("failed to parse stripe refund: %w", err)
	}
	if result.ID != refundID {
		return nil, fmt.Errorf("Stripe answered refund %q for %q", result.ID, refundID)
	}
	return &result, nil
}

// eachRefund pages the charge's (or payment intent's) refunds until visit
// answers false or the list ends.
func (s *StripeRefundService) eachRefund(ctx context.Context, chargeID string, visit func(RefundResult) bool) error {
	if s == nil {
		return fmt.Errorf("stripe refund service is not initialized")
	}
	_, secretKey, err := RequireStripeSecretKey(ctx, s.Rails)
	if err != nil {
		return err
	}
	chargeID = strings.TrimSpace(chargeID)
	if chargeID == "" {
		return errors.New("charge_id is required")
	}
	values := url.Values{"limit": {"100"}}
	if strings.HasPrefix(chargeID, "pi_") {
		values.Set("payment_intent", chargeID)
	} else {
		values.Set("charge", chargeID)
	}
	seen := map[string]bool{}
	for {
		page, err := s.refundPage(ctx, values, secretKey)
		if err != nil {
			return err
		}
		for _, re := range page.Data {
			if !visit(re) {
				return nil
			}
		}
		if !page.HasMore {
			return nil
		}
		if len(page.Data) == 0 {
			return errors.New("Stripe refund list has more results but no cursor")
		}
		cursor := page.Data[len(page.Data)-1].ID
		if cursor == "" || seen[cursor] {
			return errors.New("Stripe refund list cursor did not advance")
		}
		seen[cursor] = true
		values.Set("starting_after", cursor)
	}
}

type refundPage struct {
	Data    []RefundResult `json:"data"`
	HasMore bool           `json:"has_more"`
}

func (s *StripeRefundService) refundPage(ctx context.Context, values url.Values, secretKey string) (refundPage, error) {
	var page refundPage
	body, err := s.get(ctx, "/v1/refunds?"+values.Encode(), secretKey, "stripe refund list")
	if err != nil {
		return page, err
	}
	if err := json.Unmarshal(body, &page); err != nil {
		return page, fmt.Errorf("failed to parse stripe refund list response: %w", err)
	}
	if page.Data == nil {
		return page, errors.New("Stripe refund list did not include its data")
	}
	return page, nil
}

// get reads path through the Stripe choke-point client; a non-2xx answer is
// a StripeAPICallError.
func (s *StripeRefundService) get(ctx context.Context, path, secretKey, what string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, stripeapi.APIBase+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+secretKey)
	resp, err := s.StripeClients.Client(0).Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s failed: %w", what, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read %s response: %w", what, err)
	}
	if resp.StatusCode >= 400 {
		return nil, stripeCallError(resp.StatusCode, body, fmt.Sprintf("%s failed (%d)", what, resp.StatusCode))
	}
	return body, nil
}
