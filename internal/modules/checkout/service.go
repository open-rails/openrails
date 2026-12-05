package checkout

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// TierChangeResponse represents the response from a tier change operation.
type TierChangeResponse = billing.SubscriptionChange

// TierChangePreviewResponse is the non-mutating dry-run of a tier change: it
// reports what a confirm WOULD charge now and at the next renewal, without
// touching Stripe or the local subscription. The frontend renders it as a
// "Right now: $X / On <date>: $Y" confirmation before calling change.
type TierChangePreviewResponse = billing.SubscriptionChangePreview

// PurchaseService handles unified purchase for subscriptions and one-time purchases
type PurchaseService struct {
	SubscriptionRepo         *subscriptions.SubscriptionRepo
	ProductService           *catalog.ProductService
	PriceService             *catalog.PriceService
	PaymentService           *payments.PaymentService
	EntitlementService       *entitlements.EntitlementService
	NMISaleService           *NMISaleService
	CustodianSaleService     *CustodianSaleService
	RailPaymentMethodService *payments.RailPaymentMethodService
	MerchantSecrets          merchants.MerchantSecretReader
	ProviderSecrets          *merchants.Service
	// Intents executes durable write-ahead provider intents; a new
	// membership's charge goes through it.
	Intents   *intents.Runner
	Lifecycle *subscriptions.SubscriptionLifecycleService
	clock     clockwork.Clock
	Config    *billing.Config
	// Posture gates provider writes per merchant; nil parks them.
	Posture intents.ModeView
	Rails   railresolve.Source
	// RailsRegistry dispatches rail-specific checkout, vault, hosted checkout,
	// and subscription change capabilities.
	RailsRegistry *rails.Registry
	// Custodians is the runtime's unified custodian capability registry.
	Custodians *custodians.Registry
	Log        *slog.Logger
}

func (s *PurchaseService) SetSubscriptionLifecycleService(l *subscriptions.SubscriptionLifecycleService) {
	s.Lifecycle = l
}

func (s *PurchaseService) Clock() clockwork.Clock {
	return s.clock
}

// now returns the current time from the service's clock, or time.Now() if no clock is set.
func (s *PurchaseService) now() time.Time { return timeutil.FirstClock(s.clock).Now() }

// NewPurchaseService creates a new PurchaseService
func NewPurchaseService(logger *slog.Logger,
	subscriptionRepo *subscriptions.SubscriptionRepo,
	productService *catalog.ProductService,
	priceService *catalog.PriceService,
	paymentService *payments.PaymentService,
	entitlementService *entitlements.EntitlementService,
	railPMService *payments.RailPaymentMethodService,
	cfg *billing.Config,
	railSet railresolve.Source,
	clocks ...clockwork.Clock,
) *PurchaseService {
	clock := timeutil.FirstClock(clocks...)
	service := &PurchaseService{
		SubscriptionRepo:         subscriptionRepo,
		ProductService:           productService,
		PriceService:             priceService,
		PaymentService:           paymentService,
		EntitlementService:       entitlementService,
		RailPaymentMethodService: railPMService,
		clock:                    clock,
		Config:                   cfg,
		Rails:                    railSet,
		Log:                      logger,
	}
	service.NMISaleService = NewNMISaleService(clock, railPMService)
	service.CustodianSaleService = &CustodianSaleService{
		clock: clock,
		Rails: railSet,
		Log:   logger,
	}
	if railPMService != nil {
		service.CustodianSaleService.DB = railPMService.DB
	}
	service.NMISaleService.Custody = service.CustodianSaleService
	return service
}

