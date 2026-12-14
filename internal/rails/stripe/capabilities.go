package stripe

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/holds"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

var (
	_ rails.RefundReadinessChecker        = (*Rail)(nil)
	_ rails.WriteReadinessChecker         = (*Rail)(nil)
	_ rails.CardSetupAdapter              = (*Rail)(nil)
	_ rails.CardEngineAdapter             = (*Rail)(nil)
	_ rails.HostedCheckoutAdapter         = (*Rail)(nil)
	_ rails.SubscriptionChangeAdapter     = (*Rail)(nil)
	_ rails.StripeSubscriptionItemAdapter = (*Rail)(nil)
	_ rails.PriceMigrationPusher          = (*Rail)(nil)
	_ rails.PriceMigrationReleaser        = (*Rail)(nil)
)

func (r *Rail) scopedContext(ctx context.Context, target rails.PSPTarget) context.Context {
	if target.ID != uuid.Nil {
		return db.WithPSPID(ctx, target.ID)
	}
	return ctx
}

// accountService resolves an account-bound StripeService for target (matching
// MerchantCollectionAdapterBuilder.stripeService).
func (r *Rail) accountService(ctx context.Context, target rails.PSPTarget) (*StripeService, error) {
	scope, err := r.resolveScope(ctx, target)
	if err != nil {
		return nil, err
	}
	secret := scope.Secret("secret_key")
	if secret == "" {
		if !scope.Declared {
			return nil, fmt.Errorf("merchant %s: %w", target.MerchantID.String(), scope.ErrUndeclared())
		}
		return nil, holds.PSPMissing(target.MerchantID.UUID(), scope.ID, scope.Key, scope.Rail, "secret_key")
	}
	svc := NewAccountStripeService(target.MerchantID.UUID(), scope.ID, scope.AccountID, secret)
	svc.StripeClients = r.stripeClients()
	return svc, nil
}

// requestService builds a StripeService backed by the runtime's RailConfigs
// source (honoring target.ID on ctx when set).
func (r *Rail) requestService() *StripeService {
	return &StripeService{
		StripeClients: r.stripeClients(),
		Rails:         r.railConfigs(),
	}
}

// CheckRefundReady checks that Stripe has an armed secret key for target.
func (r *Rail) CheckRefundReady(ctx context.Context, target rails.PSPTarget) error {
	ctx = r.scopedContext(ctx, target)
	if _, _, err := RequireStripeSecretKey(ctx, r.railConfigs()); err != nil {
		return fmt.Errorf("stripe refunds are unavailable: rail is not configured: %w", rails.ErrAccountNotArmed)
	}
	return nil
}

// CheckArmed verifies whether the Stripe PSP can be armed for engine/card writes.
func (r *Rail) CheckArmed(ctx context.Context, target rails.PSPTarget) (bool, error) {
	if target.ID == uuid.Nil {
		return false, nil
	}
	scope, err := r.resolveScope(ctx, target)
	if err != nil {
		return false, err
	}
	if scope.Rail != "" && scope.Rail != string(models.RailStripe) {
		return false, nil
	}
	svc, err := r.accountService(ctx, target)
	if err != nil {
		return false, err
	}
	return svc != nil, nil
}

// CheckWritable checks that Stripe's secret key is armed and its posture allows
// writes.
func (r *Rail) CheckWritable(ctx context.Context, target rails.PSPTarget) error {
	ctx = r.scopedContext(ctx, target)
	_, key, err := RequireStripeSecretKey(ctx, r.railConfigs())
	if err != nil {
		return err
	}
	if clients := r.stripeClients(); clients != nil {
		if err := clients.WriteDisarmed(ctx, key); err != nil {
			return fmt.Errorf("%w: %v", rails.ErrProviderReadOnly, err)
		}
	}
	return nil
}

// CardSetupAdapter

func (r *Rail) ReadPaymentMethodCard(ctx context.Context, target rails.PSPTarget, methodRef string) (rails.VaultedCardResult, bool, error) {
	svc, err := r.accountService(ctx, target)
	if err != nil {
		return rails.VaultedCardResult{}, false, err
	}
	state, err := svc.ReadPaymentMethodCard(ctx, methodRef)
	if err != nil || state == nil {
		return rails.VaultedCardResult{}, false, err
	}
	var card models.Card
	hasCard := state.Card != nil
	if hasCard {
		card = *state.Card
	}
	return rails.VaultedCardResult{
		CustomerRef:    state.CustomerID,
		MethodRef:      state.ID,
		Card:           card,
		HasCard:        hasCard,
		Fingerprint:    state.Fingerprint,
		BillingCountry: state.BillingCountry,
		CardCountry:    state.CardCountry,
	}, true, nil
}

