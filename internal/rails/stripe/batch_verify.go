package stripe

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/rails"
)

var _ rails.UnknownBatchReader = (*Rail)(nil)

const (
	stripeUnknownBatchMaxSpan   = 24 * time.Hour
	stripeUnknownBatchSkewSlack = 5 * time.Minute
	stripeUnknownBatchMaxPages  = 10
)

type verifyBatchContextKey struct{}

type verifyBatch struct {
	MerchantID uuid.UUID
	PSPID      uuid.UUID

	PIByID         map[string]stripeEngineIntent
	PIsByOperation map[string][]stripeEngineIntent
	AllowEmptyPI   map[string]bool
	PIOps          map[string]bool
	PIErr          error

	RefundByKey      map[string]*RefundResult
	AllowEmptyRefund map[string]bool
	RefundKeys       map[string]bool
	RefundErr        error
}

func withVerifyBatch(ctx context.Context, b *verifyBatch) context.Context {
	if b == nil || b.MerchantID == uuid.Nil || b.PSPID == uuid.Nil {
		return ctx
	}
	return context.WithValue(ctx, verifyBatchContextKey{}, b)
}

func verifyBatchFrom(ctx context.Context, merchantID, pspID uuid.UUID) *verifyBatch {
	if merchantID == uuid.Nil || pspID == uuid.Nil {
		return nil
	}
	b, _ := ctx.Value(verifyBatchContextKey{}).(*verifyBatch)
	if b == nil || b.MerchantID != merchantID || b.PSPID != pspID {
		return nil
	}
	return b
}

// PrefetchUnknownBatch reads Stripe PaymentIntents and/or Refunds in one
// bounded list query per resource class for a PSP's due unknown_needs_verify
// actions, replacing N per-operation polls.
func (r *Rail) PrefetchUnknownBatch(ctx context.Context, target rails.PSPTarget, items []rails.UnknownBatchItem, now time.Time) context.Context {
	cutoff := now.Add(-stripeUnknownBatchMaxSpan)
	var engineItems, refundItems []rails.UnknownBatchItem
	for _, it := range items {
		if it.Since.IsZero() || it.Since.Before(cutoff) {
			continue
		}
		switch it.IntentType {
		case "card_sale", "subscription_collection", "initial_membership", "invoice_collection":
			engineItems = append(engineItems, it)
		case "refund":
			if strings.TrimSpace(it.IdempotencyKey) != "" {
				refundItems = append(refundItems, it)
			}
		}
	}
	if len(engineItems) < 2 && len(refundItems) < 2 {
		return ctx
	}
	svc, err := r.accountService(ctx, target)
	if err != nil || svc == nil {
		return ctx
	}
	batch := &verifyBatch{
		MerchantID: target.MerchantID.UUID(),
		PSPID:      target.ID,
	}
	if len(engineItems) >= 2 {
		prefetchStripePaymentIntents(ctx, svc, engineItems, batch)
	}
	if len(refundItems) >= 2 {
		prefetchStripeRefunds(ctx, svc, refundItems, batch)
	}
	return withVerifyBatch(ctx, batch)
}

func prefetchStripePaymentIntents(ctx context.Context, svc *StripeService, items []rails.UnknownBatchItem, batch *verifyBatch) {
	var earliest time.Time
	batch.PIOps = make(map[string]bool, len(items))
	for _, it := range items {
		batch.PIOps[it.ID.String()] = true
		if earliest.IsZero() || it.Since.Before(earliest) {
			earliest = it.Since
		}
	}
	from := earliest.Add(-stripeUnknownBatchSkewSlack).UTC().Unix()
	q := url.Values{
		"created[gte]": {strconv.FormatInt(from, 10)},
		"expand[]":     {"data.latest_charge"},
	}
	batch.PIByID = map[string]stripeEngineIntent{}
	batch.PIsByOperation = map[string][]stripeEngineIntent{}
	seenPI := map[string]bool{}
	truncated, err := stripeListBounded(stripeapi.Bulk(ctx), svc, "/v1/payment_intents", q, stripeUnknownBatchMaxPages, func(raw json.RawMessage) error {
		var pi stripeEngineIntent
		if err := json.Unmarshal(raw, &pi); err != nil {
			return fmt.Errorf("Stripe engine list malformed")
		}
		if pi.ID == "" || seenPI[pi.ID] {
			return nil
		}
		seenPI[pi.ID] = true
		op := strings.TrimSpace(pi.Metadata[StripeOperationMetadata])
		if op == "" || !batch.PIOps[op] {
			return nil
		}
		batch.PIByID[pi.ID] = pi
		batch.PIsByOperation[op] = append(batch.PIsByOperation[op], pi)
		return nil
	})
	if err != nil {
		batch.PIErr = err
		return
	}
	if truncated {
		return
	}
	batch.AllowEmptyPI = make(map[string]bool, len(items))
	for _, it := range items {
		if it.AllowEmptyFromBatch {
			batch.AllowEmptyPI[it.ID.String()] = true
		}
	}
}