// processCCBillUpgrade handles CCBill subscription upgrades
// Returns a FlexForm URL for the upgrade that the client can redirect to
func (s *PurchaseService) processCCBillUpgrade(
	ctx context.Context,
	user *CustomerIdentity,
	newPrice *models.Price,
	existingSub *models.Subscription,
) (*PurchaseResponse, error) {
	hosted, ok := rails.As[rails.HostedCheckoutAdapter](s.RailsRegistry, models.RailCCBill)
	if !ok {
		return nil, errors.New("CCBill hosted checkout adapter is not configured")
	}

	if existingSub.Rail != models.RailCCBill {
		return nil, errors.New("existing subscription is not a CCBill subscription")
	}
	if existingSub.RailSubscriptionID == "" {
		return nil, errors.New("existing subscription is missing CCBill reference")
	}

	flexID, hasCCBill := newPrice.GetCCBillFlexID()
	if !hasCCBill {
		return nil, fmt.Errorf("target price %s is not configured for CCBill", newPrice.ID)
	}

	// User must have verified email for CCBill payments
	if user.Email == nil || strings.TrimSpace(*user.Email) == "" {
		return nil, errors.New("verified email required for CCBill payments")
	}

	// User must have a username for CCBill (used for webhook resolution via profiles.users)
	if user.Username == "" {
		return nil, errors.New("username required for CCBill payments")
	}

	mid, _ := merchant.Require(ctx)
	target := rails.PSPTarget{
		MerchantID: mid,
		ID:         existingSub.PspID,
		Rail:       models.RailCCBill,
	}
	redirectURL, err := hosted.CreateHostedUpgrade(ctx, target, rails.HostedUpgradeRequest{
		Username:                user.Username,
		Email:                   *user.Email,
		FlexID:                  flexID,
		Currency:                newPrice.Currency,
		ExistingSubscriptionRef: existingSub.RailSubscriptionID,
	})
	if errors.Is(err, rails.ErrProviderReadOnly) {
		return nil, ErrProviderWritesDisabled
	}
	if err != nil {
		return nil, fmt.Errorf("failed to generate CCBill upgrade FlexForm URL: %w", err)
	}

	s.Log.InfoContext(ctx, "Generated CCBill upgrade FlexForm URL via purchase", "user_id", user.ID, "subscription_id", existingSub.ID, "current_price_id", existingSub.PriceID, "target_price_id", newPrice.ID, "rail_subscription_id", existingSub.RailSubscriptionID)

	return &PurchaseResponse{
		Status:         "redirect_required",
		Action:         "upgrade",
		Message:        "Redirect to CCBill upgrade form",
		RedirectURL:    redirectURL,
		SubscriptionID: &existingSub.ID,
	}, nil
}

// resolveStripeCustomerWith returns the user's Stripe customer id on target, in
// priority order: that account's local mapping, Stripe Customer Search on
// metadata[app_user_id], then a fresh idempotent customer. A resolved customer
// is upserted into that account's mapping so the link survives a missed
// webhook. A customer id is valid only on the account that minted it, so
// another account's mapping is never read.
// "" (no error) only when the dependencies are unavailable; the caller then
// falls back to customer_email.
func resolveStripeCustomerWith(ctx context.Context, database *db.DB, vault rails.CardVaultAdapter, target rails.PSPTarget, user *CustomerIdentity) (string, error) {
	if user == nil || strings.TrimSpace(user.ID) == "" {
		return "", nil
	}
	if database == nil || vault == nil {
		// Without these wired we cannot manage a durable customer; fall back to
		// the email-only path rather than failing the purchase.
		return "", nil
	}
	if target.ID == uuid.Nil {
		return "", errors.New("Stripe customer resolution needs an account-bound client")
	}
	ctx = db.WithPSPID(ctx, target.ID)
	customer, err := db.ResolveCustomerID(user.ID)
	if err != nil {
		return "", err
	}

	// 1. Local mapping.
	customerID, err := payments.GetRailAccountIDForPSP(ctx, database, customer, "stripe")
	if err != nil && !db.IsNotFound(err) {
		return "", fmt.Errorf("lookup stripe customer mapping: %w", err)
	}
	customerID = strings.TrimSpace(customerID)

	// 2. Remote search / idempotent create via the rail adapter.
	if customerID == "" {
		resolved, err := vault.EnsureRemoteCustomer(ctx, target, userEmail(user), "", user.ID)
		if err != nil {
			return "", fmt.Errorf("resolve stripe customer: %w", err)
		}
		customerID = strings.TrimSpace(resolved)
	}

	if customerID == "" {
		return "", nil
	}

	// Record the mapping at purchase time, not only via webhook.
	if err := payments.UpsertRailCustomer(ctx, database, user.ID, "stripe", customerID); err != nil {
		return "", fmt.Errorf("record stripe customer mapping: %w", err)
	}
	return customerID, nil
}

