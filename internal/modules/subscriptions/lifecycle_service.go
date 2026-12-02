package subscriptions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	identity "github.com/open-rails/openrails/internal/billingidentity"
	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/lifecycle"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/mandates"
	"github.com/open-rails/openrails/internal/modules/paymentmethods"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/payments/rails"
	"github.com/open-rails/openrails/internal/modules/solana/solanasubs"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/normalize"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// SubscriptionLifecycleService handles the complete lifecycle of subscriptions
// including membership creation, renewal, cancellation, and expiration
type SubscriptionLifecycleService struct {
	DB                  *db.DB
	Config              *billing.Config
	clock               clockwork.Clock
	ProductService      *catalog.ProductService
	PriceService        *catalog.PriceService
	EntitlementService  *entitlements.EntitlementService
	NotificationService *NotificationService
	PaymentService      *payments.PaymentService // For creating Payment records on renewal

	// providerCancel queues the durable provider cancel of a membership the
	// lifecycle ends (QueueProviderCancel). Injected in the composition root;
	// when nil a terminal outcome cannot stop the provider schedule.
	providerCancel ProviderCancelScheduler
	Log            *slog.Logger
}

func (s *SubscriptionLifecycleService) newLifecycleEntitlementService(dbb *db.DB) *entitlements.EntitlementService {
	entSvc := entitlements.NewEntitlementService(dbb, s.Clock())
	entSvc.SetClock(s.Clock())
	return entSvc
}

func (s *SubscriptionLifecycleService) assertActiveTransitionAllowed(ctx context.Context, subscription *models.Subscription, trigger string, allowOverride bool) error {
	reason, terminal := TerminalCancelReason(subscription)
	if !terminal {
		return nil
	}

	if allowOverride {
		s.Log.WarnContext(ctx, "Bypassing terminal transition guard via explicit manual override", "subscription_id", subscription.ID, "rail", subscription.Rail, "trigger", trigger, "reason", reason)
		return nil
	}

	return &TerminalTransitionBlockedError{
		SubscriptionID: subscription.ID,
		Rail:           subscription.Rail,
		FromStatus:     subscription.Status,
		ToStatus:       models.StatusActive,
		CancelType:     NormalizeCancelType(subscription.CancelType),
		Trigger:        trigger,
		Reason:         reason,
	}
}

// NewSubscriptionLifecycleService creates a new instance of SubscriptionLifecycleService
func NewSubscriptionLifecycleService(db *db.DB, productService *catalog.ProductService, priceService *catalog.PriceService, entitlementService *entitlements.EntitlementService, notificationService *NotificationService, paymentService *payments.PaymentService, clocks ...clockwork.Clock) *SubscriptionLifecycleService {
	return &SubscriptionLifecycleService{
		DB:                  db,
		Config:              nil,                            // Set via SetConfig if feature flags are needed
		clock:               timeutil.FirstClock(clocks...), // Default to real clock, can be overridden for tests
		ProductService:      productService,
		PriceService:        priceService,
		EntitlementService:  entitlementService,
		NotificationService: notificationService,
		PaymentService:      paymentService,
		Log:                 db.Log,
	}
}

// SetClock allows replacing the clock for testing
func (s *SubscriptionLifecycleService) SetClock(c clockwork.Clock) {
	s.clock = timeutil.FirstClock(c)
}

func (s *SubscriptionLifecycleService) Clock() clockwork.Clock {
	return s.clock
}

// SetConfig sets the config for feature flag access
func (s *SubscriptionLifecycleService) SetConfig(cfg *billing.Config) {
	s.Config = cfg
}

// declinedCardRefresh is the refresh a card declined as expired or reissued
// gets first when its holder must be asked (a vault charged by the card's own
// number), decided from the stored card alone. Every other holder already
// charged its current card. The job reads the vault's arming and asks the
// customer when it is not armed.
func declinedCardRefresh(ctx context.Context, d *db.DB, merchantID, methodID uuid.UUID, chargedRef string) (paymentmethods.StoredCardRefreshArgs, bool) {
	method, err := d.Gen(ctx).GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: merchantID, ID: methodID})
	if err != nil || !paymentmethods.AsksForUpdates(method) {
		return paymentmethods.StoredCardRefreshArgs{}, false
	}
	return paymentmethods.StoredCardRefreshFor(method, true, chargedRef), true
}

// SetProviderCancelScheduler injects the provider-cancel scheduler.
func (s *SubscriptionLifecycleService) SetProviderCancelScheduler(c ProviderCancelScheduler) {
	s.providerCancel = c
}

// ProviderCancelScheduler is the scheduler terminal outcomes queue their
// provider cancel on; nil when none is wired.
func (s *SubscriptionLifecycleService) ProviderCancelScheduler() ProviderCancelScheduler {
	return s.providerCancel
}

// now returns the current time from the service's clock
func (s *SubscriptionLifecycleService) now() time.Time {
	if s.clock != nil {
		return s.clock.Now()
	}
	return time.Now()
}

// CreateMembership creates a new subscription and grants associated roles
func (s *SubscriptionLifecycleService) CreateMembership(ctx context.Context, params *CreateMembershipParams) (*models.Subscription, error) {
	var (
		subscription *models.Subscription
	)

	procSubID := normalize.FromPtr(params.RailSubscriptionID)

	s.Log.DebugContext(ctx, "Starting membership creation flow", "user_id", params.UserID, "price_id", params.PriceID, "rail", params.Rail, "rail_subscription_id", procSubID, "transaction_id", params.TransactionID, "amount", suppliedAmount(params.Amount, params.Currency))

	err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		dbb := db.NewWithPgxTx(s.Log, tx)
		var err error
		subscription, _, err = s.CreateMembershipTx(ctx, dbb, params)
		return err
	})
	if err != nil {
		return nil, err
	}

	return subscription, nil
}

// CreateMembershipTx executes the membership creation logic using the provided transactional DB.
// The caller owns the transaction; notification facts commit with it.
func (s *SubscriptionLifecycleService) CreateMembershipTx(ctx context.Context, txDB *db.DB, params *CreateMembershipParams) (*models.Subscription, []*models.NotificationEvent, error) {
	if txDB == nil {
		return nil, nil, errors.New("transaction DB is required")
	}
	if params == nil || (params.InitialPaymentReversal != "" && params.Prepared == nil) {
		return nil, nil, errors.New("initial reversal requires accepted terms")
	}
	if params.CanonicalPriceID != nil && (params.Prepared == nil || *params.CanonicalPriceID == uuid.Nil || params.Rail != models.RailNMI || params.Prepared.CollectionPolicy == models.CollectionPolicyEngine) {
		return nil, nil, errors.New("canonical provider price requires accepted native NMI terms")
	}
	if params.Prepared != nil {
		terms := params.Prepared
		if txDB.Pool() != nil {
			return nil, nil, errors.New("accepted membership requires a transaction")
		}
		if err := terms.Validate(); err != nil {
			return nil, nil, err
		}
		if terms.Rail != "" && terms.Rail != params.Rail {
			return nil, nil, errors.New("membership rail contradicts accepted terms")
		}
		if params.Rail == models.RailSolana && terms.CollectionPolicy == models.CollectionPolicyEngine && terms.Rail != models.RailSolana {
			return nil, nil, errors.New("Solana membership requires its accepted wallet rail")
		}
		if terms.Rail == models.RailSolana && (params.RailSubscriptionID == nil || strings.TrimSpace(*params.RailSubscriptionID) == "") {
			return nil, nil, errors.New("Solana membership has no verified on-chain subscription")
		}
		if terms.AwaitingMethod && params.ExistingInvoiceID == nil {
			return nil, nil, errors.New("awaiting method requires a paid invoice")
		}
		if params.InitialPaymentReversal != "" && (terms.CollectionPolicy != models.CollectionPolicyEngine || terms.Amount <= 0 || params.Rail != models.RailStripe || (params.InitialPaymentReversal != "refund" && params.InitialPaymentReversal != "dispute")) {
			return nil, nil, errors.New("invalid accepted initial payment reversal")
		}
		if (terms.Amount > 0 && s.PaymentService == nil) || params.UserID != terms.CustomerID.String() || params.PriceID != terms.PriceID || db.PSPIDFromContext(ctx) != terms.PSPID || (terms.Amount > 0) != (strings.TrimSpace(params.TransactionID) != "") || (terms.CollectionPolicy != models.CollectionPolicyEngine && (params.RailSubscriptionID == nil || strings.TrimSpace(*params.RailSubscriptionID) == "")) || (terms.CollectionPolicy == models.CollectionPolicyEngine && params.Rail != models.RailSolana && params.RailSubscriptionID != nil && strings.TrimSpace(*params.RailSubscriptionID) != "") {
			return nil, nil, errors.New("membership completion contradicts accepted terms")
		}
		mid, err := merchant.Require(ctx)
		if err != nil {
			return nil, nil, err
		}
		if terms.Rail == models.RailSolana {
			// Invoice fulfillment has already recorded the wallet payment in this
			// transaction. Its membership effect carries zero additional cash.
			if err := validateSolanaEnrollmentInvoice(ctx, txDB.Gen(ctx), mid.UUID(), *terms, params.ExistingInvoiceID, *params.RailSubscriptionID); err != nil {
				return nil, nil, err
			}
		}
		prior, err := txDB.Gen(ctx).GetInitialMembershipForUpdate(ctx, gen.GetInitialMembershipForUpdateParams{MerchantID: mid.UUID(), ID: terms.SubscriptionID})
		if err != nil && !db.IsNotFound(err) {
			return nil, nil, err
		}
		if err == nil {
			sub, err := models.SubscriptionFromGen(prior)
			if err != nil {
				return nil, nil, err
			}
			provider := ""
			if params.RailSubscriptionID != nil {
				provider = strings.TrimSpace(*params.RailSubscriptionID)
			}
			if err := terms.ValidateSubscriptionIdentity(sub, params.Rail, provider); err != nil {
				return nil, nil, err
			}
			if sub.Status != models.StatusPending {
				if terms.Amount > 0 {
					payment, err := payments.NewPaymentService(txDB).GetByID(ctx, terms.PaymentID)
					if err != nil {
						return nil, nil, err
					}
					if err := paymentHasPrice(ctx, txDB, payment, terms.PriceID); err != nil {
						return nil, nil, err
					}
					if err := ValidateInitialMembershipPayment(*terms, payment, params.Rail, params.TransactionID); err != nil {
						return nil, nil, err
					}
				}
				rows, err := txDB.Gen(ctx).ListInitialMembershipAccess(ctx, gen.ListInitialMembershipAccessParams{MerchantID: mid.UUID(), SubscriptionID: terms.SubscriptionID, Before: terms.PeriodEnd, RowLimit: InitialMembershipGrantLimit})
				if err != nil {
					return nil, nil, err
				}
				if params.InitialPaymentReversal != "" {
					if sub.Status != models.StatusCanceled || len(rows) != 0 {
						return nil, nil, errors.New("reversed initial payment has active membership or grants")
					}
					return sub, nil, nil
				}
				if err := ValidateInitialMembershipHistory(mid.UUID(), *terms, rows); err != nil {
					return nil, nil, err
				}
				return sub, nil, nil
			}
			charged, err := PaymentMethodOf(ctx, txDB.Gen(ctx), sub)
			if err != nil {
				return nil, nil, err
			}
			if prior.DeletedAt != nil || sub.PriceID != terms.PriceID || sub.ProductID != terms.ProductID || !SameQuantity(sub.Quantity, terms.Quantity) || charged == nil || *charged != terms.PaymentMethodID || sub.CurrentPeriodStartsAt != nil || sub.CurrentPeriodEndsAt != nil {
				return nil, nil, errors.New("pending membership contradicts accepted first paid period")
			}
		}
		copy := *params
		copy.Amount, copy.Currency, copy.AmountProvided = terms.Amount, terms.Currency, true
		copy.CurrentPeriodStartsAt, copy.CurrentPeriodEndsAt = &terms.PeriodStart, &terms.PeriodEnd
		params = &copy
	}
	subscription, notifications, err := s.createMembershipCore(ctx, txDB, params)
	if err != nil {
		return nil, nil, err
	}
	return subscription, notifications, nil
}