func (r *Rail) EditVaultedCard(ctx context.Context, target rails.PSPTarget, _, methodRef string, expMonth, expYear int, details *billing.BillingDetails, idempotencyKey string) error {
	svc, err := r.accountService(ctx, target)
	if err != nil {
		return fmt.Errorf("%w: %v", rails.ErrAccountNotArmed, err)
	}
	return svc.EditPaymentMethodCard(ctx, methodRef, expMonth, expYear, details, idempotencyKey)
}

func (r *Rail) ConfirmCardSetup(ctx context.Context, target rails.PSPTarget, params rails.CardSetupParams, methodRef string) (rails.CardSetupResult, error) {
	svc, err := r.accountService(ctx, target)
	if err != nil {
		return rails.CardSetupResult{}, err
	}
	if strings.TrimSpace(methodRef) == "" {
		methodRef = params.MethodRef
	}
	setup, err := svc.ConfirmEngineSetup(ctx, StripeEngineSetupParams{
		MerchantID:  params.MerchantID,
		PSPID:       params.PSPID,
		CustomerID:  params.CustomerID,
		SessionID:   params.SessionID,
		CustomerRef: params.CustomerRef,
	}, methodRef)
	if err != nil {
		return rails.CardSetupResult{}, err
	}
	return cardSetupFromEngine(params.CustomerRef, setup), nil
}

func (r *Rail) ReadCardSetup(ctx context.Context, target rails.PSPTarget, params rails.CardSetupParams, setupID string) (rails.CardSetupResult, bool, error) {
	svc, err := r.accountService(ctx, target)
	if err != nil {
		return rails.CardSetupResult{}, false, err
	}
	setup, found, err := svc.ReadEngineSetup(ctx, StripeEngineSetupParams{
		MerchantID:  params.MerchantID,
		PSPID:       params.PSPID,
		CustomerID:  params.CustomerID,
		SessionID:   params.SessionID,
		CustomerRef: params.CustomerRef,
	}, setupID)
	if err != nil || !found {
		return rails.CardSetupResult{}, found, err
	}
	return cardSetupFromEngine(params.CustomerRef, setup), true, nil
}

func (r *Rail) CancelCardSetup(ctx context.Context, target rails.PSPTarget, setupID, idempotencyKey string) error {
	svc, err := r.accountService(ctx, target)
	if err != nil {
		return err
	}
	return svc.CancelSetup(ctx, setupID, idempotencyKey)
}

func (r *Rail) EnsureRemoteCustomer(ctx context.Context, target rails.PSPTarget, email, _, userID string) (string, error) {
	ctx = r.scopedContext(ctx, target)
	svc := r.requestService()
	// A failed search proves no customer absent: creating one could duplicate it.
	existing, err := svc.FindCustomerIDByAppUserID(ctx, userID)
	if err != nil {
		return "", fmt.Errorf("search stripe customer: %w", err)
	}
	if existing = strings.TrimSpace(existing); existing != "" {
		return existing, nil
	}
	created, err := svc.CreateCustomer(ctx, email, userID)
	if err != nil {
		return "", fmt.Errorf("create stripe customer: %w", err)
	}
	return created, nil
}

func cardSetupFromEngine(customerRef string, s StripeEngineSetup) rails.CardSetupResult {
	var card *models.Card
	if s.LastFour != "" || s.Brand != "" || s.ExpMonth > 0 {
		c := models.Card{Brand: s.Brand, Last4: s.LastFour, ExpMonth: s.ExpMonth, ExpYear: s.ExpYear}
		card = &c
	}
	return rails.CardSetupResult{
		ID:           s.ID,
		Status:       s.Status,
		CustomerRef:  customerRef,
		MethodRef:    s.MethodRef,
		ClientSecret: s.ClientSecret,
		Card:         card,
	}
}

// CardEngineAdapter

func (r *Rail) CreateEnginePayment(ctx context.Context, target rails.PSPTarget, params rails.EnginePaymentParams) (rails.EnginePaymentResult, error) {
	svc, err := r.accountService(ctx, target)
	if err != nil {
		return rails.EnginePaymentResult{}, err
	}
	return svc.CreateEnginePayment(ctx, params)
}

