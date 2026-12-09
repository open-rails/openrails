package subscriptions

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/lifecycle"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// CreateMembershipTx executes the membership creation logic using the provided transactional DB.
// The caller owns the transaction; notification facts commit with it.
func (s *SubscriptionLifecycleService) CreateMembershipTx(ctx context.Context, txDB *db.DB, params *CreateMembershipParams) (*models.Subscription, []*models.NotificationEvent, error) {
	if txDB == nil {
		return nil, nil, errors.New("transaction DB is required")
	}
	if params == nil || (params.InitialPaymentReversal != "" && params.Prepared == nil) {
		return nil, nil, errors.New("initial reversal requires accepted terms")
	}
	if params.Prepared != nil {
		terms := params.Prepared
		if txDB.Pool() != nil {
			return nil, nil, errors.New("accepted membership requires a transaction")
		}
		if err := terms.Validate(); err != nil {
			return nil, nil, err
		}
		if terms.Replaces != nil || terms.Adds != nil || terms.ItemChange != nil {
			return nil, nil, errors.New("in-place engine changes cannot create a new membership")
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
				if sub.Status != models.StatusEnded || len(rows) != 0 {
					return nil, nil, errors.New("reversed initial payment has active membership or grants")
				}
				return sub, nil, nil
			}
			if err := ValidateInitialMembershipHistory(mid.UUID(), *terms, rows); err != nil {
				return nil, nil, err
			}
			return sub, nil, nil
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
	entitlementService := entitlements.NewEntitlementService(dbb, s.Clock())
	subRepo := NewSubscriptionRepo(dbb, s.Clock())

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
	s.Log.DebugContext(ctx, "Loaded price for membership creation", "user_id", params.UserID, "price_id", price.ID, "product_id", price.ProductID)

	if params.RailSubscriptionID != nil && strings.TrimSpace(*params.RailSubscriptionID) != "" {
		found, err := subRepo.GetByPSPSubscriptionIDForUpdate(ctx, string(params.Rail), strings.TrimSpace(*params.RailSubscriptionID))
		if err != nil && !db.IsNotFound(err) {
			return nil, nil, fmt.Errorf("failed to check existing subscription by rail subscription ID: %w", err)
		}
		if err == nil && params.Prepared != nil && found.ID != params.Prepared.SubscriptionID {
			return nil, nil, errors.New("provider schedule belongs to another local membership")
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
			existingSubscription, err := subRepo.GetByIDForUpdate(ctx, *existingPayment.SubscriptionID)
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
			default:
				return nil, nil, fmt.Errorf("payment transaction is linked to a subscription with status %q", existingSubscription.Status)
			}
		}
	}

	// Our checkout, and every engine-owned membership, takes the customer's
	// slot of the product; a provider's own subscription lands beside what the
	// customer holds, as its provider bills it either way. A CCBill sale is
	// CCBill's however it began: one for a held product lands beside it, a
	// duplicate to cancel.
	activeSub, err := subRepo.GetActiveOrPendingByUserIDAndProductID(ctx, params.UserID, price.ProductID)
	if err != nil && !db.IsNotFound(err) {
		return nil, nil, fmt.Errorf("failed to check existing subscriptions: %w", err)
	}
	takesSlot := (params.Prepared != nil && params.Rail != models.RailCCBill) || params.Rail == models.RailSolana
	if err == nil && takesSlot {
		s.Log.WarnContext(ctx, "User already has an active or past_due subscription for this product; aborting membership creation", "user_id", params.UserID, "product_id", price.ProductID, "existing_subscription_id", activeSub.ID, "existing_price_id", activeSub.PriceID, "existing_status", activeSub.Status, "existing_rail", activeSub.Rail, "rail_subscription_id", activeSub.RailSubscriptionID)
		return nil, nil, fmt.Errorf("%w: user already has an active or past_due subscription for this product", ErrMembershipSlotTaken)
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
	case price.BillingIntervalMonths != nil && *price.BillingIntervalMonths > 0:
		var err error
		periodEndsAt, err = calendarutil.NextBoundary(periodStartsAt, periodStartsAt, *price.BillingIntervalMonths)
		if err != nil {
			return nil, nil, fmt.Errorf("create membership on price %s: %w", price.ID, err)
		}
	case price.RecurringCycleHours() != nil:
		periodEndsAt = periodStartsAt.Add(time.Duration(*price.BillingIntervalHours) * time.Hour)
	default:
		// No provider period and no declared billing interval. A cadence
		// is never invented.
		return nil, nil, fmt.Errorf("create membership on price %s: %w", price.ID, &collection.UnknownCycleError{})
	}

	customer, _ := billing.ParseCustomerID(params.UserID)
	subscription := &models.Subscription{
		ID:                            uuidutil.NewV7(),
		CustomerID:                    customer.UUID(),
		ProductID:                     price.ProductID,
		PriceID:                       price.ID,
		AccessDurationHoursSnapshot:   price.AccessDurationHours,
		ProviderAccessDefaultSnapshot: price.ProviderAccessDefault,
		Status:                        models.StatusActive,
		SyncStatus:                    models.SyncStatusVerified,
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
		subscription.CollectionPolicy, subscription.CalendarAnchorAt = terms.CollectionPolicy, terms.CalendarAnchor
		if subscription.PaymentMethodID, err = ownCardAtPurchase(ctx, dbb, subscription, terms); err != nil {
			return nil, nil, err
		}
		// A card not stored waits for one; at the period's end the due pass
		// opens the renewal invoice waiting for it, with the window's end.
		if terms.AwaitingMethod {
			subscription.Status = models.StatusPastDue
			ss := models.SubStatusAwaitingMethod
			subscription.SubStatus = &ss
		}
	}
	if params.Prepared != nil && params.Prepared.CancelAfterInitial {
		if _, err := Transition(subscription, lifecycle.Cancel{Kind: lifecycle.CancelUser, At: params.Prepared.AcceptedAt}, params.Prepared.AcceptedAt); err != nil {
			return nil, nil, err
		}
	}
	if params.InitialPaymentReversal != "" {
		at := s.now()
		kind := models.CancelTypeMerchant
		if params.InitialPaymentReversal == "dispute" {
			kind = models.CancelTypeChargeback
		}
		ss := models.EndedSubStatusForCancelType(kind)
		if params.InitialPaymentReversal == "refund" {
			ss = models.SubStatusRefund
		}
		subscription.Status = models.StatusEnded
		subscription.SubStatus = &ss
		subscription.SyncStatus = models.SyncStatusVerified
		subscription.CancelAtPeriodEnd = false
		subscription.CancelType = &kind
		subscription.CanceledAt = &at
		subscription.EndedAt = &at
		subscription.CurrentPeriodEndsAt = &at
		if subscription.CurrentPeriodStartsAt != nil && !subscription.CurrentPeriodStartsAt.Before(at) {
			start := at.Add(-time.Microsecond)
			subscription.CurrentPeriodStartsAt = &start
		}
	}
	if err := subRepo.Create(ctx, subscription); err != nil {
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
		if end := subscriptionAccessEnd(subscription, &periodStartsAt); params.Prepared == nil && end != nil && !end.After(s.now()) {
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
				graceErr = dunningAccess(ctx, dbb, entitlementService, subscription, now)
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
		data := models.NotificationData{SubscriptionID: billing.SubscriptionID(subscription.ID), PeriodStartsAt: &start, PeriodEndsAt: &end}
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
			ID:         uuidutil.ChildV7(subscription.ID, "premium_started"), // a derived-id namespace keeps its word
			CustomerID: subscription.CustomerID,
			EventType:  models.NotificationSubscriptionStarted,
			Data:       data,
		}
		if err := CreateNotificationIfAbsent(ctx, dbb, notification); err != nil {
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
			Currency:      currency,
			Metadata:      params.PaymentMetadata,
			OccurredAt:    purchasedAt,
			CreatedAt:     now,
		}
		if params.Prepared != nil {
			payment.ID = params.Prepared.PaymentID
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