func (s *SubscriptionLifecycleService) createMembershipCore(ctx context.Context, dbb *db.DB, params *CreateMembershipParams) (*models.Subscription, []*models.NotificationEvent, error) {
	if dbb == nil {
		return nil, nil, errors.New("database handle is required")
	}

	priceService := catalog.NewPriceService(dbb)
	productService := catalog.NewProductService(dbb)
	entitlementService := entitlements.NewEntitlementService(dbb, s.Clock())
	entitlementService.SetClock(s.Clock()) // Propagate clock for testing
	notificationRepo := NewNotificationService(dbb)
	subService := NewSubscriptionService(dbb, priceService, productService, nil, s.Clock())

	var price *models.Price
	var err error
	if terms := params.Prepared; terms != nil {
		price = &models.Price{ID: terms.PriceID, ProductID: terms.ProductID, Amount: terms.RecurringAmount, Currency: terms.Currency, BillingIntervalHours: new(int(terms.PeriodEnd.Sub(terms.PeriodStart) / time.Hour)), AccessDurationHours: terms.AccessDurationHours, ProviderAccessDefault: terms.ProviderAccessDefault}
		if terms.RecurringIntervalMonths != nil {
			price.BillingIntervalHours, price.BillingIntervalMonths = nil, terms.RecurringIntervalMonths
		}
	} else {
		price, err = priceService.GetByID(ctx, params.PriceID)
	}
	if err != nil {
		s.Log.ErrorContext(ctx, "Failed to load price for membership creation", "user_id", params.UserID, "price_id", params.PriceID, logx.Err(err))
		return nil, nil, fmt.Errorf("failed to get price: %w", err)
	}
	canonicalPriceID := price.ID
	if params.CanonicalPriceID != nil {
		canonicalPriceID = *params.CanonicalPriceID
	}
	s.Log.DebugContext(ctx, "Loaded price for membership creation", "user_id", params.UserID, "price_id", price.ID, "product_id", price.ProductID)

	var existingPendingSub *models.Subscription
	if params.RailSubscriptionID != nil && strings.TrimSpace(*params.RailSubscriptionID) != "" {
		found, err := subService.subscriptionRepo.GetByPSPSubscriptionIDForUpdate(ctx, string(params.Rail), strings.TrimSpace(*params.RailSubscriptionID))
		if err != nil && !db.IsNotFound(err) {
			return nil, nil, fmt.Errorf("failed to check existing subscription by rail subscription ID: %w", err)
		}
		if err == nil && params.Prepared != nil && found.ID != params.Prepared.SubscriptionID {
			return nil, nil, errors.New("provider schedule belongs to another local membership")
		}

		if err == nil && found.Status == models.StatusPending {
			if found.CustomerID.String() != params.UserID || found.ProductID != price.ProductID {
				return nil, nil, fmt.Errorf("rail subscription belongs to a different pending subscription")
			}
			existingPendingSub = found
		}
	}

	var paymentService *payments.PaymentService
	paymentRecorded := false
	if params.TransactionID != "" && s.PaymentService != nil {
		paymentService = payments.NewPaymentService(dbb, s.Clock())
		existingPayment, err := paymentService.GetByPSPTransactionID(ctx, params.Rail, params.TransactionID)
		if err != nil && !db.IsNotFound(err) {
			return nil, nil, fmt.Errorf("failed to check existing payment: %w", err)
		}
		if err == nil {
			if params.Prepared != nil {
				if err := ValidateInitialMembershipPayment(*params.Prepared, existingPayment, params.Rail, params.TransactionID); err != nil {
					return nil, nil, err
				}
			}
			if existingPayment.CustomerID.String() != params.UserID {
				return nil, nil, fmt.Errorf("payment transaction belongs to a different user")
			}
			if err := paymentHasPrice(ctx, dbb, existingPayment, price.ID); err != nil {
				return nil, nil, fmt.Errorf("payment transaction belongs to a different price")
			}
			if existingPayment.SubscriptionID == nil {
				return nil, nil, fmt.Errorf("payment transaction is not linked to a subscription")
			}
			expectedAmount := params.Amount
			if !params.AmountProvided && expectedAmount == 0 {
				expectedAmount = price.Amount
			}
			expectedCurrency := strings.TrimSpace(params.Currency)
			if expectedCurrency == "" {
				expectedCurrency = price.Currency
			}
			if err := validateCompletedPayment(existingPayment, expectedAmount, expectedCurrency); err != nil {
				return nil, nil, err
			}
			existingSubscription, err := subService.subscriptionRepo.GetByIDForUpdate(ctx, *existingPayment.SubscriptionID)
			if err != nil {
				return nil, nil, fmt.Errorf("failed to load subscription for duplicate payment transaction: %w", err)
			}
			if existingSubscription.CustomerID.String() != params.UserID {
				return nil, nil, fmt.Errorf("payment transaction subscription belongs to a different user")
			}
			switch existingSubscription.Status {
			case models.StatusActive, models.StatusPastDue:
				s.Log.DebugContext(ctx, "Membership payment already exists; skipping duplicate membership creation", "subscription_id", existingSubscription.ID, "user_id", params.UserID, "payment_id", existingPayment.ID, "transaction_id", params.TransactionID)
				return existingSubscription, nil, nil
			case models.StatusPending:
				// Continue below and activate the paid pending subscription.
			default:
				return nil, nil, fmt.Errorf("payment transaction is linked to a subscription with status %q", existingSubscription.Status)
			}
			if existingPendingSub != nil && existingPendingSub.ID != existingSubscription.ID {
				return nil, nil, fmt.Errorf("payment transaction is linked to a different pending subscription")
			}
			if existingSubscription.ProductID != price.ProductID {
				return nil, nil, fmt.Errorf("payment transaction subscription belongs to a different product")
			}
			s.Log.DebugContext(ctx, "Membership payment already exists for pending subscription; activating it", "subscription_id", existingSubscription.ID, "user_id", params.UserID, "payment_id", existingPayment.ID, "transaction_id", params.TransactionID)
			existingPendingSub = existingSubscription
			paymentRecorded = true
		}
	}

	// Our checkout, and every engine-owned membership, takes the customer's
	// slot of the product; a provider's own subscription lands beside what the
	// customer holds, as its provider bills it either way. A CCBill sale is
	// CCBill's however it began: one for a held product lands beside it, a
	// duplicate to cancel.
	activeSub, err := subService.GetActiveOrPendingByUserIDAndProductID(ctx, params.UserID, price.ProductID)
	if err != nil && !db.IsNotFound(err) {
		return nil, nil, fmt.Errorf("failed to check existing subscriptions: %w", err)
	}
	takesSlot := (params.Prepared != nil && params.Rail != models.RailCCBill) || params.Rail == models.RailSolana
	if err == nil && takesSlot && (existingPendingSub == nil || activeSub.ID != existingPendingSub.ID) {
		s.Log.WarnContext(ctx, "User already has an active, pending, or past_due subscription for this product; aborting membership creation", "user_id", params.UserID, "product_id", price.ProductID, "existing_subscription_id", activeSub.ID, "existing_price_id", activeSub.PriceID, "existing_status", activeSub.Status, "existing_rail", activeSub.Rail, "rail_subscription_id", activeSub.RailSubscriptionID)
		return nil, nil, fmt.Errorf("%w: user already has an active, pending, or past_due subscription for this product", ErrMembershipSlotTaken)
	}

	now := s.now()
	if params.Prepared != nil {
		now = params.Prepared.AcceptedAt
	}
	periodStartsAt := now
	if params.CurrentPeriodStartsAt != nil && !params.CurrentPeriodStartsAt.IsZero() {
		periodStartsAt = params.CurrentPeriodStartsAt.UTC()
	}
	var periodEndsAt time.Time
	switch {
	case params.CurrentPeriodEndsAt != nil && !params.CurrentPeriodEndsAt.IsZero() && params.CurrentPeriodEndsAt.After(periodStartsAt):
		periodEndsAt = params.CurrentPeriodEndsAt.UTC()
	case price.RecurringCycleHours() != nil:
		periodEndsAt = periodStartsAt.Add(time.Duration(*price.BillingIntervalHours) * time.Hour)
	default:
		// No provider period and no declared billing interval. A cadence
		// is never invented.
		return nil, nil, fmt.Errorf("create membership on price %s: %w", price.ID, &collection.UnknownCycleError{})
	}

	var subscription *models.Subscription
	if existingPendingSub != nil {
		existingPendingSub.PriceID = canonicalPriceID
		existingPendingSub.ProductID = price.ProductID
		existingPendingSub.Status = models.StatusActive
		existingPendingSub.Rail = params.Rail
		if params.RailSubscriptionID != nil {
			existingPendingSub.RailSubscriptionID = *params.RailSubscriptionID
		}

		existingPendingSub.AccessDurationHoursSnapshot = price.AccessDurationHours
		existingPendingSub.ProviderAccessDefaultSnapshot = price.ProviderAccessDefault
		existingPendingSub.CurrentPeriodStartsAt = &periodStartsAt
		existingPendingSub.CurrentPeriodEndsAt = &periodEndsAt
		// The pending membership already accepted its benefits. An empty
		// snapshot is not permission to adopt today's product declaration.
		existingPendingSub.StartedAt = &periodStartsAt
		existingPendingSub.CanceledAt = nil
		existingPendingSub.CancelType = nil
		existingPendingSub.CancelFeedback = nil
		existingPendingSub.EndedAt = nil
		existingPendingSub.MarkLifecycleDecision(lifecycle.Name(lifecycle.InitialPaid{}))

		if err := subService.Update(ctx, existingPendingSub); err != nil {
			return nil, nil, fmt.Errorf("failed to update subscription: %w", err)
		}
		s.Log.DebugContext(ctx, "Activating existing pending subscription record for membership creation", "subscription_id", existingPendingSub.ID, "user_id", existingPendingSub.CustomerID.String(), "price_id", existingPendingSub.PriceID, "rail", existingPendingSub.Rail, "rail_subscription_id", existingPendingSub.RailSubscriptionID, "period_start", periodStartsAt, "period_end", periodEndsAt)
		subscription = existingPendingSub
	} else {
		subscription = &models.Subscription{
			ID:                            uuidutil.NewV7(),
			CustomerID:                    identity.CustomerIDFromString(params.UserID).UUID(),
			ProductID:                     price.ProductID,
			PriceID:                       canonicalPriceID,
			AccessDurationHoursSnapshot:   price.AccessDurationHours,
			ProviderAccessDefaultSnapshot: price.ProviderAccessDefault,
			Status:                        models.StatusActive,
			Rail:                          params.Rail,
			RailSubscriptionID: func() string {
				if params.RailSubscriptionID != nil {
					return *params.RailSubscriptionID
				}
				return ""
			}(),
			CurrentPeriodStartsAt: &periodStartsAt,
			CurrentPeriodEndsAt:   &periodEndsAt,
			StartedAt:             &periodStartsAt,
		}
		// A start its provider states none of is its first period's, the
		// earliest evidence.
		if params.StartedAt != nil && params.StartedAt.Before(periodStartsAt) {
			started := params.StartedAt.UTC()
			subscription.StartedAt = &started
		}
		// OpenRails' cranker collects every Solana membership.
		if params.Rail == models.RailSolana {
			subscription.CollectionPolicy = models.CollectionPolicyEngine
		}

		if terms := params.Prepared; terms != nil {
			subscription.ID, subscription.PspID, subscription.Quantity = terms.SubscriptionID, terms.PSPID, CloneQuantity(terms.Quantity)
			subscription.CollectionPolicy = terms.CollectionPolicy
			if subscription.PaymentMethodID, err = ownCardAtPurchase(ctx, dbb, subscription, terms.PaymentMethodID); err != nil {
				return nil, nil, err
			}
			metadata, err := json.Marshal(params.PaymentMetadata)
			if err != nil {
				return nil, nil, fmt.Errorf("accepted membership metadata: %w", err)
			}
			subscription.Metadata = metadata
			if terms.AwaitingMethod {
				subscription.Status = models.StatusAwaitingMethod
				deadline, err := awaitMethodDeadline(ctx, dbb, priceService, subscription)
				if err != nil {
					return nil, nil, err
				}
				subscription.GraceEndsAt = &deadline
			}
		}
		if params.Prepared != nil && params.Prepared.CancelAfterInitial {
			if _, err := Transition(subscription, lifecycle.Cancel{Kind: lifecycle.CancelUser, At: params.Prepared.AcceptedAt}, params.Prepared.AcceptedAt); err != nil {
				return nil, nil, err
			}
		}
		if params.InitialPaymentReversal != "" {
			at := s.now().UTC()
			kind := models.CancelTypeMerchant
			if params.InitialPaymentReversal == "dispute" {
				kind = models.CancelTypeChargeback
			}
			subscription.Status = models.StatusCanceled
			subscription.CancelType = &kind
			subscription.CanceledAt = &at
			subscription.EndedAt = &at
			subscription.CurrentPeriodEndsAt = &at
			if subscription.CurrentPeriodStartsAt != nil && !subscription.CurrentPeriodStartsAt.Before(at) {
				start := at.Add(-time.Microsecond)
				subscription.CurrentPeriodStartsAt = &start
			}
		}
		if err := subService.Create(ctx, subscription); err != nil {
			return nil, nil, fmt.Errorf("failed to create subscription: %w", err)
		}
		// A successor keeps the checkout that won its customer, before any
		// of its bills is written.
		if from := params.succeeds(); from != nil {
			mid, err := merchant.Require(ctx)
			if err != nil {
				return nil, nil, err
			}
			if _, err := subscriptionlog.Write(ctx, dbb.Gen(ctx), mid.UUID(), []uuid.UUID{subscription.ID}, subscriptionlog.By(ctx, ""), func(q *gen.Queries) ([]gen.BillingSubscription, error) {
				return q.InheritSubscriptionCheckout(ctx, gen.InheritSubscriptionCheckoutParams{MerchantID: mid.UUID(), ID: subscription.ID, PredecessorID: *from})
			}); err != nil {
				return nil, nil, err
			}
		}
		s.Log.DebugContext(ctx, "Created new subscription record for membership", "subscription_id", subscription.ID, "user_id", subscription.CustomerID.String(), "price_id", subscription.PriceID, "rail", subscription.Rail, "rail_subscription_id", subscription.RailSubscriptionID, "period_start", periodStartsAt, "period_end", periodEndsAt)
	}

	subscription.Price = price

	if params.Prepared != nil && params.Prepared.Amount == 0 && params.ExistingInvoiceID == nil {
		// A free or pending accepted enrollment is still an invoice. Its
		// zero-due settlement creates no payment, while a provider schedule
		// freezes the explicitly accepted future cadence for its first bill.
		if _, err := initialBill(ctx, dbb, params, subscription, nil, now); err != nil {
			return nil, nil, err
		}
	}

	notifications := make([]*models.NotificationEvent, 0, 1)

	if entitlementService != nil && params.InitialPaymentReversal == "" {
		// A membership created with an ALREADY-elapsed period (stale import /
		// backfill shapes) grants no access window — the period is over.
		elapsed := false
		if end := subscriptionAccessEnd(subscription, &periodStartsAt); params.Prepared == nil && end != nil && !end.After(s.now().UTC()) {
			s.Log.WarnContext(ctx, "Membership period already elapsed; creating lifecycle records without granting access", "subscription_id", subscription.ID, "period_end", periodEndsAt)
			elapsed = true
		}
		if !elapsed {
			granted, err := entitlementService.AccessExistsBySource(ctx, models.AccessSourceSubscription, subscription.ID.String(), subscription.ProductID)
			if err != nil {
				return nil, nil, fmt.Errorf("failed access check: %w", err)
			}
			if !granted {
				window, err := entitlementService.PushAccess(ctx, subscriptionAccessForPeriod(subscription, periodStartsAt.UTC(), &periodEndsAt))
				if err != nil {
					return nil, nil, fmt.Errorf("failed to grant subscription access: %w", err)
				}
				if window != nil {
					s.Log.DebugContext(ctx, "Granted subscription access", "subscription_id", subscription.ID, "user_id", subscription.CustomerID.String(), "product_id", subscription.ProductID, "window_start", window.StartsAt, "window_end", window.EndsAt)
				}
			}
			var graceErr error
			if params.Prepared != nil && params.Prepared.AwaitingMethod {
				graceErr = s.dunningAccess(ctx, dbb, entitlementService, subscription, now)
			} else {
				graceErr = pushRenewalGrace(ctx, dbb, entitlementService, subscription, &periodStartsAt, periodEndsAt)
			}
			if graceErr != nil {
				return nil, nil, graceErr
			}
		}
	}

	if params.InitialPaymentReversal == "" && !params.StartUnknown && (params.StartedAt == nil || !params.StartedAt.Before(periodStartsAt)) {
		// The first period and, when it was charged, what was paid: the
		// customer's receipt. A subscription that began before OpenRails
		// recorded it starts nothing here.
		start, end := periodStartsAt.UTC(), periodEndsAt.UTC()
		data := billing.NotificationData{SubscriptionID: billing.SubscriptionID(subscription.ID), PeriodStartsAt: &start, PeriodEndsAt: &end}
		amount, currency := membershipCharge(params, price)
		if params.Paid != nil {
			amount, currency = params.Paid.Amount, params.Paid.Currency
		} else if params.TransactionID == "" {
			amount = 0
		}
		if amount > 0 {
			data.Amount, data.Currency = &amount, catalogwire.Currency(currency)
		}
		notification := &models.NotificationEvent{
			ID:         uuidutil.ChildV7(subscription.ID, "premium_started"),
			CustomerID: subscription.CustomerID,
			EventType:  models.NotificationPremiumStarted,
			Data:       data,
		}
		if err := notificationRepo.CreateIfAbsent(ctx, notification); err != nil {
			return nil, nil, fmt.Errorf("record membership started notification: %w", err)
		}
		notifications = append(notifications, notification)

	}

	// Create Payment record if payment info is provided
	if params.TransactionID != "" && paymentService != nil && !paymentRecorded {
		amount, currency := membershipCharge(params, price)
		if !params.AmountProvided && params.Amount == 0 {
			// The caller supplied no charged amount: record the catalog list
			// price, with a warning (expected, not confirmed).
			s.Log.WarnContext(ctx, "no charged amount supplied for membership payment; recording catalog list price", "price_id", price.ID, "transaction_id", params.TransactionID, "user_id", subscription.CustomerID.String())
		}

		// The provider's transaction time when supplied; now() only as a last
		// resort.
		purchasedAt := now
		if params.PurchasedAt != nil && !params.PurchasedAt.IsZero() {
			purchasedAt = params.PurchasedAt.UTC()
		}
		payment := &models.Payment{
			ID:             uuidutil.NewV7(),
			CustomerID:     subscription.CustomerID,
			SubscriptionID: &subscription.ID,
			Rail:           params.Rail,
			// The charge belongs to the account that took it: the subscription's.
			PspID:         pspIDOf(subscription),
			TransactionID: params.TransactionID,
			Amount:        amount,
			ListAmount:    price.Amount,
			Currency:      currency,
			Status:        payments.PaymentStatusSucceededValue,
			Metadata:      WithPaidPeriod(params.PaymentMetadata, periodStartsAt),
			AttemptKind:   func() *string { k := payments.AttemptInitial; return &k }(),
			MoneyMovement: models.MoneyMovementRail, // the signup charge settled at the rail
			PurchasedAt:   purchasedAt,
			CreatedAt:     now,
			Quantity:      CloneQuantity(subscription.Quantity),
		}
		if params.Prepared != nil {
			// The accepted period's price for every seat, which its renewal qualifies against.
			payment.ID, payment.ListAmount = params.Prepared.PaymentID, params.Prepared.RecurringAmount
			token := charge.TokenTypePSPToken
			if params.PaymentCustodian != "" {
				token = payments.DefaultTokenType(string(params.Rail), params.PaymentCustodian)
			}
			payment.TokenType = &token
		}
		if _, err := initialBill(ctx, dbb, params, subscription, payment, now); err != nil {
			s.Log.ErrorContext(ctx, "failed to create payment record for new membership", logx.Err(err), "transaction_id", params.TransactionID, "subscription_id", subscription.ID, "user_id", subscription.CustomerID.String())
			return nil, nil, fmt.Errorf("failed to create payment record for new membership: %w", err)
		} else {
			s.Log.DebugContext(ctx, "Recorded payment for membership creation", "transaction_id", params.TransactionID, "subscription_id", subscription.ID, "user_id", subscription.CustomerID.String(), "amount", moneyutil.FormatAmount(amount, currency))
		}
	}

	return subscription, notifications, nil
}