func (r *Rail) ReadEnginePayment(ctx context.Context, target rails.PSPTarget, params rails.EnginePaymentParams, reference string) (rails.EnginePaymentResult, bool, error) {
	svc, err := r.accountService(ctx, target)
	if err != nil {
		return rails.EnginePaymentResult{}, false, err
	}
	return svc.ReadEnginePayment(ctx, params, reference)
}

func (r *Rail) ReadEngineRenewal(ctx context.Context, target rails.PSPTarget, params rails.EnginePaymentParams) (rails.EnginePaymentResult, bool, error) {
	svc, err := r.accountService(ctx, target)
	if err != nil {
		return rails.EnginePaymentResult{}, false, err
	}
	return svc.ReadEngineRenewal(ctx, params)
}

func (r *Rail) FinalizeEngineDecline(ctx context.Context, target rails.PSPTarget, params rails.EnginePaymentParams, reference string) (rails.EnginePaymentResult, error) {
	svc, err := r.accountService(ctx, target)
	if err != nil {
		return rails.EnginePaymentResult{}, err
	}
	return svc.FinalizeEngineDecline(ctx, params, reference)
}

func (r *Rail) CancelAbandonedEnginePayment(ctx context.Context, target rails.PSPTarget, params rails.EnginePaymentParams, reference string) (rails.EnginePaymentResult, error) {
	svc, err := r.accountService(ctx, target)
	if err != nil {
		return rails.EnginePaymentResult{}, err
	}
	return svc.CancelAbandonedEnginePayment(ctx, params, reference)
}

func (r *Rail) ReadEngineAuthenticationSecret(ctx context.Context, target rails.PSPTarget, params rails.EnginePaymentParams, reference string, customerID uuid.UUID) (string, error) {
	svc, err := r.accountService(ctx, target)
	if err != nil {
		return "", err
	}
	return svc.EngineAuthenticationSecret(ctx, params, reference, customerID)
}

func (r *Rail) VerifyPaymentMethod(ctx context.Context, target rails.PSPTarget, customerRef, methodRef, idempotencyKey string) (rails.CardSetupResult, error) {
	svc, err := r.accountService(ctx, target)
	if err != nil {
		return rails.CardSetupResult{}, fmt.Errorf("%w: %v", rails.ErrAccountNotArmed, err)
	}
	v, err := svc.VerifyPaymentMethod(ctx, customerRef, methodRef, idempotencyKey)
	if err != nil {
		return rails.CardSetupResult{}, err
	}
	return rails.CardSetupResult{ID: v.ID, Status: v.Status, CustomerRef: customerRef, MethodRef: methodRef}, nil
}

// HostedCheckoutAdapter

