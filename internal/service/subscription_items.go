package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/idempotency"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

const (
	opSubscriptionItemAdd    = "subscription_item_add"
	opSubscriptionItemUpdate = "subscription_item_update"
	opSubscriptionItemRemove = "subscription_item_remove"
)

type subscriptionItemReplay struct {
	Digest   string                          `json:"digest"`
	Response *billing.SubscriptionItemChange `json:"response"`
}

// ListSubscriptionItems lists the live recurring items of one merchant
// subscription in position order.
func (s *Service) ListSubscriptionItems(ctx context.Context, subID billing.SubscriptionID) (billing.ListPage[billing.SubscriptionItem], error) {
	return s.listSubscriptionItems(ctx, nil, subID)
}

// ListCustomerSubscriptionItems lists the live recurring items of one customer
// subscription in position order.
func (s *Service) ListCustomerSubscriptionItems(ctx context.Context, customerID billing.CustomerID, subID billing.SubscriptionID) (billing.ListPage[billing.SubscriptionItem], error) {
	if customerID.IsZero() {
		return billing.ListPage[billing.SubscriptionItem]{}, apperr.New(http.StatusUnauthorized, billing.CodeAuthenticationRequired, "authentication required")
	}
	cid := customerID.UUID()
	return s.listSubscriptionItems(ctx, &cid, subID)
}

func (s *Service) listSubscriptionItems(ctx context.Context, customerID *uuid.UUID, subID billing.SubscriptionID) (billing.ListPage[billing.SubscriptionItem], error) {
	var out billing.ListPage[billing.SubscriptionItem]
	if subID.IsZero() {
		return out, apperr.Invalidf("invalid subscription ID").WithParam("id")
	}
	if s.rt == nil || s.rt.SubscriptionRepo == nil {
		return out, apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "subscription service unavailable")
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return out, err
	}
	defer release()
	sub, err := s.rt.SubscriptionRepo.GetByID(ctx, subID.UUID())
	if err != nil {
		if db.IsNotFound(err) {
			return out, apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "subscription not found")
		}
		return out, err
	}
	if customerID != nil && sub.CustomerID != *customerID {
		return out, apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "subscription not found")
	}
	if err := subscriptions.LoadSubscriptionItems(ctx, s.rt.DB, []*models.Subscription{sub}); err != nil {
		return out, err
	}
	items := make([]billing.SubscriptionItem, 0, len(sub.Items))
	for i := range sub.Items {
		iv, err := subscriptions.SubscriptionItemView(&sub.Items[i])
		if err != nil {
			return out, err
		}
		items = append(items, iv)
	}
	out.Items = items
	return out, nil
}

// AddSubscriptionItem adds a recurring add-on item to a subscription as
// merchant staff (charging nothing now; use proration_behavior="none" unless
// the prorated charge is $0).
func (s *Service) AddSubscriptionItem(
	ctx context.Context,
	subID billing.SubscriptionID,
	params billing.AddSubscriptionItemParams,
	idempotencyKey string,
) (*billing.SubscriptionItemChange, error) {
	return s.addSubscriptionItem(ctx, nil, subID, true, actorIdentity(ctx), nil, params, idempotencyKey)
}

// AddCustomerSubscriptionItem adds a recurring add-on item to one of the
// customer's own subscriptions, prorating and charging the saved card if due.
func (s *Service) AddCustomerSubscriptionItem(
	ctx context.Context,
	customerID billing.CustomerID,
	subID billing.SubscriptionID,
	params billing.AddSubscriptionItemParams,
	idempotencyKey string,
	payer *billingauth.Payer,
) (*billing.SubscriptionItemChange, error) {
	if customerID.IsZero() {
		return nil, apperr.New(http.StatusUnauthorized, billing.CodeAuthenticationRequired, "authentication required")
	}
	cid := customerID.UUID()
	return s.addSubscriptionItem(ctx, &cid, subID, false, "", payer, params, idempotencyKey)
}