// membershipCharge is what a membership's first payment charged: the
// caller's amount and currency, else the price's.
func membershipCharge(params *CreateMembershipParams, price *models.Price) (int64, string) {
	amount := params.Amount
	if !params.AmountProvided && amount == 0 {
		amount = price.Amount
	}
	currency := params.Currency
	if currency == "" {
		currency = price.Currency
	}
	return amount, currency
}

// RecordConfirmedChargeWithoutRenewal records a provider-confirmed renewal
// charge whose lifecycle must be preserved: a later period is already applied
// or the subscription was terminally canceled meanwhile. The completed payment
// uses its accepted terms; current price, benefits, access and period stay intact.
// A terminal cancellation alone flags the charge for refund review.
func (s *SubscriptionLifecycleService) RecordConfirmedChargeWithoutRenewal(ctx context.Context, params *RenewMembershipParams) error {
	if params == nil || strings.TrimSpace(params.TransactionID) == "" {
		return errors.New("confirmed charge requires a transaction id")
	}
	if params.Prepared != nil {
		psp := params.Prepared.PSPID
		if params.PaymentPSPID != uuid.Nil {
			psp = params.PaymentPSPID
		}
		ctx = db.WithPSPID(ctx, psp)
	}
	return s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		db := db.NewWithPgxTx(s.Log, tx)
		subscription, err := lockedRenewalSubscription(ctx, db, params)
		if err != nil {
			return fmt.Errorf("subscription not found: %w", err)
		}
		priceID := subscription.PriceID
		amount, currency := params.Amount, strings.TrimSpace(params.Currency)
		if terms := params.Prepared; terms != nil {
			if err := terms.Validate(); err != nil {
				return err
			}
			if subscription.ID != terms.SubscriptionID || subscription.CustomerID != terms.CustomerID || subscription.PspID != terms.PSPID || !params.AmountProvided || amount != terms.Amount || currency != terms.Currency {
				return errors.New("confirmed charge does not match the accepted subscription")
			}
			priceID = terms.PriceID
		} else {
			price, err := catalog.NewPriceService(db).GetByID(ctx, subscription.PriceID)
			if err != nil {
				return fmt.Errorf("failed to get price: %w", err)
			}
			if amount <= 0 {
				amount = price.Amount
			}
			if currency == "" {
				currency = price.Currency
			}
		}

		var metadata map[string]any
		if params.PreviousPeriodEnd != nil && len(params.PaymentMetadata) > 0 {
			metadata = make(map[string]any, len(params.PaymentMetadata))
			for key, value := range params.PaymentMetadata {
				metadata[key] = value
			}
		}
		_, terminal := TerminalCancelReason(subscription)
		terminal = terminal || (subscription.CollectionPolicy == models.CollectionPolicyEngine && subscription.Status == models.StatusCanceled)
		if terminal {
			if metadata == nil {
				metadata = map[string]any{}
			}
			metadata["refund_review"] = "confirmed charge on a canceled subscription"
		}
		now := s.now().UTC()
		payment := &models.Payment{
			ID: uuidutil.NewV7(), CustomerID: subscription.CustomerID, SubscriptionID: &subscription.ID,
			Rail: params.Rail, PspID: new(renewalPaymentPSPID(params, subscription)), TransactionID: params.TransactionID,
			Amount: amount, ListAmount: amount, Currency: currency, Status: payments.PaymentStatusSucceededValue,
			Metadata:      metadata,
			AttemptKind:   func() *string { k := payments.AttemptRenewal; return &k }(),
			MoneyMovement: models.MoneyMovementRail, PurchasedAt: now, CreatedAt: now,
			Quantity: CloneQuantity(subscription.Quantity),
		}
		if tt := payments.DefaultTokenType(string(params.Rail), renewalPaymentCustodian(params)); tt != "" {
			payment.TokenType = &tt
		}
		recorded, err := renewalBill(ctx, db, params, subscription, payment, now)
		created := recorded.PaymentCreated
		if err != nil {
			return fmt.Errorf("failed to persist confirmed charge: %w", err)
		}
		if !created {
			existing, err := payments.NewPaymentService(db, s.Clock()).GetByPSPTransactionID(ctx, params.Rail, params.TransactionID)
			if err != nil {
				return err
			}
			if existing.SubscriptionID == nil || *existing.SubscriptionID != subscription.ID || existing.CustomerID != subscription.CustomerID || existing.InvoiceID == nil {
				return errors.New("confirmed charge replay belongs to different accepted terms")
			}
			if err := paymentHasPrice(ctx, db, existing, priceID); err != nil {
				return err
			}
			// This writer records the original financial fact without granting
			// access. A later refund may already have changed its mutable status
			// while the accepted operation still awaits policy-held cancellation.
			if existing.Status == payments.PaymentStatusRefundedValue && existing.Amount == amount && strings.EqualFold(existing.Currency, currency) {
				return nil
			}
			return validateCompletedPayment(existing, amount, currency)
		}
		if created && terminal {
			s.Log.ErrorContext(ctx, "confirmed rebill charge on a canceled subscription; payment recorded without reactivation — refund review required", "subscription_id", subscription.ID, "transaction_id", params.TransactionID, "status", subscription.Status)
		}
		return nil
	})
}