// userEmail returns the caller's email when present, so Stripe Checkout can
// prefill it on the hosted page and route the receipt. Empty when unknown —
// Stripe collects it on the page in that case.
func userEmail(user *CustomerIdentity) string {
	if user == nil || user.Email == nil {
		return ""
	}
	return strings.TrimSpace(*user.Email)
}

type stripeCheckoutInlinePrice struct {
	Name        string
	Currency    string
	AmountMinor moneyutil.Cents
}

type stripeCheckoutParams struct {
	InlinePrice   stripeCheckoutInlinePrice
	SuccessURL    string
	CancelURL     string
	UserID        string
	CustomerID    string // resolved Stripe customer (cus_...); takes precedence over CustomerEmail
	CustomerEmail string
	// OperationID is the collection the session pays (pin_), sent as
	// metadata order_attempt_id.
	OperationID string
	// InvoiceID names the invoice or checkout session a payment-mode session
	// pays.
	InvoiceID      string
	IdempotencyKey string
}

// stripeCheckoutSession is a Checkout Session as OpenRails reads it.
type stripeCheckoutSession struct {
	ID            string `json:"id"`
	URL           string `json:"url"`
	Status        string `json:"status"`
	PaymentStatus string `json:"payment_status"`
	PaymentIntent string `json:"payment_intent"`
	AmountTotal   int64  `json:"amount_total"`
	Currency      string `json:"currency"`
}

func (s *PurchaseService) createStripeCheckoutSession(ctx context.Context, params stripeCheckoutParams) (stripeCheckoutSession, error) {
	if err := moneyutil.RequireFiatCurrency(params.InlinePrice.Currency); err != nil {
		return stripeCheckoutSession{}, err
	}
	if params.InlinePrice.AmountMinor < 0 || strings.TrimSpace(params.InlinePrice.Name) == "" || params.InvoiceID == "" {
		return stripeCheckoutSession{}, errors.New("invalid invoice purchase price")
	}
	hosted, ok := rails.As[rails.HostedCheckoutAdapter](s.RailsRegistry, models.RailStripe)
	if !ok {
		return stripeCheckoutSession{}, errors.New("stripe checkout adapter is not configured")
	}
	mid, _ := merchant.Require(ctx)
	target := rails.PSPTarget{MerchantID: mid, ID: db.PSPIDFromContext(ctx), Rail: models.RailStripe}
	var opID uuid.UUID
	if raw := strings.TrimSpace(params.OperationID); raw != "" {
		if parsed, err := billing.ParseProviderIntentID(raw); err == nil {
			opID = parsed.UUID()
		} else if parsedUUID, err := uuid.Parse(raw); err == nil {
			opID = parsedUUID
		}
	}
	res, err := hosted.CreateHostedCheckout(ctx, target, rails.HostedCheckoutRequest{
		OperationID:    opID,
		MerchantID:     mid.UUID(),
		UserID:         params.UserID,
		OrderID:        params.InvoiceID,
		CustomerRef:    params.CustomerID,
		CustomerEmail:  params.CustomerEmail,
		Mode:           "payment",
		Currency:       params.InlinePrice.Currency,
		AmountMinor:    params.InlinePrice.AmountMinor,
		Lines:          []rails.HostedCheckoutLine{{Name: params.InlinePrice.Name, UnitAmount: params.InlinePrice.AmountMinor, Currency: params.InlinePrice.Currency, Quantity: 1}},
		SuccessURL:     params.SuccessURL,
		CancelURL:      params.CancelURL,
		IdempotencyKey: params.IdempotencyKey,
	})
	if err != nil {
		return stripeCheckoutSession{}, err
	}
	return stripeCheckoutSession{ID: res.SessionID, URL: res.URL}, nil
}

func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

func validateTierChangeSubscriptionStatus(subscription *models.Subscription) error {
	if subscription.Status == models.StatusActive || subscription.Status == models.StatusPastDue {
		return nil
	}
	return &TierChangeError{Code: billing.CodeSubscriptionNotActive, Message: "only active or past-due subscriptions can change tier"}
}