func (r *Rail) CreateHostedCheckout(ctx context.Context, target rails.PSPTarget, req rails.HostedCheckoutRequest) (rails.HostedCheckoutResult, error) {
	ctx = r.scopedContext(ctx, target)
	if err := moneyutil.RequireFiatCurrency(req.Currency); err != nil {
		return rails.HostedCheckoutResult{}, err
	}
	stripeProc, _, err := RequireStripeSecretKey(ctx, r.railConfigs())
	if err != nil {
		return rails.HostedCheckoutResult{}, err
	}
	if len(req.Lines) == 0 || req.OrderID == "" {
		return rails.HostedCheckoutResult{}, errors.New("invalid invoice purchase price")
	}
	for _, line := range req.Lines {
		if line.UnitAmount < 0 || strings.TrimSpace(line.Name) == "" {
			return rails.HostedCheckoutResult{}, errors.New("invalid invoice purchase price")
		}
	}
	values := url.Values{}
	values.Set("mode", "payment")
	values.Set("success_url", req.SuccessURL)
	values.Set("cancel_url", req.CancelURL)
	values.Set("client_reference_id", req.UserID)
	if customerID := strings.TrimSpace(req.CustomerRef); customerID != "" {
		values.Set("customer", customerID)
	} else if email := strings.TrimSpace(req.CustomerEmail); email != "" {
		values.Set("customer_email", email)
	}
	for i, line := range req.Lines {
		prefix := fmt.Sprintf("line_items[%d]", i)
		qty := line.Quantity
		if qty <= 0 {
			qty = 1
		}
		values.Set(prefix+"[price_data][currency]", strings.ToLower(req.Currency))
		values.Set(prefix+"[price_data][unit_amount]", strconv.FormatInt(int64(line.UnitAmount), 10))
		values.Set(prefix+"[price_data][product_data][name]", line.Name)
		values.Set(prefix+"[quantity]", strconv.FormatInt(qty, 10))
	}
	values.Set("adaptive_pricing[enabled]", "false")
	values.Set("metadata[user_id]", req.UserID)
	if req.OperationID != uuid.Nil {
		values.Set("metadata[order_attempt_id]", billing.ProviderOperationID(req.OperationID).String())
	}
	if req.OrderID != "" {
		values.Set("metadata[order_id]", req.OrderID)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, stripeapi.APIBase+"/v1/checkout/sessions", strings.NewReader(values.Encode()))
	if err != nil {
		return rails.HostedCheckoutResult{}, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+strings.TrimSpace(stripeProc.Stripe.SecretKey))
	httpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	stripeapi.SetIdempotencyKey(httpReq, stripeCheckoutIdempotencyKey(req.IdempotencyKey))

	resp, err := r.stripeClients().Client(0).Do(httpReq)
	if err != nil {
		return rails.HostedCheckoutResult{}, fmt.Errorf("%w: stripe checkout failed: %w", rails.ErrTransportAmbiguous, err)
	}
	defer resp.Body.Close()
	body, err := stripeapi.ReadBody(resp.Body, 0)
	if err != nil {
		return rails.HostedCheckoutResult{}, fmt.Errorf("%w: read stripe checkout response: %w", rails.ErrTransportAmbiguous, err)
	}
	if resp.StatusCode >= 400 {
		msg := ParseStripeAPIError(body)
		if msg == "" {
			msg = fmt.Sprintf("stripe checkout failed (%d)", resp.StatusCode)
		}
		if resp.StatusCode >= 500 || resp.StatusCode == http.StatusConflict {
			return rails.HostedCheckoutResult{}, fmt.Errorf("%w: %s", rails.ErrRequiresVerification, msg)
		}
		return rails.HostedCheckoutResult{}, errors.New(msg)
	}
	var out struct {
		ID  string `json:"id"`
		URL string `json:"url"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return rails.HostedCheckoutResult{}, fmt.Errorf("%w: stripe checkout parse failed: %w", rails.ErrRequiresVerification, err)
	}
	if strings.TrimSpace(out.URL) == "" || strings.TrimSpace(out.ID) == "" {
		return rails.HostedCheckoutResult{}, fmt.Errorf("%w: stripe checkout returned no session", rails.ErrRequiresVerification)
	}
	return rails.HostedCheckoutResult{SessionID: out.ID, URL: out.URL, ExpiresAt: req.ExpiresAt}, nil
}

func (r *Rail) ReadHostedCheckout(ctx context.Context, target rails.PSPTarget, sessionID string) (rails.HostedCheckoutSession, error) {
	return r.stripeCheckoutSessionOp(ctx, target, sessionID, false)
}

func (r *Rail) ExpireHostedCheckout(ctx context.Context, target rails.PSPTarget, sessionID string) (rails.HostedCheckoutSession, error) {
	return r.stripeCheckoutSessionOp(ctx, target, sessionID, true)
}

func (r *Rail) stripeCheckoutSessionOp(ctx context.Context, target rails.PSPTarget, id string, expire bool) (rails.HostedCheckoutSession, error) {
	ctx = r.scopedContext(ctx, target)
	clients := r.stripeClients()
	if clients == nil {
		return rails.HostedCheckoutSession{}, errors.New("stripe is unavailable")
	}
	_, secret, err := RequireStripeSecretKey(ctx, r.railConfigs())
	if err != nil {
		return rails.HostedCheckoutSession{}, err
	}
	method, path := http.MethodGet, stripeapi.APIBase+"/v1/checkout/sessions/"+url.PathEscape(id)
	if expire {
		method, path = http.MethodPost, path+"/expire"
	}
	req, err := http.NewRequestWithContext(ctx, method, path, nil)
	if err != nil {
		return rails.HostedCheckoutSession{}, err
	}
	req.Header.Set("Authorization", "Bearer "+secret)
	if expire {
		stripeapi.SetIdempotencyKey(req, stripeCheckoutIdempotencyKey("expire:"+id))
	}
	resp, err := clients.Client(0).Do(req)
	if err != nil {
		return rails.HostedCheckoutSession{}, err
	}
	defer resp.Body.Close()
	body, err := stripeapi.ReadBody(resp.Body, 1<<20)
	if err != nil {
		return rails.HostedCheckoutSession{}, fmt.Errorf("read stripe checkout session %s: %w", id, err)
	}
	if resp.StatusCode >= 400 {
		if expire && resp.StatusCode == http.StatusBadRequest {
			return r.stripeCheckoutSessionOp(ctx, target, id, false)
		}
		return rails.HostedCheckoutSession{}, fmt.Errorf("stripe checkout session %s: %s", id, ParseStripeAPIError(body))
	}
	var out struct {
		ID            string `json:"id"`
		Status        string `json:"status"`
		PaymentStatus string `json:"payment_status"`
		PaymentIntent string `json:"payment_intent"`
		AmountTotal   int64  `json:"amount_total"`
		Currency      string `json:"currency"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return rails.HostedCheckoutSession{}, err
	}
	session := rails.HostedCheckoutSession{
		ID:            out.ID,
		Status:        out.Status,
		PaymentStatus: out.PaymentStatus,
		PaymentIntent: out.PaymentIntent,
		Currency:      out.Currency,
		AmountTotal:   out.AmountTotal,
	}
	if session.Status == "complete" && session.PaymentStatus == "unpaid" && strings.TrimSpace(session.PaymentIntent) != "" {
		session.PaymentIntentStatus = r.readHostedCheckoutPaymentIntentStatus(ctx, clients, secret, session.PaymentIntent)
	}
	return session, nil
}