// RenewMembership renews an existing subscription and extends the membership.
// It also creates a Payment record for the renewal transaction.
// If a scheduled downgrade exists (ScheduledPriceID), it will be applied on renewal.
func (s *SubscriptionLifecycleService) RenewMembership(ctx context.Context, params *RenewMembershipParams) error {
	notifications := make([]*models.NotificationEvent, 0, 1)
	if params.Prepared != nil {
		psp := params.Prepared.PSPID
		if params.PaymentPSPID != uuid.Nil {
			psp = params.PaymentPSPID
		}
		ctx = db.WithPSPID(ctx, psp)
	}
	renewalApplied := false

	s.Log.DebugContext(ctx, "Starting membership renewal flow", "rail", params.Rail, "rail_subscription_id", params.RailSubscriptionID, "transaction_id", params.TransactionID, "amount", suppliedAmount(params.Amount, params.Currency), "allow_terminal_reactivate", params.AllowTerminalReactivation)

	err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		db := db.NewWithPgxTx(s.Log, tx)
		priceService := catalog.NewPriceService(db)
		productService := catalog.NewProductService(db)
		paymentService := payments.NewPaymentService(db, s.Clock())

		// Lock before checking terminal state or preparing a full-row update.
		subscription, err := lockedRenewalSubscription(ctx, db, params)
		if err != nil {
			s.Log.ErrorContext(ctx, "Failed to load subscription for renewal", "rail", params.Rail, "rail_subscription_id", params.RailSubscriptionID, logx.Err(err))
			return fmt.Errorf("subscription not found: %w", err)
		}

		var providerPayment *models.Payment
		if bill := params.ProviderBill; bill != nil {
			if bill.SubscriptionID == nil || *bill.SubscriptionID != subscription.ID || bill.CustomerID != subscription.CustomerID || bill.PSPID != subscription.PspID {
				return errors.New("provider bill belongs to another subscription")
			}
			_, terminal := TerminalCancelReason(subscription)
			// The member's own reactivation lifts their cancel: the renewal
			// restores it.
			terminal = terminal && !params.AllowTerminalReactivation
			recordParams := params
			advances := bill.Settled && bill.Kind == "renewal" && (subscription.CurrentPeriodEndsAt == nil || bill.PeriodEnd.After(*subscription.CurrentPeriodEndsAt))
			if advances && !terminal && !params.KeepCanceled && subscription.Status == models.StatusCanceled {
				// The renewal restores the canceled row: its charge is no
				// charge after cancellation.
				restoring := *bill
				restoring.Restores = true
				copy := *params
				copy.ProviderBill = &restoring
				recordParams = &copy
			}
			if terminal && bill.Payment != nil {
				// A charge on a canceled membership is kept for refund review.
				reviewed, payment := *bill, *bill.Payment
				payment.Metadata = make(map[string]any, len(bill.Payment.Metadata)+1)
				for key, value := range bill.Payment.Metadata {
					payment.Metadata[key] = value
				}
				payment.Metadata["refund_review"] = "confirmed charge on a canceled subscription"
				reviewed.Payment = &payment
				copy := *params
				copy.ProviderBill = &reviewed
				recordParams = &copy
			}
			recorded, err := renewalBill(ctx, db, recordParams, subscription, nil, s.now().UTC())
			if err != nil {
				return err
			}
			// Money survives late, partial and duplicate observations. Only a
			// settled renewal newer than its locked paid period may advance it.
			// A receipt committed by reconciliation before lifecycle completion
			// remains repairable when a webhook later replays that same bill.
			if !bill.Settled || bill.Kind != "renewal" || terminal || subscription.CurrentPeriodEndsAt != nil && !bill.PeriodEnd.After(*subscription.CurrentPeriodEndsAt) {
				return nil
			}
			// The bill proves the payment; the paid-through is the provider's
			// boundary when the caller states one.
			copy := *params
			copy.Amount, copy.Currency, copy.AmountProvided = bill.Total, bill.Currency, true
			if copy.CurrentPeriodStartsAt == nil {
				copy.CurrentPeriodStartsAt = &bill.PeriodStart
			}
			if copy.CurrentPeriodEndsAt == nil {
				copy.CurrentPeriodEndsAt = &bill.PeriodEnd
			}
			params = &copy
			providerPayment = recorded.Payment
		}

		if !params.KeepCanceled {
			if err := s.assertActiveTransitionAllowed(ctx, subscription, "renewal", params.AllowTerminalReactivation); err != nil {
				return err
			}
		}

		var price *models.Price
		var newProduct *models.Product
		fromProductID := subscription.ProductID
		fromQuantity := CloneQuantity(subscription.Quantity)
		applyingDowngrade := false
		preserveLifecycle := false
		acceptedPayment := providerPayment
		if terms := params.Prepared; terms != nil {
			if err := terms.Validate(); err != nil {
				return err
			}
			if subscription.ID != terms.SubscriptionID || subscription.CustomerID != terms.CustomerID || subscription.PspID != terms.PSPID {
				return errors.New("renewal scope does not match the accepted subscription")
			}
			if !params.AmountProvided || params.Amount != terms.Amount || params.Currency != terms.Currency || params.TransactionID == "" {
				return errors.New("confirmed charge does not match the accepted renewal terms")
			}
			// A webhook or an earlier completion may already have materialized this
			// exact payment. Check before applying a change or advancing the period.
			existing, err := paymentService.GetByPSPTransactionID(ctx, params.Rail, params.TransactionID)
			if err == nil {
				if existing.SubscriptionID == nil || *existing.SubscriptionID != terms.SubscriptionID || existing.CustomerID != terms.CustomerID || existing.InvoiceID == nil {
					return errors.New("renewal transaction already belongs to different accepted terms")
				}
				if err := validateCompletedPayment(existing, terms.Amount, terms.Currency); err != nil {
					return err
				}
				if err := paymentHasPrice(ctx, db, existing, terms.PriceID); err != nil {
					return err
				}
				acceptedPayment = existing
			}
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("load accepted renewal payment: %w", err)
			}
			var applied *models.ScheduledChange
			applied, preserveLifecycle, err = applyRenewalTerms(ctx, db, subscription, *terms, params.PreviousPeriodEnd)
			if err != nil {
				return err
			}
			price = &models.Price{ID: terms.PriceID, ProductID: terms.ProductID, Amount: terms.Amount, Currency: terms.Currency}
			newProduct = &models.Product{ID: terms.ProductID, DisplayName: terms.ProductName}
			applyingDowngrade = applied != nil && applied.Source == billing.ScheduledChangeChange && applied.PriceID != applied.FromPriceID
		} else if bill := params.ProviderBill; bill != nil {
			// The provider's finalized line is the paid agreement. A changed
			// local catalog or scheduled change cannot reprice that receipt.
			// Calendar schedules and invoice lines need no fixed hourly
			// interval: their verified bill already supplies both boundaries.
			var plan *observed.Line
			for i := range bill.Lines {
				// A subscription whose price is unknown renews on a line of
				// its product alone, and stays unpriced.
				if bill.Lines[i].ProductID != nil && (bill.Lines[i].PriceID != nil || subscription.PriceID == uuid.Nil && bill.Lines[i].Source == "") {
					if plan != nil {
						return errors.New("provider renewal has ambiguous subscription lines")
					}
					plan = &bill.Lines[i]
				}
			}
			if plan == nil {
				return errors.New("provider renewal has no verified subscription line")
			}
			var planPrice uuid.UUID
			if plan.PriceID != nil {
				planPrice = *plan.PriceID
			}
			price = &models.Price{ID: planPrice, ProductID: *plan.ProductID, Amount: plan.Amount, Currency: bill.Currency, BillingIntervalHours: plan.BillingIntervalHours, AccessDurationHours: plan.AccessDurationHours, ProviderAccessDefault: plan.ProviderAccessDefault}
			newProduct = &models.Product{ID: *plan.ProductID, DisplayName: plan.Description}
			subscription.PriceID, subscription.ProductID = price.ID, price.ProductID
			subscription.Quantity = CloneQuantity(plan.Quantity)
		} else {
			// A due scheduled change applies at this renewal: its first on or
			// after effective_at.
			change, err := PendingChange(ctx, db, subscription.ID)
			if err != nil {
				return fmt.Errorf("failed to check for a scheduled change: %w", err)
			}
			if change.IsDue(s.now()) {
				price, err = priceService.GetByID(ctx, change.PriceID)
				if err != nil {
					return fmt.Errorf("failed to get the scheduled price: %w", err)
				}
				if price.ProductID != subscription.ProductID {
					if newProduct, err = productService.GetByID(ctx, price.ProductID); err != nil {
						return fmt.Errorf("failed to get the scheduled product: %w", err)
					}
				}
				s.Log.DebugContext(ctx, "Applying the scheduled change on renewal", "subscription_id", subscription.ID, "scheduled_change_id", change.ID, "source", change.Source, "old_price_id", subscription.PriceID, "new_price_id", price.ID)
				if err := ApplyChange(ctx, db, change.ID, s.now()); err != nil {
					return fmt.Errorf("failed to mark the scheduled change applied: %w", err)
				}
				applyingDowngrade = change.Source == billing.ScheduledChangeChange && change.PriceID != subscription.PriceID
				subscription.PriceID, subscription.ProductID = price.ID, price.ProductID
			} else if price, err = priceService.GetByID(ctx, subscription.PriceID); err != nil {
				return fmt.Errorf("failed to get price: %w", err)
			}
		}

		if params.Prepared == nil {
			subscription.AccessDurationHoursSnapshot = price.AccessDurationHours
			subscription.ProviderAccessDefaultSnapshot = price.ProviderAccessDefault
		}
		subscription.Price = price

		amount := params.Amount
		if !params.AmountProvided && amount <= 0 {
			amount = price.Amount
		}
		currency := strings.TrimSpace(params.Currency)
		if currency == "" {
			currency = price.Currency
		}

		// ProviderBill already states the actual money movements. Its paid
		// flag can instead mean credits or out-of-band settlement; an event
		// reference in TransactionID must not manufacture a gateway capture.
		if params.ProviderBill == nil && params.TransactionID != "" && acceptedPayment == nil {
			now := s.now().UTC()
			if !params.AmountProvided && params.Amount <= 0 {
				// No charged amount supplied: record the catalog list price, with
				// a warning (expected, not confirmed).
				s.Log.WarnContext(ctx, "no charged amount supplied for renewal payment; recording catalog list price", "price_id", price.ID, "rail_subscription_id", params.RailSubscriptionID, "transaction_id", params.TransactionID)
			}
			// The provider's transaction time when supplied; now() only as a last resort.
			purchasedAt := now
			if params.PurchasedAt != nil && !params.PurchasedAt.IsZero() {
				purchasedAt = params.PurchasedAt.UTC()
			}
			payment := &models.Payment{
				ID:             uuidutil.NewV7(),
				CustomerID:     subscription.CustomerID,
				SubscriptionID: &subscription.ID,
				Rail:           params.Rail,
				PspID:          new(renewalPaymentPSPID(params, subscription)),
				TransactionID:  params.TransactionID,
				Amount:         amount,
				ListAmount:     amount,
				Currency:       currency,
				Status:         payments.PaymentStatusSucceededValue,
				Metadata:       WithPaidPeriod(params.PaymentMetadata, renewalPeriodStart(params, subscription, now)),
				AttemptKind:    func() *string { k := payments.AttemptRenewal; return &k }(),
				MoneyMovement:  models.MoneyMovementRail, // the rebill settled at the rail
				PurchasedAt:    purchasedAt,
				CreatedAt:      now,
				Quantity:       CloneQuantity(subscription.Quantity),
			}
			if tt := payments.DefaultTokenType(string(params.Rail), renewalPaymentCustodian(params)); tt != "" {
				payment.TokenType = &tt
			}
			recorded, err := renewalBill(ctx, db, params, subscription, payment, now)
			created := recorded.PaymentCreated
			if err != nil {
				return fmt.Errorf("failed to persist renewal payment marker: %w", err)
			}
			if !created {
				existingPayment, loadErr := paymentService.GetByPSPTransactionID(ctx, params.Rail, params.TransactionID)
				if loadErr != nil {
					return fmt.Errorf("failed to load duplicate renewal payment marker: %w", loadErr)
				}
				if existingPayment.SubscriptionID == nil || *existingPayment.SubscriptionID != subscription.ID {
					return fmt.Errorf("duplicate renewal payment marker belongs to a different subscription")
				}
				if existingPayment.CustomerID.String() != subscription.CustomerID.String() {
					return fmt.Errorf("duplicate renewal payment marker belongs to a different user")
				}
				if err := paymentHasPrice(ctx, db, existingPayment, price.ID); err != nil {
					return fmt.Errorf("duplicate renewal payment marker belongs to a different price")
				}
				if err := validateCompletedPayment(existingPayment, amount, currency); err != nil {
					return err
				}
				s.Log.DebugContext(ctx, "Renewal payment already recorded", "transaction_id", params.TransactionID, "subscription_id", subscription.ID, "rail", params.Rail)
				if params.Prepared == nil {
					return nil
				}
			}
		}

		var periodStartsAt, periodEndsAt time.Time
		if terms := params.Prepared; terms != nil {
			periodStartsAt, periodEndsAt = terms.PeriodStart.UTC(), terms.PeriodEnd.UTC()
		} else {
			// The provider's period wins; otherwise the price's cadence extends
			// it. Without either, the renewal fails closed rather than
			// inventing a month.
			switch {
			case params.CurrentPeriodStartsAt != nil && !params.CurrentPeriodStartsAt.IsZero():
				periodStartsAt = params.CurrentPeriodStartsAt.UTC()
			case subscription.CurrentPeriodEndsAt != nil && !subscription.CurrentPeriodEndsAt.IsZero():
				periodStartsAt = *subscription.CurrentPeriodEndsAt
			default:
				periodStartsAt = s.now()
			}
			if params.CurrentPeriodEndsAt != nil && !params.CurrentPeriodEndsAt.IsZero() && params.CurrentPeriodEndsAt.After(periodStartsAt) {
				periodEndsAt = params.CurrentPeriodEndsAt.UTC()
			} else if cycleHours := collection.BillingCycleHoursOf(price); cycleHours > 0 {
				periodEndsAt = periodStartsAt.Add(time.Duration(cycleHours) * time.Hour)
			} else {
				return fmt.Errorf("renew membership %s on price %s: %w", subscription.ID, price.ID, &collection.UnknownCycleError{CycleHours: cycleHours})
			}
		}

		// Both observed and accepted inputs share one local effect writer.
		// A payment row alone does not finish an accepted renewal.
		productName := ""
		fromProductName := ""
		if newProduct != nil {
			productName = newProduct.DisplayName
		}
		if applyingDowngrade {
			previous, err := productService.GetByID(ctx, fromProductID)
			if err != nil {
				return fmt.Errorf("load previous product for applied change: %w", err)
			}
			fromProductName = previous.DisplayName
		}
		notification, err := s.applyRenewalEffects(ctx, db, subscription, renewalEffects{
			PeriodStart: periodStartsAt, PeriodEnd: periodEndsAt,
			Downgrade: applyingDowngrade, ProductName: productName,
			FromProductID: fromProductID, FromProductName: fromProductName,
			PreserveLifecycle: preserveLifecycle, Reinstate: params.AllowTerminalReactivation, KeepCanceled: params.KeepCanceled,
			SeatsChanged: !SameQuantity(subscription.Quantity, fromQuantity),
		})
		if err != nil {
			return err
		}
		renewalApplied = true
		if notification != nil {
			notifications = append(notifications, notification)
		}

		return nil
	})

	if err != nil {
		return err
	}
	if !renewalApplied {
		return nil
	}

	return nil
}

// ResumeFailpointKind names a resume's transaction (failpoint.BeforeLock).
const ResumeFailpointKind = "subscription_resume"

// ResumeMembership restores a reversibly-canceled subscription and its
// standing entitlement projection in one transaction.
func (s *SubscriptionLifecycleService) ResumeMembership(ctx context.Context, params *ResumeMembershipParams) (*models.Subscription, error) {
	if params == nil || params.SubscriptionID == uuid.Nil {
		return nil, fmt.Errorf("resume membership: subscription id is required")
	}

	observed, err := NewSubscriptionRepo(s.DB).GetByID(ctx, params.SubscriptionID)
	if err != nil {
		return nil, fmt.Errorf("resume membership: load subscription: %w", err)
	}
	now := s.now().UTC()
	var resumed *models.Subscription
	err = s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := s.DB.NewWithPgxTx(tx)
		if err := failpoint.Hit(ctx, failpoint.Site{Point: failpoint.BeforeLock, Kind: ResumeFailpointKind, Subscription: params.SubscriptionID}); err != nil {
			return err
		}
		if observed.CollectionPolicy == models.CollectionPolicyEngine {
			if _, err := txdb.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: observed.MerchantID, ID: observed.CustomerID}); err != nil {
				return err
			}
		}
		subscription, err := NewSubscriptionRepo(txdb).GetByIDForUpdate(ctx, params.SubscriptionID)
		if err != nil {
			return fmt.Errorf("resume membership: load subscription: %w", err)
		}
		if subscription.CustomerID != observed.CustomerID || subscription.CollectionPolicy != observed.CollectionPolicy {
			return errors.New("resume membership: accepted customer or collection ownership changed")
		}
		if !Resumable(subscription, now) {
			return ErrNotResumable
		}

		if CardSubscription(subscription) {
			q := txdb.Gen(ctx)
			charged, err := PaymentMethodOf(ctx, q, subscription)
			if err != nil {
				return err
			}
			if charged == nil {
				return fmt.Errorf("resume engine: %w", ErrDefaultPaymentMethodRequired)
			}
			method, err := q.GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: subscription.MerchantID, ID: *charged})
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return fmt.Errorf("resume engine: %w", ErrCardUnusable)
				}
				return err
			}
			observedInstrument := charge.FreezeInstrument(method, subscription.PspID)
			if method.CustodianID != nil {
				handle := paymentmethods.CustodianHandle{Custodian: *method.CustodianID, Method: models.DerefStr(method.RailMethodRef)}
				if err := paymentmethods.LockCustodianHandles(ctx, q, subscription.MerchantID, handle); err != nil {
					return err
				}
				if err := paymentmethods.RequireCustodianHandleAvailable(ctx, q, subscription.MerchantID, handle); err != nil {
					if errors.Is(err, paymentmethods.ErrPaymentMethodDeleteProcessing) || errors.Is(err, paymentmethods.ErrPaymentMethodDeleteUnsafe) {
						return fmt.Errorf("resume engine: %w", ErrCardUnusable)
					}
					return err
				}
			}
			method, err = q.GetPaymentMethodForShare(ctx, gen.GetPaymentMethodForShareParams{MerchantID: subscription.MerchantID, ID: *charged})
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return fmt.Errorf("resume engine: %w", ErrCardUnusable)
				}
				return err
			}
			if method.CustomerID != subscription.CustomerID || !charge.ChargeableOn(method, subscription.PspID) || !paymentmethods.Chargeable(method) || method.Rail != string(subscription.Rail) || (method.RailCustomerRef == nil && !models.BasisTheoryCustody(method.Custodian)) || method.RailMethodRef == nil || (method.Custodian != models.CustodianHyperSwitch && method.Custodian != models.CustodianPSP && !models.BasisTheoryCustody(method.Custodian)) || observedInstrument.Matches(method) != nil {
				return fmt.Errorf("resume engine: %w", ErrCardUnusable)
			}
			if _, err := mandates.ForSubscription(ctx, q, subscription.MerchantID, subscription.CustomerID, subscription.ID, method.ID, subscription.PspID); err != nil {
				return fmt.Errorf("resume engine: %w", err)
			}
		}
		var canceledAt time.Time
		switch {
		case subscription.CanceledAt != nil:
			canceledAt = *subscription.CanceledAt
		case subscription.EndedAt != nil:
			canceledAt = *subscription.EndedAt
		default:
			return fmt.Errorf("resume membership: canceled subscription %s records no cancel", subscription.ID)
		}
		if _, err := Transition(subscription, lifecycle.Resume{At: now}, now); err != nil {
			return fmt.Errorf("resume membership %s: %w", subscription.ID, err)
		}
		subscription.CancelFeedback = nil
		if err := NewSubscriptionRepo(txdb).UpdateAt(ctx, subscription, now); err != nil {
			return fmt.Errorf("resume membership: update subscription: %w", err)
		}
		if subscription.Rail == models.RailSolana {
			if err := resumeSolanaSubscription(ctx, txdb, subscription.ID); err != nil {
				return fmt.Errorf("resume membership: %w", err)
			}
		}
		entSvc := s.newLifecycleEntitlementService(txdb)
		if subscription.CurrentPeriodEndsAt != nil {
			if err := pushRenewalGrace(ctx, txdb, entSvc, subscription, subscription.CurrentPeriodStartsAt, *subscription.CurrentPeriodEndsAt); err != nil {
				return fmt.Errorf("resume membership: %w", err)
			}
		}
		if params.Within != nil {
			if err := params.Within(ctx, tx, subscription, canceledAt); err != nil {
				return fmt.Errorf("resume membership: %w", err)
			}
		}
		resumed = subscription
		return nil
	})
	if err != nil {
		return nil, err
	}
	return resumed, nil
}