func (s *PurchaseService) validateTierChangePreviewTarget(
	ctx context.Context,
	existingSub *models.Subscription,
	currentPrice, newPrice *models.Price,
	user *CustomerIdentity,
	action string,
) error {
	switch {
	case existingSub.Rail == models.RailStripe:
		if _, ok := newPrice.GetStripeConfig(); !ok {
			return &TierChangeError{Code: billing.CodeSubscriptionChangeRequiresLinkedPlan, Message: "target price not configured for Stripe"}
		}
		if action == "downgrade" {
			if _, ok := currentPrice.GetStripeConfig(); !ok {
				return &TierChangeError{Code: billing.CodeSubscriptionChangeProviderConflict, Message: "current price not configured for Stripe"}
			}
		}
	case rails.IsNMI(existingSub.Rail):
		target, err := s.resolveRailTargetForPSP(ctx, string(existingSub.Rail), existingSub.PspID)
		if err != nil {
			return err
		}
		if _, err := requireNMIPlanForTarget(newPrice, target); err != nil {
			return err
		}
	case existingSub.Rail == models.RailCCBill:
		if action == "downgrade" {
			return &TierChangeError{Code: billing.CodeSubscriptionChangeUnsupportedOnRail, Message: "CCBill subscription downgrades are not supported"}
		}
		if _, ok := newPrice.GetCCBillFlexID(); !ok {
			return &TierChangeError{Code: billing.CodeSubscriptionChangeRequiresLinkedPlan, Message: "target price is not configured for CCBill"}
		}
		if user.Email == nil || strings.TrimSpace(*user.Email) == "" || strings.TrimSpace(user.Username) == "" {
			return &TierChangeError{Code: billing.CodeCustomerEmailRequired, Message: "verified customer email and username are required for CCBill"}
		}
	case existingSub.Rail == models.RailSolana:
		if !priceHasSolanaRecurring(newPrice) {
			return &TierChangeError{Code: billing.CodeSubscriptionChangeRequiresLinkedPlan, Message: "target price is not configured for Solana recurring billing"}
		}
	default:
		return &TierChangeError{Code: billing.CodeSubscriptionChangeUnsupportedOnRail, Message: fmt.Sprintf("unsupported rail: %s", existingSub.Rail)}
	}
	return nil
}

// formatMinorAmount renders an internal micro-unit amount as currency copy,
// e.g. (60_010_000,"usd") -> "$60.010000".
func formatMinorAmount(micros int64, currency string) string {
	symbol := "$"
	if !strings.EqualFold(strings.TrimSpace(currency), "usd") {
		symbol = strings.ToUpper(strings.TrimSpace(currency)) + " "
	}
	// The currency's own scale, trimmed to its minor unit: "$3.98", not
	// "$3.980000".
	amount, _, _ := strings.Cut(moneyutil.FormatAmount(micros, currency), " ")
	if strings.HasPrefix(amount, "-") {
		return "-" + symbol + strings.TrimPrefix(amount, "-")
	}
	return symbol + amount
}