func (r *Rail) readHostedCheckoutPaymentIntentStatus(ctx context.Context, clients *stripeapi.Factory, secret, paymentIntentID string) string {
	paymentIntentID = strings.TrimSpace(paymentIntentID)
	if paymentIntentID == "" {
		return ""
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, stripeapi.APIBase+"/v1/payment_intents/"+url.PathEscape(paymentIntentID), nil)
	if err != nil {
		return ""
	}
	req.Header.Set("Authorization", "Bearer "+secret)
	resp, err := clients.Client(0).Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	body, err := stripeapi.ReadBody(resp.Body, 1<<20)
	if err != nil || resp.StatusCode >= 400 {
		return ""
	}
	var pi struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(body, &pi); err != nil || pi.ID != paymentIntentID {
		return ""
	}
	return strings.TrimSpace(pi.Status)
}

func (r *Rail) CreateHostedUpgrade(context.Context, rails.PSPTarget, rails.HostedUpgradeRequest) (string, error) {
	return "", errors.New("stripe does not use hosted upgrade URLs")
}

func (r *Rail) SaleSubscriptionMetadataKey() string { return "" }

func stripeCheckoutIdempotencyKey(key string) string {
	key = strings.TrimSpace(key)
	if key == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(key))
	return "openrails-stripe-checkout-" + hex.EncodeToString(sum[:])
}

// SubscriptionChangeAdapter

func (r *Rail) GetSubscriptionState(ctx context.Context, target rails.PSPTarget, subscriptionID string) (rails.StripeSubscriptionState, error) {
	ctx = r.scopedContext(ctx, target)
	state, found, err := r.requestService().GetSubscriptionState(ctx, subscriptionID)
	if err != nil {
		return rails.StripeSubscriptionState{}, err
	}
	if !found {
		return rails.StripeSubscriptionState{}, rails.ErrNotFound
	}
	return state, nil
}

func (r *Rail) ChangeSubscriptionPrice(ctx context.Context, target rails.PSPTarget, params rails.StripePriceChangeParams) (rails.StripeSubscriptionState, error) {
	ctx = r.scopedContext(ctx, target)
	return r.requestService().ChangeSubscriptionPrice(ctx, params)
}

func (r *Rail) CreateScheduleFromSubscription(ctx context.Context, target rails.PSPTarget, subscriptionID, key string) (rails.StripeScheduleState, error) {
	ctx = r.scopedContext(ctx, target)
	return r.requestService().CreateScheduleFromSubscription(ctx, subscriptionID, key)
}