// ReactivateMembership reactivates a previously canceled subscription and restores
// its paid entitlement windows from the accepted subscription benefits.
func (s *SubscriptionLifecycleService) ReactivateMembership(ctx context.Context, params *ReactivateMembershipParams) (*models.Subscription, error) {
	if params == nil {
		return nil, fmt.Errorf("reactivation params are required")
	}

	railSubID := strings.TrimSpace(params.RailSubscriptionID)
	if railSubID == "" {
		return nil, fmt.Errorf("rail subscription id is required")
	}

	now := s.now().UTC()
	if params.CurrentPeriodEndsAt == nil || params.CurrentPeriodEndsAt.IsZero() || !params.CurrentPeriodEndsAt.After(now) {
		return nil, fmt.Errorf("reactivation requires a future paid-through period end")
	}

	s.Log.DebugContext(ctx, "Starting membership reactivation flow", "rail", params.Rail, "rail_subscription_id", railSubID, "has_period_override", params.CurrentPeriodEndsAt != nil, "allow_terminal_reactivate", params.AllowTerminalReactivation)

	var reactivated *models.Subscription

	err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := db.NewWithPgxTx(s.Log, tx)
		priceService := catalog.NewPriceService(txdb)
		productService := catalog.NewProductService(txdb)
		subService := NewSubscriptionService(txdb, priceService, productService, nil, s.Clock())
		entitlementService := entitlements.NewEntitlementService(txdb, s.Clock())
		entitlementService.SetClock(s.Clock())

		subscription, err := subService.subscriptionRepo.GetByPSPSubscriptionIDForUpdate(ctx, string(params.Rail), railSubID)
		if err != nil {
			return fmt.Errorf("failed to get subscription for reactivation: %w", err)
		}

		if err := s.assertActiveTransitionAllowed(ctx, subscription, "reactivation", params.AllowTerminalReactivation); err != nil {
			return err
		}

		// Reactivation buys no period: the paid period keeps its start, which
		// stays unknown when no source recorded it.
		var periodStartsAt *time.Time
		if start := subscription.CurrentPeriodStartsAt; start != nil && start.Before(now) {
			at := start.UTC()
			periodStartsAt = &at
		}
		periodEndsAt := params.CurrentPeriodEndsAt.UTC()

		// An explicit reactivation decision; it is not a payment fact.
		reinstate := lifecycle.Reinstate{PeriodEnd: periodEndsAt}
		if periodStartsAt != nil {
			reinstate.PeriodStart = *periodStartsAt
		}
		if _, err := Transition(subscription, reinstate, now); err != nil {
			return fmt.Errorf("reactivate membership %s: %w", subscription.ID, err)
		}
		subscription.CurrentPeriodStartsAt = periodStartsAt
		subscription.CurrentPeriodEndsAt = &periodEndsAt
		subscription.CancelFeedback = nil
		subscription.ClearRetrySchedule()

		if err := subService.Update(ctx, subscription); err != nil {
			return fmt.Errorf("failed to update reactivated subscription: %w", err)
		}

		graceSource := models.AccessSourceGrace
		subID := subscription.ID.String()
		if err := entitlementService.RevokeAccess(ctx, entitlements.RevokeAccessParams{
			UserID: subscription.CustomerID.String(), ProductID: subscription.ProductID,
			SourceType: &graceSource, SourceID: &subID, Reason: models.AccessRevokeSuperseded,
		}); err != nil {
			return fmt.Errorf("failed to clear grace access on reactivation: %w", err)
		}
		// Reactivation charges nothing: access is restored to the paid end,
		// then the renewal grace the cancel took.
		if _, err := entitlementService.PushAccess(ctx, paidPeriodAccess(subscription, now, periodEndsAt)); err != nil {
			return fmt.Errorf("failed to restore access on reactivation: %w", err)
		}
		if err := s.EnsureRenewalGrace(ctx, txdb, subscription); err != nil {
			return fmt.Errorf("restore renewal grace on reactivation: %w", err)
		}

		reactivated = subscription
		return nil
	})
	if err != nil {
		return nil, err
	}

	s.Log.DebugContext(ctx, "Membership reactivation flow completed", "subscription_id", reactivated.ID, "user_id", reactivated.CustomerID.String(), "rail", reactivated.Rail, "rail_subscription_id", reactivated.RailSubscriptionID, "current_period_ends_at", reactivated.CurrentPeriodEndsAt)

	return reactivated, nil
}

// CancelMembership cancels a subscription and revokes associated roles
func (s *SubscriptionLifecycleService) CancelMembership(ctx context.Context, params *CancelMembershipParams) error {
	var procName string
	if params.Rail != nil {
		procName = string(*params.Rail)
	}
	procSub := normalize.FromPtr(params.RailSubscriptionID)
	subID := ""
	if params.SubscriptionID != nil {
		subID = params.SubscriptionID.String()
	}
	cancelFeedback := normalize.FromPtr(params.CancelFeedback)
	s.Log.DebugContext(ctx, "Starting membership cancellation flow", "subscription_id", subID, "rail", procName, "rail_subscription_id", procSub, "cancel_type", params.CancelType, "revoke_access_immediately", params.RevokeAccess, "cancel_feedback_provided", cancelFeedback != "")

	var result *CancelMembershipTxResult
	err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		result, err = s.CancelMembershipTx(ctx, db.NewWithPgxTx(s.Log, tx), params)
		return err
	})
	if err != nil {
		return err
	}

	s.Log.DebugContext(ctx, "Membership cancellation flow completed", "subscription_id", result.SubscriptionID, "user_id", result.UserID)

	return nil
}

// CancelMembershipTx applies cancellation using the caller's transaction. The
// caller owns commit/rollback; the returned facts are already persisted and become visible only
// after a successful commit. Engine callers that already lock the subscription
// must lock its customer first.
func (s *SubscriptionLifecycleService) CancelMembershipTx(ctx context.Context, txDB *db.DB, params *CancelMembershipParams) (*CancelMembershipTxResult, error) {
	if txDB == nil {
		return nil, errors.New("transaction DB is required")
	}

	priceService := catalog.NewPriceService(txDB)
	productService := catalog.NewProductService(txDB)
	notificationRepo := NewNotificationService(txDB)
	subService := NewSubscriptionService(txDB, priceService, productService, nil, s.Clock())

	var observed *models.Subscription
	var err error
	if params.SubscriptionID != nil {
		observed, err = subService.subscriptionRepo.GetByID(ctx, *params.SubscriptionID)
	} else if params.RailSubscriptionID != nil && params.Rail != nil {
		observed, err = subService.subscriptionRepo.GetByPSPSubscriptionID(ctx, string(*params.Rail), *params.RailSubscriptionID)
	} else {
		return nil, fmt.Errorf("either subscription_id or rail details must be provided")
	}
	if err != nil {
		s.Log.WarnContext(ctx, "Failed to locate subscription for cancellation", logx.Err(err))
		return nil, fmt.Errorf("subscription not found: %w", err)
	}

	if observed.CollectionPolicy == models.CollectionPolicyEngine {
		if _, err := txDB.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: observed.MerchantID, ID: observed.CustomerID}); err != nil {
			return nil, err
		}
	}
	var subscription *models.Subscription
	if params.SubscriptionID != nil {
		subscription, err = subService.subscriptionRepo.GetByIDForUpdate(ctx, *params.SubscriptionID)
	} else {
		subscription, err = subService.subscriptionRepo.GetByPSPSubscriptionIDForUpdate(ctx, string(*params.Rail), *params.RailSubscriptionID)
	}
	if err != nil {
		return nil, fmt.Errorf("subscription not found: %w", err)
	}
	if subscription.CustomerID != observed.CustomerID || subscription.CollectionPolicy != observed.CollectionPolicy {
		return nil, errors.New("cancel membership: accepted customer or collection ownership changed")
	}

	result := &CancelMembershipTxResult{
		SubscriptionID: subscription.ID,
		UserID:         subscription.CustomerID.String(),
		Notifications:  make([]*models.NotificationEvent, 0, 1),
	}
	// A late event must preserve the existing cancellation and its terminal reason.
	if subscription.Status == models.StatusCanceled && NormalizeCancelType(subscription.CancelType) == string(models.CancelTypeChargeback) {
		return result, nil
	}

	// Merchant cancellation admits active or collecting engine obligations under
	// the same row lock as the mutation. A later terminal state stays terminal.
	if subscription.CollectionPolicy == models.CollectionPolicyEngine && params.CancelType == models.CancelTypeMerchant && subscription.Status != models.StatusActive && subscription.Status != models.StatusPastDue && subscription.Status != models.StatusAwaitingMethod && !(params.RevokeAccess && subscription.Status == models.StatusCanceled) {
		return nil, ErrSubscriptionNotActive
	}

	// A replayed engine user cancel cannot soften a later merchant or system
	// cancellation. The locked current row is the lifecycle authority.
	if subscription.CollectionPolicy == models.CollectionPolicyEngine && subscription.Status == models.StatusCanceled && params.CancelType == models.CancelTypeUser {
		return result, nil
	}

	if params.RefuseOwnedRenewal && subscription.Rail == models.RailSolana && subscription.Status != models.StatusCanceled {
		submitted, err := txDB.Gen(ctx).HasSubmittedSolanaPull(ctx, gen.HasSubmittedSolanaPullParams{MerchantID: subscription.MerchantID, SubscriptionID: subscription.ID})
		if err != nil {
			return nil, err
		}
		if submitted {
			return nil, ErrRenewalInProgress
		}
	}

	// An immediate revoke truncates the paid period to now; a period-end
	// cancel keeps paid access until the term ends and forfeits only renewal
	// grace. ApplyLocalCancellation owns the shared local-state core. now is
	// at the microsecond the row stores: compared at nanoseconds, a cancel in
	// the microsecond the period starts saved a period that ends as it starts.
	now := s.now().Truncate(time.Microsecond)
	endAt := now
	if params.RevokeAccess {
		if subscription.CurrentPeriodEndsAt == nil || subscription.CurrentPeriodEndsAt.After(now) {
			subscription.CurrentPeriodEndsAt = &now
		}
		if subscription.CurrentPeriodStartsAt != nil && !subscription.CurrentPeriodStartsAt.Before(now) {
			adjustedStart := now.Add(-time.Second)
			subscription.CurrentPeriodStartsAt = &adjustedStart
		}
	} else if subscription.CurrentPeriodEndsAt != nil && subscription.CurrentPeriodEndsAt.After(now) {
		endAt = *subscription.CurrentPeriodEndsAt
	}

	immediate := params.RevokeAccess || params.CancelType == models.CancelTypeChargeback
	revokeReason := models.AccessRevokeAdmin
	revokeSources := []models.AccessSourceType{models.AccessSourceGrace}
	if immediate {
		if params.CancelType == models.CancelTypeChargeback {
			revokeReason = models.AccessRevokeChargeback
		}
		revokeSources = []models.AccessSourceType{models.AccessSourceSubscription, models.AccessSourceGrace}
	}

	previousRevision := subscription.LifecycleRev
	if err := s.ApplyLocalCancellation(ctx, txDB, subscription, LocalCancellation{
		EndedAt:       endAt,
		CancelType:    params.CancelType,
		Feedback:      params.CancelFeedback,
		RevokeReason:  revokeReason,
		RevokeAsOf:    now,
		RevokeSources: revokeSources,
		Requested:     params.Requested,
	}); err != nil {
		s.Log.ErrorContext(ctx, "Failed to apply local cancellation", logx.Err(err), "subscription_id", subscription.ID)
		return nil, err
	}
	// A late renewal charge after a revoke or a refund is refunded, not kept.
	if (params.RevokeAccess || params.EndedReason == PremiumEndReasonRefund) && subscription.CollectionPolicy == models.CollectionPolicyEngine {
		collection, err := txDB.Gen(ctx).GetUnresolvedSubscriptionCollection(ctx, gen.GetUnresolvedSubscriptionCollectionParams{MerchantID: subscription.MerchantID, SubscriptionID: subscription.ID})
		if err != nil && !db.IsNotFound(err) {
			return nil, err
		}
		if err == nil {
			at, err := json.Marshal(now.UTC().Format(time.RFC3339Nano))
			if err != nil {
				return nil, err
			}
			if _, err := txDB.Gen(ctx).RecordProviderIntentProgressIfAbsent(ctx, gen.RecordProviderIntentProgressIfAbsentParams{MerchantID: subscription.MerchantID, ID: collection.ID, Key: "cancel_revoked_access_at", Value: at}); err != nil {
				return nil, err
			}
		}
	}
	if subscription.LifecycleRev == previousRevision {
		return result, nil // the locked lifecycle already reflects this cancellation
	}
	s.Log.DebugContext(ctx, "Updated subscription record during cancellation", "subscription_id", subscription.ID, "user_id", subscription.CustomerID.String(), "status", subscription.Status, "ended_at", subscription.EndedAt, "period_end", subscription.CurrentPeriodEndsAt)

	reason := params.EndedReason
	if reason == "" {
		switch params.CancelType {
		case models.CancelTypeUser:
			reason = PremiumEndReasonUserCancel
		case models.CancelTypeExpired:
			reason = PremiumEndReasonExpired
		case models.CancelTypeChargeback:
			reason = PremiumEndReasonChargeback
		case models.CancelTypeMerchant:
			reason = PremiumEndReasonRail
		default:
			reason = PremiumEndReasonUnknown
		}
	}
	// The committed revision identifies this cancellation, including retries
	// after rollback and a later revoke of a period-end cancellation.
	notification := &models.NotificationEvent{
		ID:         uuidutil.ChildV7(subscription.ID, fmt.Sprintf("canceled:%d", subscription.LifecycleRev)),
		CustomerID: subscription.CustomerID,
		EventType:  models.NotificationPremiumEnded,
		Data:       billing.NotificationData{Reason: string(reason), SubscriptionID: billing.SubscriptionID(subscription.ID), ProductID: billing.ProductID(subscription.ProductID)},
		CreatedAt:  now,
	}
	if err := notificationRepo.CreateIfAbsent(ctx, notification); err != nil {
		return nil, fmt.Errorf("record membership ended notification: %w", err)
	}
	result.Notifications = append(result.Notifications, notification)

	return result, nil
}

// CancelMembershipTxResult contains commit-safe cancellation side effects.
type CancelMembershipTxResult struct {
	SubscriptionID uuid.UUID
	UserID         string
	Notifications  []*models.NotificationEvent
}

// LocalCancellation describes a side-effect-free terminal cancellation of a
// subscription: the local-state transition every cancel path shares.
type LocalCancellation struct {
	EndedAt       time.Time                 // subscriptions.ended_at
	CancelType    models.CancelType         // subscriptions.cancel_type
	Feedback      *string                   // subscriptions.cancel_feedback
	RevokeReason  models.AccessRevokeReason // entitlement revoke_reason (used only when RevokeSources non-empty)
	RevokeAsOf    time.Time                 // instant entitlements are revoked as-of (converge-not-replay)
	RevokeSources []models.AccessSourceType // entitlement sources to revoke; empty = revoke nothing
	Requested     bool                      // the customer or merchant asked: never held by provider recovery
}