// processTierChangeStripe freezes a Stripe tier change and runs it as a
// durable operation (stripe_tier_change_intent.go). Upgrades are billed
// immediately with a reset cycle; downgrades are scheduled for period end so
// the customer keeps the tier already paid for.
func (s *PurchaseService) processTierChangeStripe(
	ctx context.Context,
	req *SubscriptionChangeRequest,
	user *CustomerIdentity,
	newPrice *models.Price,
	newProduct *models.Product,
	existingSub *models.Subscription,
	currentProduct *models.Product,
	action string,
) (*TierChangeResponse, error) {
	stripePriceID, ok := newPrice.GetStripeConfig()
	if !ok || strings.TrimSpace(stripePriceID) == "" {
		return nil, &TierChangeError{Code: billing.CodeSubscriptionChangeRequiresLinkedPlan, Message: "target price not configured for Stripe"}
	}
	if strings.TrimSpace(existingSub.RailSubscriptionID) == "" {
		return nil, &TierChangeError{Code: billing.CodeSubscriptionChangeProviderConflict, Message: "subscription missing Stripe reference"}
	}
	currentPrice := existingSub.Price
	if currentPrice == nil {
		var err error
		if currentPrice, err = s.PriceService.GetByID(ctx, existingSub.PriceID); err != nil {
			return nil, &TierChangeError{Code: billing.CodeInternalError, Message: "current price not found"}
		}
	}
	currentStripePriceID, ok := currentPrice.GetStripeConfig()
	if !ok || strings.TrimSpace(currentStripePriceID) == "" {
		return nil, &TierChangeError{Code: billing.CodeSubscriptionChangeProviderConflict, Message: "current price not configured for Stripe"}
	}
	if existingSub.Pending != nil {
		return &TierChangeResponse{
			Status:           "blocked",
			PriceID:          newPrice.PublicID,
			Rail:             "stripe",
			AmountDueNow:     "0",
			NextChargeAmount: "0",
			Message:          "You already have a tier change scheduled. Please wait for the current period to end or cancel the scheduled change first.",
		}, nil
	}
	// The Stripe object is read once before anything is frozen: the item the
	// change targets, and proof that Stripe bills the price the local
	// subscription says it does. Nothing is written here.
	changer, ok := rails.As[rails.SubscriptionChangeAdapter](s.RailsRegistry, models.RailStripe)
	if !ok {
		return nil, &TierChangeError{Code: billing.CodeServiceUnavailable, Message: "stripe subscription change adapter is not configured"}
	}
	mid, _ := merchant.Require(ctx)
	target := rails.PSPTarget{MerchantID: mid, ID: existingSub.PspID, Rail: models.RailStripe}
	state, err := changer.GetSubscriptionState(ctx, target, existingSub.RailSubscriptionID)
	found := true
	if errors.Is(err, rails.ErrNotFound) {
		found, err = false, nil
	}
	if err != nil {
		return nil, &TierChangeError{Code: billing.CodeServiceUnavailable, Message: err.Error()}
	}
	switch {
	case !found:
		return nil, &TierChangeError{Code: billing.CodeSubscriptionChangeProviderConflict, Message: "stripe subscription not found"}
	case state.ItemID == "":
		return nil, &TierChangeError{Code: billing.CodeSubscriptionChangeProviderConflict, Message: "stripe subscription item not found"}
	case state.ScheduleID != "":
		return nil, &TierChangeError{Code: billing.CodeSubscriptionChangeProviderConflict, Message: "subscription is managed by a Stripe schedule; release it before changing tier"}
	case state.PriceID != currentStripePriceID:
		return nil, &TierChangeError{Code: billing.CodeSubscriptionChangeProviderConflict, Message: "stripe bills a different price than the local subscription; reconcile before changing tier"}
	}
	now := s.now()
	payload := StripeTierChangePayload{
		Staff:          staffChange(req),
		RequestedPrice: strings.TrimSpace(req.PriceID), UserID: user.ID, SubscriptionID: existingSub.ID,
		StripeSubscriptionID: existingSub.RailSubscriptionID, StripeItemID: state.ItemID, Action: action,
		OldPriceID: existingSub.PriceID, OldStripePriceID: currentStripePriceID,
		PriceID: newPrice.ID, ProductID: newPrice.ProductID, ProductName: newProduct.DisplayName, StripePriceID: stripePriceID,
		Currency: newPrice.Currency, RecurringAmount: newPrice.Amount, AccessDurationHours: newPrice.AccessDurationHours, ProviderAccessDefault: newPrice.ProviderAccessDefault,
	}
	if action == "downgrade" {
		if existingSub.CurrentPeriodEndsAt == nil || existingSub.CurrentPeriodEndsAt.IsZero() {
			return nil, &TierChangeError{Code: billing.CodeSubscriptionChangePeriodUnknown, Message: "subscription missing current period end"}
		}
		if existingSub.CurrentPeriodStartsAt == nil || existingSub.CurrentPeriodStartsAt.IsZero() {
			return nil, &TierChangeError{Code: billing.CodeSubscriptionChangePeriodUnknown, Message: "subscription's current period start is unknown"}
		}
		periodStart := *existingSub.CurrentPeriodStartsAt
		if !existingSub.CurrentPeriodEndsAt.After(periodStart) {
			return nil, &TierChangeError{Code: billing.CodeSubscriptionChangePeriodUnknown, Message: "subscription current period is not open"}
		}
		payload.ProrationBehavior, payload.PeriodStart, payload.PeriodEnd = "none", periodStart.UTC(), existingSub.CurrentPeriodEndsAt.UTC()
		payload.BillingCycleDays = newPrice.RecurringCycleDays()
		payload.BillingIntervalMonths = newPrice.BillingIntervalMonths
	} else {
		// Model B: Stripe resets the cycle to now and invoices the proration
		// immediately. The frozen now-amount is the local estimate (matching
		// the preview); Stripe finalizes the exact proration.
		quote, err := QuoteModelBUpgrade(providerUpgradeOf(existingSub, currentPrice, newPrice), now)
		if err != nil {
			return nil, err
		}
		payload.AmountDueNow, payload.ProrationBehavior, payload.BillingCycleAnchor = quote.ChargeNow, "always_invoice", "now"
		payload.PaymentBehavior = stripePaymentBehaviorPaidOrRefused
		payload.PeriodStart, payload.PeriodEnd = quote.PeriodStart, quote.PeriodEnd
	}
	return s.enqueueStripeTierChange(ctx, existingSub, payload, tierChangeIdempotencyKey(tierChangeCustomer(user), req.IdempotencyKey))
}