func prefetchStripeRefunds(ctx context.Context, svc *StripeService, items []rails.UnknownBatchItem, batch *verifyBatch) {
	var earliest time.Time
	batch.RefundKeys = make(map[string]bool, len(items))
	for _, it := range items {
		key := strings.TrimSpace(it.IdempotencyKey)
		batch.RefundKeys[key] = true
		if earliest.IsZero() || it.Since.Before(earliest) {
			earliest = it.Since
		}
	}
	from := earliest.Add(-stripeUnknownBatchSkewSlack).UTC().Unix()
	q := url.Values{
		"created[gte]": {strconv.FormatInt(from, 10)},
	}
	batch.RefundByKey = map[string]*RefundResult{}
	truncated, err := stripeListBounded(stripeapi.Bulk(ctx), svc, "/v1/refunds", q, stripeUnknownBatchMaxPages, func(raw json.RawMessage) error {
		var re RefundResult
		if err := json.Unmarshal(raw, &re); err != nil {
			return fmt.Errorf("failed to parse stripe refund list")
		}
		key := strings.TrimSpace(re.Metadata[StripeRefundMetadataKey])
		if key == "" || !batch.RefundKeys[key] {
			return nil
		}
		if _, exists := batch.RefundByKey[key]; !exists {
			copy := re
			batch.RefundByKey[key] = &copy
		}
		return nil
	})
	if err != nil {
		batch.RefundErr = err
		return
	}
	if truncated {
		return
	}
	batch.AllowEmptyRefund = make(map[string]bool, len(items))
	for _, it := range items {
		if it.AllowEmptyFromBatch {
			batch.AllowEmptyRefund[strings.TrimSpace(it.IdempotencyKey)] = true
		}
	}
}

func stripeListBounded(ctx context.Context, svc *StripeService, path string, query url.Values, maxPages int, each func(json.RawMessage) error) (bool, error) {
	startingAfter := ""
	seen := map[string]bool{}
	for pageNum := 0; pageNum < maxPages; pageNum++ {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		q := url.Values{}
		for k, v := range query {
			q[k] = append([]string(nil), v...)
		}
		q.Set("limit", "100")
		if startingAfter != "" {
			q.Set("starting_after", startingAfter)
		}
		body, status, err := svc.stripeGet(ctx, path, q)
		if err != nil {
			return false, err
		}
		if status >= 400 {
			return false, parseStripeAPIError(status, body)
		}
		var page struct {
			Data    []json.RawMessage `json:"data"`
			HasMore *bool             `json:"has_more"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return false, fmt.Errorf("parse stripe list %s: %w", path, err)
		}
		if page.Data == nil || page.HasMore == nil {
			return false, fmt.Errorf("Stripe list %s is missing its data array or pagination flag", path)
		}
		for _, raw := range page.Data {
			startingAfter = rawString(json.RawMessage(rawField(raw, "id")))
			if startingAfter == "" {
				return false, fmt.Errorf("Stripe list %s contains a record without an identity", path)
			}
			if seen[startingAfter] {
				return false, fmt.Errorf("Stripe list %s repeated record %s", path, startingAfter)
			}
			seen[startingAfter] = true
			if err := each(raw); err != nil {
				return false, err
			}
		}
		if !*page.HasMore {
			return false, nil
		}
		if len(page.Data) == 0 {
			return false, fmt.Errorf("Stripe list %s reported has_more with an empty page", path)
		}
	}
	return true, nil
}