// ApplyLocalCancellation is the one definition of a cancel's local state: the
// terminal status and cancel fields, a cleared retry schedule, the Solana
// cranker cascade, and revocation of RevokeSources as of RevokeAsOf. It sends
// no notifications, writes no event log and queues no provider intents; those
// belong to the caller. Every write runs on dbb, so the caller owns atomicity.
// The caller loads sub (and may first truncate its period for an immediate
// revoke).
func (s *SubscriptionLifecycleService) ApplyLocalCancellation(ctx context.Context, dbb *db.DB, sub *models.Subscription, c LocalCancellation) error {
	if dbb == nil || sub == nil {
		return fmt.Errorf("apply local cancellation: db handle and subscription are required")
	}
	now := s.now()
	if !c.Requested {
		check := *sub
		check.CancelType = &c.CancelType
		if err := s.CheckEnding(ctx, dbb, &check, now); err != nil {
			return err
		}
	}
	endedAt := c.EndedAt
	// canceled_at never exceeds ended_at (a CHECK constraint), and an immediate
	// revoke pins ended_at to the caller's slightly earlier now.
	canceledAt := now
	if endedAt.Before(canceledAt) {
		canceledAt = endedAt
	}
	wasCanceled := sub.Status == models.StatusCanceled
	if wasCanceled && sub.EndedAt != nil && sub.EndedAt.Before(endedAt) {
		endedAt = *sub.EndedAt
	}
	applied, err := Transition(sub, lifecycle.Cancel{Kind: cancelKindOf(c.CancelType), Immediate: !endedAt.After(now), At: now}, now)
	if err != nil {
		return fmt.Errorf("apply local cancellation %s: %w", sub.ID, err)
	}
	if wasCanceled && len(applied) == 0 {
		return nil // the first decided cancellation stands
	}
	cancelType := c.CancelType
	sub.EndedAt = &endedAt
	sub.CancelType = &cancelType
	sub.CancelFeedback = c.Feedback
	if !wasCanceled {
		sub.CanceledAt = &canceledAt
	}
	sub.ClearRetrySchedule()

	if err := NewSubscriptionRepo(dbb).UpdateAt(ctx, sub, now); err != nil {
		return fmt.Errorf("apply local cancellation: update subscription %s: %w", sub.ID, err)
	}

	// Stop the Solana cranker in the same transaction. A missing mirror is a
	// no-op; any other error rolls the cancellation back so a retry cannot
	// leave the cranker active.
	if sub.Rail == models.RailSolana {
		if err := cancelSolanaSubscriptionCascade(ctx, dbb, sub.ID); err != nil {
			return fmt.Errorf("apply local cancellation: cancel Solana subscription %s: %w", sub.ID, err)
		}
	}

	entSvc := s.newLifecycleEntitlementService(dbb)
	if len(c.RevokeSources) > 0 {
		if err := entSvc.RevokeSourcesForSubscriptionAsOf(ctx, sub.CustomerID.String(), sub.ID, c.RevokeAsOf, c.RevokeReason, c.RevokeSources...); err != nil {
			return fmt.Errorf("apply local cancellation: revoke subscription %s entitlements: %w", sub.ID, err)
		}
	}

	return nil
}

// withLockedSubscription refreshes a caller snapshot under the same row lock
// used by interactive lifecycle operations. Reconciliation/dunning snapshots can
// become stale while provider evidence is fetched, so their guards must inspect
// the locked current row too.
func withLockedSubscription(ctx context.Context, database *db.DB, snapshot *models.Subscription, apply func(context.Context, *db.DB, *models.Subscription) error) error {
	if database == nil || snapshot == nil {
		return errors.New("subscription mutation requires a database and subscription")
	}
	var current *models.Subscription
	err := database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := database.NewWithPgxTx(tx)
		var err error
		current, err = NewSubscriptionRepo(txdb).GetByIDForUpdate(ctx, snapshot.ID)
		if err != nil {
			return err
		}
		return apply(ctx, txdb, current)
	})
	if err == nil {
		*snapshot = *current
	}
	return err
}

// ApplyLocalPastDue is the side-effect-free local transition of an active sub
// into dunning (past_due), grace dated to the missed period end. An exhausted
// grace is later parked as `unknown`, never terminated: FailMembership owns
// terminal cancellation. Grace is set only when none exists. No-op unless
// active; runs under a row lock on dbb.
func (s *SubscriptionLifecycleService) ApplyLocalPastDue(ctx context.Context, dbb *db.DB, sub *models.Subscription, graceEndsAt time.Time) error {
	belief := sub.CurrentPeriodEndsAt
	return withLockedSubscription(ctx, dbb, sub, func(ctx context.Context, dbb *db.DB, sub *models.Subscription) error {
		if sub.Status != models.StatusActive || !samePeriodEnd(belief, sub.CurrentPeriodEndsAt) {
			return nil // idempotent: only an active sub on the decided period enters dunning here
		}
		paidThrough := time.Time{}
		if sub.CurrentPeriodEndsAt != nil {
			paidThrough = sub.CurrentPeriodEndsAt.UTC()
		}
		if _, err := Transition(sub, lifecycle.RenewalDeclined{PeriodStart: paidThrough, Bucket: lifecycle.Retry, At: s.now()}, s.now()); err != nil {
			return fmt.Errorf("apply local past_due %s: %w", sub.ID, err)
		}
		if sub.GraceEndsAt == nil {
			ge := graceEndsAt
			sub.GraceEndsAt = &ge
		}
		if err := NewSubscriptionRepo(dbb).UpdateAt(ctx, sub, s.now()); err != nil {
			return fmt.Errorf("apply local past_due: update subscription %s: %w", sub.ID, err)
		}
		return nil
	})
}

// ResumeStalledDunning restores the retry of an OpenRails-dunned NMI schedule
// (nmi_schedule) that is past_due with no attempt scheduled: the
// schedule's next step after its last recorded decline, clamped to grace.
// Without a recorded decline, past grace, or with the schedule spent, it does
// nothing. Reports whether a retry was scheduled.
func (s *SubscriptionLifecycleService) ResumeStalledDunning(ctx context.Context, dbb *db.DB, subscriptionID uuid.UUID) (bool, error) {
	resumed := false
	err := withLockedSubscription(ctx, dbb, &models.Subscription{ID: subscriptionID}, func(ctx context.Context, dbb *db.DB, sub *models.Subscription) error {
		now := s.now()
		if sub.CollectionPolicy != models.CollectionPolicyNMISchedule || sub.Status != models.StatusPastDue || sub.NextRetryAt != nil ||
			sub.RetryAttempts == nil || *sub.RetryAttempts < 1 || sub.LastRetryAt == nil {
			return nil
		}
		if sub.GraceEndsAt != nil && !sub.GraceEndsAt.After(now) {
			return nil
		}
		price, err := catalog.NewPriceService(dbb).GetByID(ctx, sub.PriceID)
		if err != nil {
			return fmt.Errorf("resume dunning %s: load price: %w", sub.ID, err)
		}
		policy, err := CasePolicy(ctx, dbb, sub)
		if err != nil {
			return err
		}
		next, ok, err := policy.NextAttemptAt(collection.BillingCycleHoursOf(price), *sub.RetryAttempts, *sub.LastRetryAt)
		if err != nil && !errors.Is(err, collection.ErrUnknownCycle) {
			return err
		}
		if !ok {
			return nil // spent, or an unknown cycle the due pass reports
		}
		if sub.GraceEndsAt != nil && next.After(*sub.GraceEndsAt) {
			next = *sub.GraceEndsAt
		}
		sub.NextRetryAt = &next
		if err := NewSubscriptionRepo(dbb).UpdateAt(ctx, sub, now); err != nil {
			return fmt.Errorf("resume dunning %s: %w", sub.ID, err)
		}
		resumed = true
		return nil
	})
	return resumed, err
}

// ApplyLocalUnknown parks a subscription as `unknown` for provider pull to
// resolve. Entry is from `active` (period elapsed, no ownership evidence) or
// `past_due` (dunning stalled past grace). Access stays intact: no revoke on
// a guess. Clears grace/retry scheduling but keeps retry_attempts and
// last_retry_at as evidence. from narrows the entry statuses, checked under
// the row lock.
func (s *SubscriptionLifecycleService) ApplyLocalUnknown(ctx context.Context, dbb *db.DB, sub *models.Subscription, from ...models.SubscriptionStatus) error {
	if len(from) == 0 {
		from = []models.SubscriptionStatus{models.StatusActive, models.StatusPastDue}
	}
	belief := sub.CurrentPeriodEndsAt
	return withLockedSubscription(ctx, dbb, sub, func(ctx context.Context, dbb *db.DB, sub *models.Subscription) error {
		if !slices.Contains(from, sub.Status) || (sub.Status != models.StatusActive && sub.Status != models.StatusPastDue) {
			return nil // idempotent: only active/past_due rows (narrowed by from) enter verification limbo
		}
		if !samePeriodEnd(belief, sub.CurrentPeriodEndsAt) {
			return nil // the caller decided on a period that has since moved (a renewal landed)
		}
		var event lifecycle.Event = lifecycle.RenewalOverdue{}
		if sub.Status == models.StatusPastDue {
			event = lifecycle.DunningStale{}
		}
		applied, err := Transition(sub, event, s.now())
		if err != nil {
			return fmt.Errorf("apply local unverified %s: %w", sub.ID, err)
		}
		if len(applied) == 0 {
			return nil
		}
		if err := NewSubscriptionRepo(dbb).UpdateAt(ctx, sub, s.now()); err != nil {
			return fmt.Errorf("apply local unknown: update subscription %s: %w", sub.ID, err)
		}
		return nil
	})
}

// CollectSkippedRenewal hands OpenRails a period NMI's schedule skipped: the
// row enters dunning with its first attempt due now, so the due pass charges
// the rebill and a decline follows the merchant's schedule. The caller has
// proven the skip from NMI's records. Reports whether the row was handed over.
func (s *SubscriptionLifecycleService) CollectSkippedRenewal(ctx context.Context, dbb *db.DB, sub *models.Subscription) (bool, error) {
	belief := sub.CurrentPeriodEndsAt
	if belief == nil {
		return false, nil
	}
	collected := false
	err := withLockedSubscription(ctx, dbb, sub, func(ctx context.Context, dbb *db.DB, sub *models.Subscription) error {
		if !samePeriodEnd(belief, sub.CurrentPeriodEndsAt) {
			return nil
		}
		now := s.now()
		effects, err := Transition(sub, lifecycle.RenewalSkipped{PeriodStart: belief.UTC()}, now)
		if err != nil || len(effects) == 0 {
			return err
		}
		if err := openCase(ctx, dbb, sub); err != nil {
			return err
		}
		sub.ClearRetrySchedule()
		sub.NextRetryAt = &now
		if _, err := s.ApplyEffects(ctx, dbb, sub, effects, now, EffectOptions{}); err != nil {
			return err
		}
		collected = true
		return NewSubscriptionRepo(dbb).UpdateAt(ctx, sub, now)
	})
	return collected, err
}

// ResumeCollection opens a resumed dunning case on sub's renewal missed while
// OpenRails was not collecting, which the caller's provider read, newer than
// the pause, found unpaid on a live NMI schedule. The periods before due are
// passed over unbilled: the case collects the renewal due at due, under the
// merchant's current policy, with its first attempt due now. Its window runs
// from that attempt (CaseStart), so earlier declines spend none of it. A
// subscription no source dated (an import's first read) has no paid period
// to pass over. Reports whether the case opened.
func (s *SubscriptionLifecycleService) ResumeCollection(ctx context.Context, dbb *db.DB, sub *models.Subscription, due time.Time) (bool, error) {
	belief := sub.CurrentPeriodEndsAt
	resumed := false
	err := withLockedSubscription(ctx, dbb, sub, func(ctx context.Context, dbb *db.DB, sub *models.Subscription) error {
		if (belief == nil) != (sub.CurrentPeriodEndsAt == nil) || !samePeriodEnd(belief, sub.CurrentPeriodEndsAt) || sub.CollectionPolicy != models.CollectionPolicyNMISchedule {
			return nil
		}
		var paid time.Time
		if belief != nil {
			paid = belief.UTC()
		}
		now := s.now()
		effects, err := Transition(sub, lifecycle.CollectionResumed{PeriodStart: paid, Due: due.UTC()}, now)
		if err != nil || len(effects) == 0 {
			return err
		}
		sub.DunningPolicy = nil // a new case runs under the policy of the moment
		if err := openCase(ctx, dbb, sub); err != nil {
			return err
		}
		sub.ClearRetrySchedule()
		sub.NextRetryAt, sub.ResumedAt = &now, &now
		if _, err := s.ApplyEffects(ctx, dbb, sub, effects, now, EffectOptions{}); err != nil {
			return err
		}
		if _, err := dbb.Gen(ctx).VoidPassedOverRenewals(ctx, gen.VoidPassedOverRenewalsParams{Now: now, MerchantID: sub.MerchantID, SubscriptionID: sub.ID, Due: due.UTC()}); err != nil {
			return fmt.Errorf("resume collection %s: void passed-over renewals: %w", sub.ID, err)
		}
		resumed = true
		return NewSubscriptionRepo(dbb).UpdateAt(ctx, sub, now)
	})
	return resumed, err
}

// DeferResumedAttempt moves a resumed case's due attempt to until, the next
// budget day, when the merchant's daily budget of resumed attempts is spent.
// The case's window runs from that attempt (CaseStart, CaseEnd), so it is
// delayed, never shortened.
func (s *SubscriptionLifecycleService) DeferResumedAttempt(ctx context.Context, dbb *db.DB, sub *models.Subscription, until time.Time) error {
	return withLockedSubscription(ctx, dbb, sub, func(ctx context.Context, dbb *db.DB, sub *models.Subscription) error {
		if sub.ResumedAt == nil || sub.Status != models.StatusPastDue || sub.NextRetryAt == nil || !sub.NextRetryAt.Before(until) {
			return nil
		}
		at := until.UTC()
		sub.NextRetryAt = &at
		return NewSubscriptionRepo(dbb).UpdateAt(ctx, sub, s.now())
	})
}

// samePeriodEnd reports whether the locked row is still on the period a caller
// decided on. A caller with no period belief (nil) accepts any.
func samePeriodEnd(belief, current *time.Time) bool {
	if belief == nil {
		return true
	}
	return current != nil && current.Equal(*belief)
}

// cancelSolanaSubscriptionCascade cancels the linked solana_subscriptions row
// so the cranker, the only puller, stops billing. d must be the transaction's
// handle. Idempotent; a missing row (never enrolled) is a no-op.
func cancelSolanaSubscriptionCascade(ctx context.Context, d *db.DB, subscriptionID uuid.UUID) error {
	solanaRepo := solanasubs.NewSolanaSubscriptionRepo(d)
	row, err := solanaRepo.GetBySubscriptionID(ctx, subscriptionID)
	if err != nil {
		if db.IsNotFound(err) {
			d.Log.InfoContext(ctx, "no solana_subscriptions row linked to canceled subscription; nothing to cascade", "subscription_id", subscriptionID)
			return nil
		}
		return fmt.Errorf("lookup solana_subscriptions row: %w", err)
	}
	if row.Status == models.SolanaSubscriptionCanceled {
		return nil
	}
	if err := solanaRepo.SetStatus(ctx, row.ID, models.SolanaSubscriptionCanceled); err != nil {
		return fmt.Errorf("set solana_subscriptions status canceled: %w", err)
	}
	d.Log.InfoContext(ctx, "cascaded cancellation to solana_subscriptions row; cranker stopped", "subscription_id", subscriptionID, "solana_subscription_id", row.ID)
	return nil
}