// processTierChangeSolana refuses a server-side Solana tier change. Plan terms
// are immutable and a subscription is bound to one plan, so a change is
// cancel-old plus subscribe-new in one atomic transaction the customer's
// wallet signs.
func (s *PurchaseService) processTierChangeSolana(
	ctx context.Context,
	req *SubscriptionChangeRequest,
	user *CustomerIdentity,
	newPrice *models.Price,
	newProduct *models.Product,
	existingSub *models.Subscription,
	currentProduct *models.Product,
	action string,
) (*TierChangeResponse, error) {
	// Target price must carry a published Solana recurring plan, else the wallet
	// has nothing valid to subscribe to (upgrade) / no terms to schedule (downgrade).
	if !priceHasSolanaRecurring(newPrice) {
		return nil, &TierChangeError{Code: billing.CodeSubscriptionChangeRequiresLinkedPlan, Message: "target price is not configured for Solana recurring billing"}
	}

	// A Solana tier change is one atomic on-chain transaction the customer's
	// wallet signs: POST /v1/me/subscriptions/{id}/change answers it as
	// next_action. Nothing server-side can make it.
	return nil, &TierChangeError{Code: billing.CodeCustomerActionRequired, Message: "a Solana tier change is signed by the customer's wallet"}
}

// processTierChangeCCBill redirects an upgrade to CCBill's upgrade FlexForm
// and refuses a downgrade, which CCBill cannot make programmatically.
func (s *PurchaseService) processTierChangeCCBill(
	ctx context.Context,
	req *SubscriptionChangeRequest,
	user *CustomerIdentity,
	newPrice *models.Price,
	newProduct *models.Product,
	existingSub *models.Subscription,
	currentProduct *models.Product,
	action string,
) (*TierChangeResponse, error) {
	if action == "downgrade" {
		return &TierChangeResponse{
			Status:           "blocked",
			PriceID:          newPrice.PublicID,
			Rail:             "ccbill",
			AmountDueNow:     "0",
			NextChargeAmount: "0",
			Message:          "CCBill subscription downgrades are not supported. Please cancel your current subscription and wait for it to expire, then subscribe to the lower tier.",
		}, nil
	}

	purchaseResp, err := s.processCCBillUpgrade(ctx, user, newPrice, existingSub)
	if err != nil {
		return nil, err
	}

	subID := billing.SubscriptionID(existingSub.ID)
	resp := &TierChangeResponse{
		Status:           "requires_action",
		Effective:        "now",
		PriceID:          newPrice.PublicID,
		SubscriptionID:   &subID,
		Rail:             "ccbill",
		AmountDueNow:     "0",
		NextChargeAmount: "0",
		Message:          "Redirect to CCBill to complete upgrade",
	}

	if purchaseResp.RedirectURL != "" {
		redirect := purchaseResp.RedirectURL
		resp.NextAction = &billing.NextAction{Type: "redirect_to_url", URL: &redirect}
	}

	return resp, nil
}

// requireNMIPlanForTarget returns the NMI plan the resolved payment provider
// charges for this price. It never scans or falls back across a rail: with
// several accounts on one rail, each provider's plan is its own.
func requireNMIPlanForTarget(price *models.Price, target railTarget) (string, error) {
	if price == nil {
		return "", errors.New("price is required")
	}
	if id := strings.TrimSpace(pspLinkForTarget(price, target)[models.RailKeyPlanID]); id != "" {
		return id, nil
	}
	return "", fmt.Errorf("price %s is missing NMI plan configuration for payment provider %s (rail %s)", price.ID, target.PSP, target.Rail)
}
