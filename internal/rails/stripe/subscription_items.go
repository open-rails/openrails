package stripe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/rails"
)

// CreateSubscriptionItem creates one recurring item on an active Stripe
// subscription (POST /v1/subscription_items) under the caller's idempotency key.
func (s *StripeService) CreateSubscriptionItem(ctx context.Context, p rails.StripeCreateSubscriptionItemParams) (rails.StripeSubscriptionItemState, error) {
	subID := strings.TrimSpace(p.SubscriptionID)
	priceID := strings.TrimSpace(p.StripePriceID)
	if subID == "" || priceID == "" {
		return rails.StripeSubscriptionItemState{}, errors.New("stripe subscription_id and stripe_price_id are required")
	}
	values := url.Values{}
	values.Set("subscription", subID)
	values.Set("price", priceID)
	if p.Quantity != nil && *p.Quantity > 0 {
		values.Set("quantity", strconv.Itoa(*p.Quantity))
	}
	if pb := strings.TrimSpace(p.ProrationBehavior); pb != "" {
		values.Set("proration_behavior", pb)
	}
	body, err := s.stripePostForm(ctx, "/v1/subscription_items", values, p.IdempotencyKey)
	if err != nil {
		return rails.StripeSubscriptionItemState{}, err
	}
	return parseStripeSubscriptionItemState(body)
}

// UpdateSubscriptionItem updates an existing Stripe subscription item's price
// and/or seat quantity (POST /v1/subscription_items/{si_id}) under the caller's
// idempotency key.
func (s *StripeService) UpdateSubscriptionItem(ctx context.Context, p rails.StripeUpdateSubscriptionItemParams) (rails.StripeSubscriptionItemState, error) {
	itemID := strings.TrimSpace(p.ItemID)
	if itemID == "" {
		return rails.StripeSubscriptionItemState{}, errors.New("stripe subscription item id is required")
	}
	values := url.Values{}
	if priceID := strings.TrimSpace(p.StripePriceID); priceID != "" {
		values.Set("price", priceID)
	}
	if p.Quantity != nil && *p.Quantity > 0 {
		values.Set("quantity", strconv.Itoa(*p.Quantity))
	}
	if pb := strings.TrimSpace(p.ProrationBehavior); pb != "" {
		values.Set("proration_behavior", pb)
	}
	if len(values) == 0 {
		return rails.StripeSubscriptionItemState{}, errors.New("stripe subscription item update requires price or quantity")
	}
	body, err := s.stripePostForm(ctx, "/v1/subscription_items/"+url.PathEscape(itemID), values, p.IdempotencyKey)
	if err != nil {
		return rails.StripeSubscriptionItemState{}, err
	}
	return parseStripeSubscriptionItemState(body)
}

// DeleteSubscriptionItem deletes one non-primary Stripe subscription item
// (DELETE /v1/subscription_items/{si_id}) under the caller's idempotency key.
// A 404 resource_missing is treated as already deleted.
func (s *StripeService) DeleteSubscriptionItem(ctx context.Context, p rails.StripeDeleteSubscriptionItemParams) (rails.StripeSubscriptionItemState, error) {
	itemID := strings.TrimSpace(p.ItemID)
	if itemID == "" {
		return rails.StripeSubscriptionItemState{}, errors.New("stripe subscription item id is required")
	}
	_, secretKey, err := RequireStripeSecretKey(ctx, s.Rails)
	if err != nil {
		return rails.StripeSubscriptionItemState{}, err
	}
	target := stripeapi.APIBase + "/v1/subscription_items/" + url.PathEscape(itemID)
	if pb := strings.TrimSpace(p.ProrationBehavior); pb != "" {
		q := url.Values{}
		q.Set("proration_behavior", pb)
		target += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, target, nil)
	if err != nil {
		return rails.StripeSubscriptionItemState{}, err
	}
	req.Header.Set("Authorization", "Bearer "+secretKey)
	stripeapi.SetIdempotencyKey(req, strings.TrimSpace(p.IdempotencyKey))

	resp, err := s.StripeClients.Client(0).Do(req)
	if err != nil {
		return rails.StripeSubscriptionItemState{}, err
	}
	defer resp.Body.Close()
	body, err := stripeapi.ReadBody(resp.Body, 0)
	if err != nil {
		return rails.StripeSubscriptionItemState{}, fmt.Errorf("read stripe subscription item delete response: %w", err)
	}
	if resp.StatusCode == http.StatusNotFound {
		var env struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if json.Unmarshal(body, &env) == nil && env.Error.Code == "resource_missing" {
			return rails.StripeSubscriptionItemState{ID: itemID, Deleted: true}, nil
		}
		return rails.StripeSubscriptionItemState{}, parseStripeAPIError(resp.StatusCode, body)
	}
	if resp.StatusCode >= 400 {
		return rails.StripeSubscriptionItemState{}, parseStripeAPIError(resp.StatusCode, body)
	}
	state, err := parseStripeSubscriptionItemState(body)
	if err != nil {
		return rails.StripeSubscriptionItemState{}, err
	}
	state.Deleted = true
	return state, nil
}

func parseStripeSubscriptionItemState(body []byte) (rails.StripeSubscriptionItemState, error) {
	var raw struct {
		ID           string          `json:"id"`
		Subscription json.RawMessage `json:"subscription"`
		Price        json.RawMessage `json:"price"`
		Quantity     *int            `json:"quantity"`
		Deleted      bool            `json:"deleted"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return rails.StripeSubscriptionItemState{}, fmt.Errorf("parse stripe subscription item: %w", err)
	}
	id := strings.TrimSpace(raw.ID)
	if id == "" {
		return rails.StripeSubscriptionItemState{}, errors.New("stripe subscription item response has no id")
	}
	out := rails.StripeSubscriptionItemState{
		ID:             id,
		SubscriptionID: stripeObjectID(raw.Subscription),
		PriceID:        stripeObjectID(raw.Price),
		Deleted:        raw.Deleted,
	}
	if raw.Quantity != nil && *raw.Quantity > 0 {
		q := *raw.Quantity
		out.Quantity = &q
	}
	return out, nil
}