// resumeSolanaSubscription re-arms the mirror a cancel stopped, so the
// cranker pulls the next period. A missing or expired mirror cannot resume.
func resumeSolanaSubscription(ctx context.Context, d *db.DB, subscriptionID uuid.UUID) error {
	solanaRepo := solanasubs.NewSolanaSubscriptionRepo(d)
	row, err := solanaRepo.GetBySubscriptionID(ctx, subscriptionID)
	if err != nil {
		return fmt.Errorf("lookup solana_subscriptions row: %w", err)
	}
	if row.Status != models.SolanaSubscriptionCanceled {
		return fmt.Errorf("Solana subscription mirror is not canceled (status %s)", row.Status)
	}
	if err := solanaRepo.SetStatus(ctx, row.ID, models.SolanaSubscriptionActive); err != nil {
		return fmt.Errorf("set solana_subscriptions status active: %w", err)
	}
	return nil
}

// ExpireMembership expires a subscription and revokes associated roles
func (s *SubscriptionLifecycleService) ExpireMembership(ctx context.Context, subscriptionID uuid.UUID) error {
	notifications := make([]*models.NotificationEvent, 0, 1)

	s.Log.DebugContext(ctx, "Starting membership expiration flow", "subscription_id", subscriptionID)

	err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		db := db.NewWithPgxTx(s.Log, tx)
		priceService := catalog.NewPriceService(db)
		productService := catalog.NewProductService(db)
		notificationRepo := NewNotificationService(db)
		subService := NewSubscriptionService(db, priceService, productService, nil, s.Clock())
		entSvc := s.newLifecycleEntitlementService(db)

		subscription, err := subService.subscriptionRepo.GetByIDForUpdate(ctx, subscriptionID)
		if err != nil {
			s.Log.WarnContext(ctx, "Failed to locate subscription for expiration", logx.Err(err))
			return fmt.Errorf("subscription not found: %w", err)
		}

		// A late event must preserve the existing cancellation and its terminal reason.
		if subscription.Status == models.StatusCanceled {
			return nil
		}

		// The provider ended it (expired = canceled, never rebilled again).
		now := s.now()
		if _, err := Transition(subscription, lifecycle.ProviderCanceled{At: now}, now); err != nil {
			return fmt.Errorf("expire membership %s: %w", subscription.ID, err)
		}
		// Access is revoked now below, so the row ends now too.
		subscription.EndedAt = &now
		subscription.CanceledAt = &now

		if err := subService.Update(ctx, subscription); err != nil {
			s.Log.ErrorContext(ctx, "Failed to update subscription during expiration", logx.Err(err), "subscription_id", subscription.ID)
			return fmt.Errorf("failed to update subscription: %w", err)
		}
		s.Log.DebugContext(ctx, "Marked subscription as expired", "subscription_id", subscription.ID, "user_id", subscription.CustomerID.String())

		// Provider expiration stops billing and renewal grace, preserving paid access.
		if entSvc != nil {
			graceProducts, err := entSvc.ListLiveProductsBySource(ctx, models.AccessSourceGrace, subscription.ID.String())
			if err != nil {
				return fmt.Errorf("list grace access for expired subscription %s: %w", subscription.ID, err)
			}
			st := models.AccessSourceGrace
			sid := subscription.ID.String()
			for _, product := range graceProducts {
				if err := entSvc.RevokeAccess(ctx, entitlements.RevokeAccessParams{
					UserID:     subscription.CustomerID.String(),
					ProductID:  product,
					SourceType: &st,
					SourceID:   &sid,
					Reason:     models.AccessRevokeDunning,
				}); err != nil {
					return fmt.Errorf("revoke grace access to %s for expired subscription %s: %w", product, subscription.ID, err)
				}
			}
		}

		notification := &models.NotificationEvent{
			ID:         uuidutil.ChildV7(subscription.ID, fmt.Sprintf("expired:%d", subscription.LifecycleRev)),
			CustomerID: subscription.CustomerID,
			EventType:  models.NotificationPremiumEnded,
			Data:       billing.NotificationData{Reason: string(PremiumEndReasonExpired), SubscriptionID: billing.SubscriptionID(subscription.ID), ProductID: billing.ProductID(subscription.ProductID)},
			CreatedAt:  now,
		}
		if err := notificationRepo.CreateIfAbsent(ctx, notification); err != nil {
			return fmt.Errorf("record membership expired notification: %w", err)
		}
		notifications = append(notifications, notification)

		return nil
	})

	if err != nil {
		return err
	}

	s.Log.DebugContext(ctx, "Membership expiration flow completed", "subscription_id", subscriptionID)

	return nil
}

// FindingTerminalHeld is a terminal decline whose cancellation was refused.
const FindingTerminalHeld = "life.terminal_outcome.held"