func (r *Rail) GetScheduleState(ctx context.Context, target rails.PSPTarget, scheduleID string) (rails.StripeScheduleState, error) {
	ctx = r.scopedContext(ctx, target)
	state, found, err := r.requestService().GetScheduleState(ctx, scheduleID)
	if err != nil {
		return rails.StripeScheduleState{}, err
	}
	if !found {
		return rails.StripeScheduleState{}, rails.ErrNotFound
	}
	return state, nil
}

func (r *Rail) SetSchedulePhases(ctx context.Context, target rails.PSPTarget, params rails.StripeSchedulePhasesParams) (rails.StripeScheduleState, error) {
	ctx = r.scopedContext(ctx, target)
	return r.requestService().SetSchedulePhases(ctx, params)
}

func (r *Rail) ListActiveSubscriptions(ctx context.Context, target rails.PSPTarget, customerRef string) ([]rails.StripeSubscriptionSummary, error) {
	ctx = r.scopedContext(ctx, target)
	return r.requestService().ListActiveSubscriptionsForCustomer(ctx, customerRef)
}

func (r *Rail) InspectSchedule(context.Context, rails.PSPTarget, string, string) (rails.ScheduleCheckResult, error) {
	return rails.ScheduleCheckResult{}, errors.New("stripe does not use NMI gateway schedules")
}

func (r *Rail) UpdateScheduleAmount(context.Context, rails.PSPTarget, string, string, moneyutil.Cents, int) error {
	return errors.New("stripe does not use NMI gateway schedules")
}

func (r *Rail) UpdateSchedulePlan(context.Context, rails.PSPTarget, string, string) error {
	return errors.New("stripe does not use NMI gateway schedules")
}

func (r *Rail) VerifyNamedPlan(context.Context, rails.PSPTarget, string, string, moneyutil.Cents, *int, *int) (bool, error) {
	return false, errors.New("stripe does not use NMI plans")
}

// PriceMigrationPusher

func (r *Rail) PushPriceMigration(ctx context.Context, target rails.PSPTarget, req rails.PriceMigrationPushRequest) error {
	if req.Subscription == nil {
		return errors.New("stripe price migration: subscription is required")
	}
	sub := req.Subscription
	if sub.CurrentPeriodStartsAt == nil || sub.CurrentPeriodStartsAt.IsZero() {
		return &rails.PriceMigrationBlockedError{Reason: "rail_push_failed", Detail: "subscription's current period start is unknown"}
	}
	if sub.CurrentPeriodEndsAt == nil || sub.CurrentPeriodEndsAt.IsZero() {
		return &rails.PriceMigrationBlockedError{Reason: "rail_push_failed", Detail: "subscription's current period end is unknown"}
	}
	ctx = r.scopedContext(ctx, target)
	return r.requestService().ScheduleSubscriptionPriceChange(
		ctx,
		req.IdempotencyKey,
		sub.RailSubscriptionID,
		req.SourceProviderRef,
		req.TargetProviderRef,
		*sub.CurrentPeriodStartsAt,
		*sub.CurrentPeriodEndsAt,
		req.BillingCycleDays,
		req.BillingIntervalMonths,
	)
}

// PriceMigrationReleaser

func (r *Rail) ReleaseSubscriptionSchedule(ctx context.Context, target rails.PSPTarget, scheduleID, idempotencyKey string) (rails.StripeScheduleState, error) {
	ctx = r.scopedContext(ctx, target)
	return r.requestService().ReleaseSubscriptionSchedule(ctx, scheduleID, idempotencyKey)
}

// StripeSubscriptionItemAdapter

func (r *Rail) CreateSubscriptionItem(ctx context.Context, target rails.PSPTarget, params rails.StripeCreateSubscriptionItemParams) (rails.StripeSubscriptionItemState, error) {
	ctx = r.scopedContext(ctx, target)
	return r.requestService().CreateSubscriptionItem(ctx, params)
}

func (r *Rail) UpdateSubscriptionItem(ctx context.Context, target rails.PSPTarget, params rails.StripeUpdateSubscriptionItemParams) (rails.StripeSubscriptionItemState, error) {
	ctx = r.scopedContext(ctx, target)
	return r.requestService().UpdateSubscriptionItem(ctx, params)
}

func (r *Rail) DeleteSubscriptionItem(ctx context.Context, target rails.PSPTarget, params rails.StripeDeleteSubscriptionItemParams) (rails.StripeSubscriptionItemState, error) {
	ctx = r.scopedContext(ctx, target)
	return r.requestService().DeleteSubscriptionItem(ctx, params)
}