func (s *Service) addSubscriptionItem(
	ctx context.Context,
	customerID *uuid.UUID,
	subID billing.SubscriptionID,
	staff bool,
	invoker string,
	payer *billingauth.Payer,
	params billing.AddSubscriptionItemParams,
	idempotencyKey string,
) (*billing.SubscriptionItemChange, error) {
	if subID.IsZero() {
		return nil, apperr.Invalidf("invalid subscription ID").WithParam("id")
	}
	if field := cardguard.PANField(params); field != "" {
		return nil, apperr.Invalidf("%s must not contain card data", field).WithParam(field)
	}
	key, err := RequireIdempotencyKey(idempotencyKey)
	if err != nil {
		return nil, err
	}
	if reason := strings.TrimSpace(params.Reason); len(reason) > 500 {
		return nil, apperr.Invalidf("reason is at most 500 characters").WithParam("reason")
	}
	if params.PriceID.IsZero() {
		return nil, apperr.Invalidf("price_id is required").WithParam("price_id")
	}
	if params.Quantity != nil && *params.Quantity < 1 {
		return nil, apperr.Invalidf("quantity must be at least 1").WithParam("quantity")
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	var custUUID uuid.UUID
	if customerID != nil {
		custUUID = *customerID
	}
	priceID := params.PriceID
	req := checkout.SubscriptionItemRequest{
		SubscriptionID:    subID.UUID(),
		CustomerID:        custUUID,
		PriceID:           &priceID,
		Quantity:          params.Quantity,
		ProrationBehavior: params.ProrationBehavior,
		IdempotencyKey:    key,
		Staff:             staff,
		Invoker:           invoker,
		Reason:            strings.TrimSpace(params.Reason),
		Payer:             payer,
	}
	digest, err := subscriptionItemDigest(opSubscriptionItemAdd, subID, billing.SubscriptionItemID{}, staff, customerID, params)
	if err != nil {
		return nil, err
	}
	return s.runIdempotentItemMutation(ctx, opSubscriptionItemAdd, scopedItemIdempotencyKey(staff, customerID, key), digest, func(work context.Context) (*billing.SubscriptionItemChange, error) {
		return s.rt.Collector.AddSubscriptionItem(work, req)
	})
}

// UpdateSubscriptionItem updates a subscription item's price, seats, or
// scheduled change as merchant staff.
func (s *Service) UpdateSubscriptionItem(
	ctx context.Context,
	subID billing.SubscriptionID,
	itemID billing.SubscriptionItemID,
	params billing.UpdateSubscriptionItemParams,
	idempotencyKey string,
) (*billing.SubscriptionItemChange, error) {
	return s.updateSubscriptionItem(ctx, nil, subID, itemID, true, actorIdentity(ctx), nil, params, idempotencyKey)
}

// UpdateCustomerSubscriptionItem updates a subscription item's price, seats, or
// scheduled change on one of the customer's own subscriptions.
func (s *Service) UpdateCustomerSubscriptionItem(
	ctx context.Context,
	customerID billing.CustomerID,
	subID billing.SubscriptionID,
	itemID billing.SubscriptionItemID,
	params billing.UpdateSubscriptionItemParams,
	idempotencyKey string,
	payer *billingauth.Payer,
) (*billing.SubscriptionItemChange, error) {
	if customerID.IsZero() {
		return nil, apperr.New(http.StatusUnauthorized, billing.CodeAuthenticationRequired, "authentication required")
	}
	cid := customerID.UUID()
	return s.updateSubscriptionItem(ctx, &cid, subID, itemID, false, "", payer, params, idempotencyKey)
}

func (s *Service) updateSubscriptionItem(
	ctx context.Context,
	customerID *uuid.UUID,
	subID billing.SubscriptionID,
	itemID billing.SubscriptionItemID,
	staff bool,
	invoker string,
	payer *billingauth.Payer,
	params billing.UpdateSubscriptionItemParams,
	idempotencyKey string,
) (*billing.SubscriptionItemChange, error) {
	if subID.IsZero() {
		return nil, apperr.Invalidf("invalid subscription ID").WithParam("id")
	}
	if itemID.IsZero() {
		return nil, apperr.Invalidf("invalid subscription item ID").WithParam("item_id")
	}
	if field := cardguard.PANField(params); field != "" {
		return nil, apperr.Invalidf("%s must not contain card data", field).WithParam(field)
	}
	key, err := RequireIdempotencyKey(idempotencyKey)
	if err != nil {
		return nil, err
	}
	if reason := strings.TrimSpace(params.Reason); len(reason) > 500 {
		return nil, apperr.Invalidf("reason is at most 500 characters").WithParam("reason")
	}
	if params.PriceID != nil && params.PriceID.IsZero() {
		return nil, apperr.Invalidf("invalid price_id").WithParam("price_id")
	}
	if params.Quantity != nil && *params.Quantity < 1 {
		return nil, apperr.Invalidf("quantity must be at least 1").WithParam("quantity")
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	var custUUID uuid.UUID
	if customerID != nil {
		custUUID = *customerID
	}
	req := checkout.SubscriptionItemRequest{
		SubscriptionID:        subID.UUID(),
		ItemID:                itemID.UUID(),
		CustomerID:            custUUID,
		PriceID:               params.PriceID,
		Quantity:              params.Quantity,
		Effective:             params.Effective,
		ProrationBehavior:     params.ProrationBehavior,
		CancelScheduledChange: params.CancelScheduledChange,
		IdempotencyKey:        key,
		Staff:                 staff,
		Invoker:               invoker,
		Reason:                strings.TrimSpace(params.Reason),
		Payer:                 payer,
	}
	digest, err := subscriptionItemDigest(opSubscriptionItemUpdate, subID, itemID, staff, customerID, params)
	if err != nil {
		return nil, err
	}
	return s.runIdempotentItemMutation(ctx, opSubscriptionItemUpdate, scopedItemIdempotencyKey(staff, customerID, key), digest, func(work context.Context) (*billing.SubscriptionItemChange, error) {
		return s.rt.Collector.UpdateSubscriptionItem(work, req)
	})
}

// RemoveSubscriptionItem removes a non-primary subscription item (at
// period_end or immediately with optional access revocation) as merchant staff.
func (s *Service) RemoveSubscriptionItem(
	ctx context.Context,
	subID billing.SubscriptionID,
	itemID billing.SubscriptionItemID,
	params billing.RemoveSubscriptionItemParams,
	idempotencyKey string,
) (*billing.SubscriptionItemChange, error) {
	return s.removeSubscriptionItem(ctx, nil, subID, itemID, true, actorIdentity(ctx), params, idempotencyKey)
}

// RemoveCustomerSubscriptionItem schedules removal of a non-primary
// subscription item at period_end on one of the customer's own subscriptions.
func (s *Service) RemoveCustomerSubscriptionItem(
	ctx context.Context,
	customerID billing.CustomerID,
	subID billing.SubscriptionID,
	itemID billing.SubscriptionItemID,
	params billing.RemoveSubscriptionItemParams,
	idempotencyKey string,
) (*billing.SubscriptionItemChange, error) {
	if customerID.IsZero() {
		return nil, apperr.New(http.StatusUnauthorized, billing.CodeAuthenticationRequired, "authentication required")
	}
	cid := customerID.UUID()
	return s.removeSubscriptionItem(ctx, &cid, subID, itemID, false, "", params, idempotencyKey)
}

func (s *Service) removeSubscriptionItem(
	ctx context.Context,
	customerID *uuid.UUID,
	subID billing.SubscriptionID,
	itemID billing.SubscriptionItemID,
	staff bool,
	invoker string,
	params billing.RemoveSubscriptionItemParams,
	idempotencyKey string,
) (*billing.SubscriptionItemChange, error) {
	if subID.IsZero() {
		return nil, apperr.Invalidf("invalid subscription ID").WithParam("id")
	}
	if itemID.IsZero() {
		return nil, apperr.Invalidf("invalid subscription item ID").WithParam("item_id")
	}
	if field := cardguard.PANField(params); field != "" {
		return nil, apperr.Invalidf("%s must not contain card data", field).WithParam(field)
	}
	key, err := RequireIdempotencyKey(idempotencyKey)
	if err != nil {
		return nil, err
	}
	if reason := strings.TrimSpace(params.Reason); len(reason) > 500 {
		return nil, apperr.Invalidf("reason is at most 500 characters").WithParam("reason")
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	var custUUID uuid.UUID
	if customerID != nil {
		custUUID = *customerID
	}
	req := checkout.SubscriptionItemRequest{
		SubscriptionID: subID.UUID(),
		ItemID:         itemID.UUID(),
		CustomerID:     custUUID,
		Effective:      params.Effective,
		RevokeAccess:   params.RevokeAccess,
		IdempotencyKey: key,
		Staff:          staff,
		Invoker:        invoker,
		Reason:         strings.TrimSpace(params.Reason),
	}
	digest, err := subscriptionItemDigest(opSubscriptionItemRemove, subID, itemID, staff, customerID, params)
	if err != nil {
		return nil, err
	}
	return s.runIdempotentItemMutation(ctx, opSubscriptionItemRemove, scopedItemIdempotencyKey(staff, customerID, key), digest, func(work context.Context) (*billing.SubscriptionItemChange, error) {
		return s.rt.Collector.RemoveSubscriptionItem(work, req)
	})
}

// PreviewSubscriptionItemChange quotes adding, updating, or removing a
// subscription item as merchant staff without mutating state.
func (s *Service) PreviewSubscriptionItemChange(
	ctx context.Context,
	subID billing.SubscriptionID,
	params billing.PreviewSubscriptionItemChangeParams,
) (*billing.SubscriptionItemChangePreview, error) {
	return s.previewSubscriptionItemChange(ctx, nil, subID, true, actorIdentity(ctx), params)
}

// PreviewCustomerSubscriptionItemChange quotes adding, updating, or removing a
// subscription item on one of the customer's own subscriptions without mutating state.
func (s *Service) PreviewCustomerSubscriptionItemChange(
	ctx context.Context,
	customerID billing.CustomerID,
	subID billing.SubscriptionID,
	params billing.PreviewSubscriptionItemChangeParams,
) (*billing.SubscriptionItemChangePreview, error) {
	if customerID.IsZero() {
		return nil, apperr.New(http.StatusUnauthorized, billing.CodeAuthenticationRequired, "authentication required")
	}
	cid := customerID.UUID()
	return s.previewSubscriptionItemChange(ctx, &cid, subID, false, "", params)
}

func (s *Service) previewSubscriptionItemChange(
	ctx context.Context,
	customerID *uuid.UUID,
	subID billing.SubscriptionID,
	staff bool,
	invoker string,
	params billing.PreviewSubscriptionItemChangeParams,
) (*billing.SubscriptionItemChangePreview, error) {
	if subID.IsZero() {
		return nil, apperr.Invalidf("invalid subscription ID").WithParam("id")
	}
	if field := cardguard.PANField(params); field != "" {
		return nil, apperr.Invalidf("%s must not contain card data", field).WithParam(field)
	}
	if params.PriceID != nil && params.PriceID.IsZero() {
		return nil, apperr.Invalidf("invalid price_id").WithParam("price_id")
	}
	if params.ItemID != nil && params.ItemID.IsZero() {
		return nil, apperr.Invalidf("invalid item_id").WithParam("item_id")
	}
	if params.Quantity != nil && *params.Quantity < 1 {
		return nil, apperr.Invalidf("quantity must be at least 1").WithParam("quantity")
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	var custUUID uuid.UUID
	if customerID != nil {
		custUUID = *customerID
	}
	req := checkout.SubscriptionItemRequest{
		SubscriptionID:    subID.UUID(),
		CustomerID:        custUUID,
		Action:            params.Action,
		PriceID:           params.PriceID,
		Quantity:          params.Quantity,
		Effective:         params.Effective,
		ProrationBehavior: params.ProrationBehavior,
		Staff:             staff,
		Invoker:           invoker,
	}
	if params.ItemID != nil {
		req.ItemID = params.ItemID.UUID()
	}
	resp, err := s.rt.Collector.PreviewSubscriptionItemChange(ctx, req)
	if err != nil {
		return nil, translateSubscriptionItemError(err)
	}
	return resp, nil
}

func (s *Service) runIdempotentItemMutation(
	ctx context.Context,
	operation string,
	scopedKey string,
	digest string,
	fn func(context.Context) (*billing.SubscriptionItemChange, error),
) (*billing.SubscriptionItemChange, error) {
	if s.rt == nil || s.rt.Collector == nil || s.rt.Idempotency == nil {
		return nil, apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "subscription item service unavailable")
	}
	claim, rec, err := s.rt.Idempotency.Begin(ctx, operation, scopedKey)
	if err != nil {
		return nil, fmt.Errorf("claim idempotency key: %w", err)
	}
	if claim == nil {
		if rec == nil || rec.Status != idempotency.StatusSucceeded {
			return nil, apperr.New(http.StatusConflict, billing.CodeIdempotencyKeyInUse, "request with this Idempotency-Key is in progress")
		}
		var first subscriptionItemReplay
		if err := json.Unmarshal(rec.Result, &first); err != nil {
			return nil, fmt.Errorf("read idempotency key: %w", err)
		}
		if first.Digest != digest {
			return nil, apperr.New(http.StatusUnprocessableEntity, billing.CodeIdempotencyKeyReused, "the Idempotency-Key was first sent with different parameters")
		}
		return first.Response, nil
	}
	work, stop := claim.Hold(ctx)
	resp, err := fn(work)
	stop()
	if err != nil {
		_ = claim.Fail(ctx, err)
		return nil, translateSubscriptionItemError(err)
	}
	// If the mutation entered processing or requires_action (3DS / async PSP),
	// release the short-lived request idempotency claim so subsequent replays
	// with the same Idempotency-Key read live status from the durable action.
	if resp == nil || resp.Status != "succeeded" {
		_ = claim.Fail(ctx, errors.New("pending_action"))
		return resp, nil
	}
	stored, err := json.Marshal(subscriptionItemReplay{Digest: digest, Response: resp})
	if err == nil {
		err = claim.Complete(ctx, stored)
	}
	if err != nil && !errors.Is(err, idempotency.ErrClaimLost) {
		return nil, fmt.Errorf("settle idempotency key: %w", err)
	}
	return resp, nil
}

func scopedItemIdempotencyKey(staff bool, customerID *uuid.UUID, key string) string {
	if staff || customerID == nil {
		return "merchant:" + key
	}
	return "customer:" + customerID.String() + ":" + key
}

func subscriptionItemDigest(
	op string,
	subID billing.SubscriptionID,
	itemID billing.SubscriptionItemID,
	staff bool,
	customerID *uuid.UUID,
	params any,
) (string, error) {
	raw, err := json.Marshal(struct {
		Op         string                     `json:"op"`
		SubID      billing.SubscriptionID     `json:"sub_id"`
		ItemID     billing.SubscriptionItemID `json:"item_id,omitempty"`
		Staff      bool                       `json:"staff"`
		CustomerID *uuid.UUID                 `json:"customer_id,omitempty"`
		Params     any                        `json:"params"`
	}{
		Op:         op,
		SubID:      subID,
		ItemID:     itemID,
		Staff:      staff,
		CustomerID: customerID,
		Params:     params,
	})
	if err != nil {
		return "", fmt.Errorf("digest subscription item request: %w", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// translateSubscriptionItemError maps checkout/subscriptions/payments sentinels
// onto *apperr.Error so embedded SDK and HTTP handlers return identical codes.
func translateSubscriptionItemError(err error) error {
	if err == nil {
		return nil
	}
	var ae *apperr.Error
	if errors.As(err, &ae) {
		return err
	}
	var apiErr *api.APIError
	if errors.As(err, &apiErr) {
		out := apperr.New(apiErr.HTTPStatus, apiErr.Code, apiErr.Message)
		if apiErr.Param != nil && *apiErr.Param != "" {
			out = out.WithParam(*apiErr.Param)
		}
		if len(apiErr.Metadata) > 0 {
			out = out.WithMetadata(apiErr.Metadata)
		}
		return out
	}
	var inFlight *checkout.TierChangeInFlightError
	if errors.As(err, &inFlight) {
		return apperr.New(http.StatusConflict, billing.CodeSubscriptionChangeInFlight, inFlight.Error())
	}
	var tierErr *checkout.TierChangeError
	if errors.As(err, &tierErr) {
		status := http.StatusConflict
		if info, ok := billing.LookupErrorCode(tierErr.Code); ok {
			status = info.Status
		}
		out := apperr.New(status, tierErr.Code, tierErr.Message)
		if tierErr.Param != "" {
			out = out.WithParam(tierErr.Param)
		}
		return out
	}
	var declined *checkout.TierChangeDeclinedError
	if errors.As(err, &declined) {
		return railDeclineAppErr(declined.Rail, declined.FailureCode, declined.Reason)
	}
	var pmErr *payments.PaymentMethodError
	if errors.As(err, &pmErr) {
		return railDeclineAppErr(pmErr.Rail, strings.TrimSpace(pmErr.LocalizationID), pmErr.Reason)
	}
	if errors.Is(err, checkout.ErrPaymentMethodStale) {
		return apperr.New(http.StatusPaymentRequired, billing.CodePaymentMethodStale, "This saved payment method can no longer be used. Add the card again.")
	}
	switch {
	case errors.Is(err, subscriptions.ErrSubscriptionItemNotFound):
		return apperr.New(http.StatusNotFound, billing.CodeSubscriptionItemNotFound, err.Error())
	case errors.Is(err, subscriptions.ErrSubscriptionMultiItemUnsupported):
		return apperr.New(http.StatusConflict, billing.CodeSubscriptionMultiItemUnsupportedOnRail, err.Error())
	case errors.Is(err, subscriptions.ErrSubscriptionItemCadenceMismatch):
		return apperr.New(http.StatusConflict, billing.CodeSubscriptionItemCadenceMismatch, err.Error()).WithParam("price_id")
	case errors.Is(err, subscriptions.ErrSubscriptionItemCannotRemovePrimary):
		return apperr.New(http.StatusConflict, billing.CodeSubscriptionItemCannotRemovePrimary, err.Error())
	case errors.Is(err, subscriptions.ErrSubscriptionItemLimitExceeded):
		return apperr.New(http.StatusConflict, billing.CodeSubscriptionItemLimitExceeded, err.Error())
	case errors.Is(err, subscriptions.ErrSubscriptionItemCreditUnsupported):
		return apperr.New(http.StatusConflict, billing.CodeSubscriptionItemCreditUnsupported, err.Error()).WithParam("price_id")
	case errors.Is(err, subscriptions.ErrPriceCurrencyMismatch):
		return apperr.New(http.StatusUnprocessableEntity, billing.CodePriceChangeCurrencyMismatch, "subscription item price must use the subscription currency").WithParam("price_id")
	case errors.Is(err, subscriptions.ErrSubscriptionNotActive):
		return apperr.New(http.StatusConflict, billing.CodeSubscriptionNotActive, err.Error())
	case errors.Is(err, subscriptions.ErrRebillTermsCommitted):
		return apperr.New(http.StatusConflict, billing.CodeRebillTermsCommitted, err.Error())
	case errors.Is(err, subscriptions.ErrUpgradeRenewalDue):
		return apperr.New(http.StatusConflict, billing.CodeSubscriptionChangeRenewalDue, "the subscription is due for renewal")
	case errors.Is(err, subscriptions.ErrUpgradeReplacedChanged):
		return apperr.New(http.StatusConflict, billing.CodeResourceConflict, "subscription changed concurrently; retry")
	case errors.Is(err, checkout.ErrTierChangeNoSubscription):
		return apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "subscription not found")
	case errors.Is(err, checkout.ErrTierChangePending), errors.Is(err, checkout.ErrPurchaseProcessing), errors.Is(err, checkout.ErrNoChangeToConfirm):
		return apperr.New(http.StatusConflict, billing.CodeResourceConflict, err.Error())
	case errors.Is(err, checkout.ErrTierChangeSameProduct):
		return apperr.New(http.StatusConflict, billing.CodeResourceConflict, "already on this plan")
	case errors.Is(err, checkout.ErrTierChangeDifferentGroup):
		return apperr.Invalidf("cannot change to a different tier group")
	case db.IsNotFound(err):
		return apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "subscription not found")
	default:
		return err
	}
}

func railDeclineAppErr(rail, failureCode string, reason billing.DeclineReason) *apperr.Error {
	if rail == "" {
		rail = "nmi"
	}
	if reason == "" {
		reason = decline.Classify(rail, failureCode).Reason
	}
	failure := reason.Failure()
	metadata := map[string]any{"decline_reason": string(reason), "failure": failure}
	if failureCode != "" {
		metadata["failure_code"] = failureCode
	}
	if decline.ProviderFault(reason) {
		return apperr.New(http.StatusBadGateway, billing.CodePaymentProviderRejected,
			"The payment processor could not complete this payment. Please try again later.").WithMetadata(metadata)
	}
	return apperr.New(http.StatusPaymentRequired, billing.CodeCardDeclined, failure.Message).WithMetadata(metadata)
}