// FailMembership records a failed charge on a subscription.
func (s *SubscriptionLifecycleService) FailMembership(ctx context.Context, params *FailMembershipParams) error {
	if params == nil || params.SubscriptionID == nil || *params.SubscriptionID == uuid.Nil {
		return fmt.Errorf("subscription_id is required")
	}
	if params.FailureID == uuid.Nil {
		return fmt.Errorf("failure_id is required")
	}

	notifications := make([]*models.NotificationEvent, 0, 1)

	// Variables to capture from transaction for the deferred-delete log
	var subscriptionID uuid.UUID
	var userID string
	// Set inside the tx when a terminal cancellation must also stop the
	// remote NMI recurring subscription; the job is enqueued after commit.
	var scheduleDeferredDelete bool
	// Bucket 2: the customer must fix their card; drives the
	// payment_method_update_required notification below.
	var needsPaymentMethodUpdate bool
	var unknownCycle uuid.UUID

	s.Log.DebugContext(ctx, "Starting membership failure flow", "rail", params.Rail, "rail_subscription_id", params.SubscriptionID, "failure_reason", normalize.FromPtr(params.FailureReason), "failure_code", normalize.FromPtr(params.FailureCode))

	err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		db := db.NewWithPgxTx(s.Log, tx)
		priceService := catalog.NewPriceService(db)
		productService := catalog.NewProductService(db)
		notificationRepo := NewNotificationService(db)
		subService := NewSubscriptionService(db, priceService, productService, nil, s.Clock())
		entSvc := s.newLifecycleEntitlementService(db)

		subscription, err := subService.subscriptionRepo.GetByIDForUpdate(ctx, *params.SubscriptionID)
		if err != nil {
			s.Log.WarnContext(ctx, "Failed to locate subscription for failure flow", logx.Err(err))
			return fmt.Errorf("subscription not found: %w", err)
		}

		// A late event must preserve the existing cancellation and its terminal reason.
		if subscription.Status == models.StatusCanceled {
			return nil
		}
		if params.Expect != nil && !params.Expect(subscription) {
			return nil
		}

		subscriptionID = subscription.ID
		userID = subscription.CustomerID.String()
		scheduleDeferredDelete = false // reset in case the tx is retried
		needsPaymentMethodUpdate = false

		now := s.now()
		declined := now
		if !params.DeclinedAt.IsZero() && params.DeclinedAt.Before(now) {
			declined = params.DeclinedAt.UTC()
		}

		// One gate for every terminal outcome here. A terminal cancel revokes
		// entitlements and queues the irreversible cancel of the rail schedule
		// (never the stored payment method), so it needs a named certainty leg
		// and an open operator kill switch. Refused terminals park as
		// `unknown`: access intact, out of the dunning queue, for provider
		// verification.
		terminalRefusal := func(leg string) (TerminalHold, error) {
			switch {
			case params.TerminalBlocked != "":
				return TerminalHold{Reason: params.TerminalBlocked, Remedy: SwitchRemedy, Cause: heldByArming(ctx, db, subscription.MerchantID)}, nil
			case leg == "":
				return TerminalHold{Reason: "no certainty leg named (collection.Certainty*): terminal cancellation requires provider truth, a non-retryable decline, or exhausted dunning attempts",
					Remedy: "Verify it at its provider, or end it by hand."}, nil
			}
			if hold, err := StaleRecord(ctx, db.Gen(ctx), subscription, now); err != nil || hold.Reason != "" {
				return hold, err
			}
			if params.HoldTerminal != nil {
				return params.HoldTerminal(), nil
			}
			return TerminalHold{}, nil
		}
		// Schedule exhaustion is certainty only when every failure was a real,
		// recorded charge attempt; attempts skipped for missing data exhaust
		// nothing.
		scheduleExhaustionLeg := func() string {
			if params.TerminalCertainty != "" {
				return params.TerminalCertainty
			}
			if params.AttemptRecorded {
				return collection.CertaintyDunningExhausted
			}
			return ""
		}
		// The state machine decides the status; this flow owns the attempt
		// count and the next attempt time.
		periodStart := time.Time{}
		if subscription.CurrentPeriodEndsAt != nil {
			periodStart = subscription.CurrentPeriodEndsAt.UTC()
		}
		var held TerminalHold
		// advice: the earliest retry the network's advice allowed, when it set
		// the case's scheduled retry. A case it set that ends exhausted ends
		// issuer_deferred.
		advice := subscription.RetryAdvisedAt
		adviceDeferred := subscription.AdviceDeferred()
		deferred := false
		customerRetry := false
		var event lifecycle.Event
		// A decline opens the dunning case under the merchant's policy of the
		// moment; the rest of the case runs under it.
		if subscription.Status != models.StatusCanceled && subscription.Status != models.StatusPending {
			if err := openCase(ctx, db, subscription); err != nil {
				return err
			}
		}
		switch params.Decline {
		case decline.FixPaymentMethod:
			// Bucket 2: the customer's fixable card. Charging stops, access and
			// the stored card are untouched, and a replaced card resumes
			// dunning. Not terminal, so no certainty leg is needed.
			event = lifecycle.RenewalDeclined{PeriodStart: periodStart, Bucket: lifecycle.FixMethod, At: now}
			needsPaymentMethodUpdate = true
		case decline.NonRecoverable:
			// Bucket 3: the mandate is gone. Cancel at the rail, unless the kill
			// switch or a missing certainty leg holds the outcome.
			if held, err = terminalRefusal(params.TerminalCertainty); err != nil {
				return err
			} else if held.Reason != "" {
				event = lifecycle.TerminalHeld{}
			} else {
				event = lifecycle.RenewalDeclined{PeriodStart: periodStart, Bucket: lifecycle.NonRecoverable, At: now}
			}
		default:
			// Bucket 1: keep the schedule, a function of the billing cycle.
			customerRetry = params.CustomerAttempt && !params.Terminal
			cycleHours := 0
			if subscription.CollectionPolicy == models.CollectionPolicyEngine {
				accepted := params.Prepared
				if accepted == nil {
					return errors.New("engine failure requires its accepted renewal agreement")
				}
				if err := accepted.Validate(); err != nil {
					return err
				}
				if accepted.Rail != "" && accepted.Rail != subscription.Rail {
					return errors.New("engine failure rail contradicts its accepted agreement")
				}
				cycle := accepted.PeriodEnd.Sub(accepted.PeriodStart)
				if accepted.SubscriptionID != subscription.ID || accepted.CustomerID != subscription.CustomerID || accepted.PSPID != subscription.PspID || accepted.FromPriceID != subscription.PriceID || accepted.FromProductID != subscription.ProductID || cycle%time.Hour != 0 || !accepted.PeriodStart.Add(cycle).Equal(accepted.PeriodEnd) {
					return errors.New("engine failure cadence contradicts its accepted agreement")
				}
				cycleHours = int(cycle / time.Hour)
			} else {
				cycleHours = collection.BillingCycleHoursOf(subscription.Price)
			}
			if cycleHours <= 0 {
				if price, perr := priceService.GetByID(ctx, subscription.PriceID); perr == nil {
					cycleHours = collection.BillingCycleHoursOf(price)
				}
			}
			// An unknown cycle fails closed: nothing is retried or canceled on
			// a guessed cadence; the caller raises the operator finding.
			policy, err := CasePolicy(ctx, db, subscription)
			if err != nil {
				return err
			}
			maxFailures, err := policy.MaxFailures(cycleHours)
			if err != nil {
				unknownCycle = subscription.MerchantID
				return fmt.Errorf("fail membership %s: %w", subscription.ID, err)
			}
			// A processor try-again answer gets the short transient ladder first;
			// those quick retries are not dunning failures.
			if !params.Terminal && !customerRetry && decline.Classify(string(subscription.Rail), normalize.FromPtr(params.FailureCode)).Transient {
				if next, ok := policy.NextTransientAttempt(subscription.TransientRetries, declined); ok {
					subscription.TransientRetries++
					subscription.LastRetryAt = &declined
					if _, err := Transition(subscription, lifecycle.RenewalDeclined{PeriodStart: periodStart, Bucket: lifecycle.Retry, At: now}, now); err != nil {
						return fmt.Errorf("fail membership %s: %w", subscription.ID, err)
					}
					subscription.NextRetryAt = &next
					// Never before the network's standing advice; a case it
					// deferred to the next renewal stays deferred.
					if advice != nil && advice.After(next) {
						subscription.NextRetryAt = nil
						if !adviceDeferred {
							at := *advice
							subscription.NextRetryAt = &at
						}
					}
					event = nil
					break
				}
			}
			terminal := params.Terminal
			if !terminal && !customerRetry {
				subscription.LastRetryAt = &declined
				if subscription.RetryAttempts == nil {
					attempts := 1
					subscription.RetryAttempts = &attempts
				} else {
					*subscription.RetryAttempts++
				}
				// A cycle with no retries (under 4 days) ends on its first decline,
				// unless NMI's own schedule charges again next cycle: then that
				// charge is the retry, and OpenRails schedules none.
				terminal = *subscription.RetryAttempts >= maxFailures &&
					!(maxFailures == 1 && subscription.CollectionPolicy == models.CollectionPolicyNMISchedule)
			}
			leg := params.TerminalCertainty
			if !params.Terminal {
				leg = scheduleExhaustionLeg()
			}
			if terminal {
				if held, err = terminalRefusal(leg); err != nil {
					return err
				}
			}
			switch {
			case terminal && held.Reason != "":
				event = lifecycle.TerminalHeld{}
			case terminal:
				event = lifecycle.DunningExhausted{At: now}
				deferred = advice != nil && !params.Terminal
			default:
				var nextRetry time.Time
				ok := true
				if customerRetry {
					if subscription.NextRetryAt == nil || params.RetryAfter <= 0 {
						break
					}
					nextRetry = *subscription.NextRetryAt
				} else {
					event = lifecycle.RenewalDeclined{PeriodStart: periodStart, Bucket: lifecycle.Retry, At: now}
					nextRetry, ok, err = policy.NextAttemptAt(cycleHours, *subscription.RetryAttempts, declined)
					if err != nil {
						return err
					}
				}
				// The network's earliest retry, from the decline, or an earlier
				// decline's that still stands: the case's end moves with it
				// (CaseEnd). Advice that allows none before the next renewal
				// defers the case: no retry runs, and it ends then, exhausted.
				earliest := declined.Add(params.RetryAfter)
				if advice != nil && advice.After(earliest) {
					earliest = *advice
				}
				if customerRetry && !earliest.After(nextRetry) {
					break
				}
				subscription.NextRetryAt, subscription.RetryAdvisedAt = nil, nil
				if ok && earliest.After(nextRetry) {
					renewal, err := NextRenewalAt(ctx, db, subscription, periodStart, cycleHours)
					if err != nil {
						return err
					}
					nextRetry = earliest
					subscription.RetryAdvisedAt = &earliest
					if !nextRetry.Before(renewal) {
						ok = false
						subscription.GraceEndsAt = &renewal
					}
				}
				if ok {
					subscription.NextRetryAt = &nextRetry
				}
			}
		}
		if held.Reason != "" {
			s.Log.WarnContext(ctx, "Terminal cancellation REFUSED; the subscription waits with access intact and no provider delete queued", "subscription_id", subscription.ID, "failure_reason", normalize.FromPtr(params.FailureReason), "terminal_certainty", params.TerminalCertainty, "refusal", held.Reason)
		}
		if event != nil {
			if _, err := Transition(subscription, event, now); err != nil {
				return fmt.Errorf("fail membership %s: %w", subscription.ID, err)
			}
		}
		if _, held := event.(lifecycle.TerminalHeld); held && subscription.CollectionPolicy == models.CollectionPolicyEngine && subscription.Status == models.StatusPastDue {
			subscription.GraceEndsAt = &now
		}
		if subscription.Status == models.StatusAwaitingMethod && subscription.GraceEndsAt == nil {
			deadline, err := awaitMethodDeadline(ctx, db, priceService, subscription)
			if err != nil {
				return fmt.Errorf("fail membership %s: %w", subscription.ID, err)
			}
			subscription.GraceEndsAt = &deadline
		}
		if subscription.Status == models.StatusPastDue && subscription.GraceEndsAt == nil && !params.GraceEndsAt.IsZero() {
			grace := params.GraceEndsAt.UTC()
			subscription.GraceEndsAt = &grace
		}
		if subscription.Status == models.StatusCanceled {
			reason := normalize.FromPtr(params.FailureReason)
			if reason == "" {
				reason = "transaction_failure"
			}
			if deferred {
				reason = CancelIssuerDeferred
			}
			subscription.CancelFeedback = &reason
		}

		// A terminal cancel of an NMI-backed subscription must also stop the
		// rail schedule, or NMI rebills forever. The DeletionScheduledAt marker
		// and the nmi_delete intent commit in this transaction. The intent is
		// queued unconditionally; write mode, credentials and the breaker gate
		// execution. It is due after a cooling-off window, and the handler's
		// relevance check supersedes it if the row recovers.
		deferredDeleteAt := SystemDeferredDeleteAt(subscription, now)
		if subscription.Status == models.StatusCanceled &&
			rails.RemoteDeleteOnTerminalCancel(subscription.Rail) &&
			subscription.RailSubscriptionID != "" {
			if s.providerCancel != nil {
				subscription.DeletionScheduledAt = &deferredDeleteAt
				scheduleDeferredDelete = true
			} else {
				s.Log.WarnContext(ctx, "no deferred-delete scheduler wired: nmi_delete intent NOT queued; remote rail subscription left alive (wiring gap)", "subscription_id", subscription.ID, "rail", subscription.Rail, "rail_subscription_id", subscription.RailSubscriptionID)
			}
		}

		if err := subService.Update(ctx, subscription); err != nil {
			s.Log.ErrorContext(ctx, "Failed to update subscription during failure flow", logx.Err(err), "subscription_id", subscription.ID)
			return fmt.Errorf("failed to update subscription: %w", err)
		}
		// A terminal outcome the operator's switch (or a missing certainty
		// leg) refused is a standing finding: the member is neither charged
		// nor canceled until someone decides.
		if held.Cause != "" {
			if err := blocks.Raise(ctx, db.Gen(ctx), subscription.MerchantID, held.Cause, heldSubject(subscription.ID),
				map[string]any{"subscription_id": subscription.ID, "status": subscription.Status, "refusal": held.Reason, "failure_code": normalize.FromPtr(params.FailureCode)}); err != nil {
				return err
			}
		} else if held.Reason != "" && !held.Stale {
			action := fmt.Sprintf("subscription %s reached a terminal decline but ending it was refused (%s); it waits %s with no further charges. %s", subscription.ID, held.Reason, subscription.Status, held.Remedy)
			if err := s.raiseTerminalHeld(ctx, db, subscription, held, action, map[string]any{"failure_code": normalize.FromPtr(params.FailureCode)}, now); err != nil {
				return err
			}
		}
		// Engine access through dunning follows the merchant's policy: by
		// default the member keeps access until a confirmed outcome (a payment,
		// a non-recoverable decline, a spent schedule); under "suspend" access
		// ends with the paid period.
		if subscription.Status != models.StatusCanceled && entSvc != nil {
			if err := s.dunningAccess(ctx, db, entSvc, subscription, now); err != nil {
				return err
			}
		}

		// Enqueue the deferred delete in this transaction, atomically with
		// its DeletionScheduledAt marker.
		if scheduleDeferredDelete {
			if err := s.providerCancel.WithTx(tx).ScheduleNMIDelete(ctx, subscription.CustomerID.String(), subscription.ID, deferredDeleteAt); err != nil {
				return fmt.Errorf("enqueue deferred NMI delete with cancellation: %w", err)
			}
		}
		// NMI charges a schedule's card every cycle whatever it declined: one
		// the customer must replace is paused there until a new card pays.
		if subscription.Status == models.StatusAwaitingMethod && subscription.CollectionPolicy == models.CollectionPolicyNMISchedule && s.providerCancel != nil {
			if err := s.providerCancel.WithTx(tx).HoldNMISchedule(ctx, subscription, true, params.FailureID.String(), now); err != nil {
				return fmt.Errorf("pause the NMI schedule of %s: %w", subscription.ID, err)
			}
		}
		s.Log.InfoContext(ctx, "Updated subscription during failure flow", "subscription_id", subscription.ID, "user_id", subscription.CustomerID.String(), "status", subscription.Status, "retry_attempts", subscription.RetryAttempts, "next_retry_at", subscription.NextRetryAt)

		// A terminal billing failure stops renewal grace; paid access keeps
		// its own expiry.
		if subscription.Status == models.StatusCanceled && entSvc != nil {
			graceProducts, err := entSvc.ListLiveProductsBySource(ctx, models.AccessSourceGrace, subscription.ID.String())
			if err != nil {
				return fmt.Errorf("list grace access for failed subscription %s: %w", subscription.ID, err)
			}
			st := models.AccessSourceGrace
			sid := subscription.ID.String()
			for _, product := range graceProducts {
				if err := entSvc.RevokeAccess(ctx, entitlements.RevokeAccessParams{
					UserID:     subscription.CustomerID.String(),
					ProductID:  product,
					SourceType: &st,
					SourceID:   &sid,
					Reason:     models.AccessRevokeDunning,
				}); err != nil {
					return fmt.Errorf("revoke grace access to %s for failed subscription %s: %w", product, subscription.ID, err)
				}
			}
		}
		// The ending is its own fact, naming its cause: failed payments, and
		// the payment that failed. It is the customer's confirmation.
		amountDue, currency := renewalAmountDue(ctx, priceService, subscription, params)
		if subscription.Status == models.StatusCanceled {
			reason := PremiumEndReasonExpired
			if params.Decline == decline.NonRecoverable {
				reason = PremiumEndReasonNonRecoverable
			}
			notice := billing.NotificationData{AmountDue: amountDue, Currency: currency, FailureCode: normalize.FromPtr(params.FailureCode), FailureReason: normalize.FromPtr(params.FailureReason)}
			ended, err := s.queueNotice(ctx, db, subscription, lifecycle.NoticeEnded, nil, EffectOptions{EndedReason: reason, Notice: notice}, s.now())
			if err != nil {
				return err
			}
			notifications = append(notifications, ended)
		}

		// A collection failure is a payment fact even when retries stop. The
		// access ledger independently publishes the actual membership expiry.
		eventType := models.NotificationPaymentMethodFailed
		data := subscriptionFailureNotice(subscription, params, held.Reason != "")
		data.AmountDue, data.Currency = amountDue, currency
		switch {
		case needsPaymentMethodUpdate:
			eventType = models.NotificationPaymentMethodUpdateRequired
		}

		// A decline that says the card was reissued first asks a holder that
		// must be asked (a vault charged by its own number) for the new card.
		// Every other holder charged its current card, so its customer is
		// asked now.
		charged, err := PaymentMethodOf(ctx, db.Gen(ctx), subscription)
		if err != nil {
			return err
		}
		var args paymentmethods.StoredCardRefreshArgs
		refresh := needsPaymentMethodUpdate && charged != nil &&
			(decline.HolderMayHoldNewCard(billing.DeclineReason(data.FailureReason)) ||
				decline.HolderMayHoldNewCard(billing.DeclineReason(decline.ReasonFor(string(subscription.Rail), data.FailureCode))))
		if refresh {
			args, refresh = declinedCardRefresh(ctx, db, subscription.MerchantID, *charged, params.DeclinedMethodRef)
		}
		if refresh {
			opts := args.InsertOpts()
			if _, err := s.DB.InsertRiverJobTx(ctx, tx, args, &opts); err != nil {
				return fmt.Errorf("queue declined card refresh: %w", err)
			}
			// The decline is real, but the holder may have a reissued card.
			// Record the failure without declaring a customer fix required.
			eventType = models.NotificationPaymentMethodFailed
			data.RetryStatus, data.RecoveryAction = billing.NotificationRetryUnknown, billing.NotificationRecoveryUpdatePaymentMethod
			data.NextAttemptAt = nil
		}
		// One payment-issue notice a case: its first failed attempt's. A
		// retry, or a later ask for a card, sends nothing more.
		notification := &models.NotificationEvent{
			ID:         PaymentIssueNoticeID(subscription),
			CustomerID: subscription.CustomerID,
			EventType:  eventType,
			Data:       data,
			CreatedAt:  now,
		}
		if err := notificationRepo.CreateIfAbsent(ctx, notification); err != nil {
			return fmt.Errorf("create payment failed notification: %w", err)
		}
		notifications = append(notifications, notification)

		return nil
	})

	if err != nil {
		if errors.Is(err, collection.ErrUnknownCycle) && unknownCycle != uuid.Nil {
			if ferr := collection.RecordUnknownCycle(ctx, s.DB.Gen(ctx), unknownCycle, params.SubscriptionID.String(), "subscription", err); ferr != nil {
				return errors.Join(err, ferr)
			}
		}
		return err
	}

	if scheduleDeferredDelete {
		// Enqueued inside the failure-flow transaction above; this is just
		// the operator-visible confirmation.
		s.Log.InfoContext(ctx, "scheduled deferred NMI delete after terminal payment failure (committed with the cancellation)", "subscription_id", subscriptionID, "user_id", userID)
	}

	return nil
}

func validateCompletedPayment(payment *models.Payment, expectedAmount int64, expectedCurrency string) error {
	if payment == nil {
		return errors.New("payment is required")
	}
	status := strings.TrimSpace(payment.Status)
	if status != "" && !strings.EqualFold(status, "succeeded") {
		return fmt.Errorf("payment transaction has not succeeded")
	}
	if expectedAmount > 0 && payment.Amount != expectedAmount {
		return fmt.Errorf("payment transaction amount mismatch")
	}
	if expectedCurrency != "" && !strings.EqualFold(strings.TrimSpace(payment.Currency), strings.TrimSpace(expectedCurrency)) {
		return fmt.Errorf("payment transaction currency mismatch")
	}
	return nil
}

// pspIDOf is the subscription's PSP as a payment stamp: a signup, rebill or
// decline marker belongs to the account the subscription names.
func pspIDOf(subscription *models.Subscription) *uuid.UUID {
	if subscription == nil || subscription.PspID == uuid.Nil {
		return nil
	}
	id := subscription.PspID
	return &id
}

// awaitMethodDeadline is when a membership waiting for a new card is out of
// time: the dunning window from its case's start, as if the schedule had run.
func awaitMethodDeadline(ctx context.Context, d *db.DB, prices *catalog.PriceService, sub *models.Subscription) (time.Time, error) {
	if sub.CurrentPeriodEndsAt == nil {
		return time.Time{}, errors.New("awaiting a payment method without a paid-through")
	}
	var price *models.Price
	if sub.CollectionPolicy != models.CollectionPolicyEngine || sub.CurrentPeriodStartsAt == nil {
		var err error
		if price, err = prices.GetByID(ctx, sub.PriceID); err != nil {
			return time.Time{}, fmt.Errorf("load price: %w", err)
		}
	}
	cycleHours := caseCycleHours(sub, price)
	policy, err := CasePolicy(ctx, d, sub)
	if err != nil {
		return time.Time{}, err
	}
	window, err := policy.Window(cycleHours)
	if err != nil {
		return time.Time{}, err
	}
	return CaseStart(sub, sub.CurrentPeriodEndsAt.UTC()).Add(window), nil
}

// dunningAccess applies the merchant's policy through an explicit grace grant.
// It never changes the expiry of purchased access.
func (s *SubscriptionLifecycleService) dunningAccess(ctx context.Context, d *db.DB, ent *entitlements.EntitlementService, sub *models.Subscription, now time.Time) error {
	if sub.CurrentPeriodEndsAt == nil || !accessMatchesBillingPeriod(sub, sub.CurrentPeriodStartsAt, *sub.CurrentPeriodEndsAt) {
		return nil
	}
	policy, err := CasePolicy(ctx, d, sub)
	if err != nil {
		return err
	}
	if policy.SuspendAccess || sub.CurrentPeriodEndsAt == nil {
		if err := ent.RevokeSourcesForSubscriptionAsOf(ctx, sub.CustomerID.String(), sub.ID, now, models.AccessRevokeDunning, models.AccessSourceGrace); err != nil {
			return fmt.Errorf("end renewal grace for %s: %w", sub.ID, err)
		}
		return nil
	}
	start := *subscriptionAccessEnd(sub, sub.CurrentPeriodStartsAt)
	if _, err := ent.PushAccess(ctx, entitlements.PushAccessParams{UserID: sub.CustomerID.String(), ProductID: sub.ProductID, NotBefore: &start, Indefinite: true, SourceType: models.AccessSourceGrace, SourceID: sub.ID.String(), Quantity: sub.Quantity}); err != nil {
		return fmt.Errorf("keep access through dunning for %s: %w", sub.ID, err)
	}
	return nil
}

// suppliedAmount renders a caller's amount for logs; a missing currency is
// the price's.
func suppliedAmount(amount int64, currency string) string {
	if strings.TrimSpace(currency) == "" {
		return fmt.Sprintf("%d native units in the price's currency", amount)
	}
	return moneyutil.FormatAmount(amount, currency)
}
