package subscriptions

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// LateChargeReview is the refund review of an accepted renewal charge that
// completes after its subscription's lifecycle moved on.
const LateChargeReview = "accepted charge completed after lifecycle changed"

// RecordConfirmedChargeWithoutRenewal records a provider-confirmed renewal
// charge whose lifecycle must be preserved: a later period is already applied
// or the subscription was terminally canceled meanwhile. The completed payment
// uses its accepted terms; current price, benefits, access and period stay intact.
// A terminal cancellation flags the charge for refund review; a caller flags
// any other case with PaymentMetadata (LateChargeReview).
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
		if len(params.PaymentMetadata) > 0 {
			metadata = make(map[string]any, len(params.PaymentMetadata))
			for key, value := range params.PaymentMetadata {
				metadata[key] = value
			}
		}
		_, terminal := TerminalCancelReason(subscription)
		terminal = terminal || (subscription.CollectionPolicy == models.CollectionPolicyEngine && (subscription.Status == models.StatusEnded || subscription.CancelAtPeriodEnd))
		if terminal {
			if metadata == nil {
				metadata = map[string]any{}
			}
			metadata["refund_review"] = "confirmed charge on a canceled subscription"
		}
		now := s.now()
		rawMeta, err := models.ToJSONB(metadata)
		if err != nil {
			return err
		}
		payRail := renewalPaymentRail(params)
		payment := &gen.BillingPayment{
			ID: uuidutil.NewV7(), CustomerID: subscription.CustomerID, SubscriptionID: &subscription.ID,
			Rail: payments.RailPtr(payRail), PspID: new(renewalPaymentPSPID(params, subscription)), TransactionID: params.TransactionID,
			Amount: amount, Currency: currency, Metadata: rawMeta, OccurredAt: now, CreatedAt: now,
		}
		if tt := payments.DefaultTokenType(string(payRail), renewalPaymentCustodian(params)); tt != "" {
			payment.TokenType = &tt
		}
		recorded, err := renewalBill(ctx, db, params, subscription, payment, now)
		created := recorded.PaymentCreated
		if err != nil {
			return fmt.Errorf("failed to persist confirmed charge: %w", err)
		}
		if !created {
			existing, err := payments.NewPaymentService(db, s.Clock()).GetByPSPTransactionID(ctx, payRail, params.TransactionID)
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
			// access.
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
		if id := params.Prepared.PriceMigrationID; id != nil {
			// The terms bill a price migration's target: the move it makes.
			ctx = subscriptionlog.WithPriceMigration(ctx, *id)
		}
	}
	renewalApplied := false

	s.Log.DebugContext(ctx, "Starting membership renewal flow", "rail", params.Rail, "rail_subscription_id", params.RailSubscriptionID, "transaction_id", params.TransactionID, "amount", suppliedAmount(params.Amount, params.Currency), "allow_terminal_reactivate", params.AllowTerminalReactivation)

	err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		db := db.NewWithPgxTx(s.Log, tx)
		productService := catalog.NewProductService(db)
		paymentService := payments.NewPaymentService(db, s.Clock())

		// Lock before checking terminal state or preparing a full-row update.
		subscription, err := lockedRenewalSubscription(ctx, db, params)
		if err != nil {
			s.Log.ErrorContext(ctx, "Failed to load subscription for renewal", "rail", params.Rail, "rail_subscription_id", params.RailSubscriptionID, logx.Err(err))
			return fmt.Errorf("subscription not found: %w", err)
		}

		var restoringInvoice *gen.BillingInvoice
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
			if advances && !terminal && !params.KeepCanceled && (subscription.Status == models.StatusEnded || subscription.CancelAtPeriodEnd) {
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
				meta := payments.MetadataOf(bill.Payment)
				if meta == nil {
					meta = map[string]any{}
				}
				meta["refund_review"] = "confirmed charge on a canceled subscription"
				rawMeta, err := models.ToJSONB(meta)
				if err != nil {
					return err
				}
				payment.Metadata = rawMeta
				reviewed.Payment = &payment
				copy := *params
				copy.ProviderBill = &reviewed
				recordParams = &copy
			}
			recorded, err := renewalBill(ctx, db, recordParams, subscription, nil, s.now())
			if err != nil {
				return err
			}
			if recordParams.ProviderBill.Restores && recorded.Invoice.Status == "paid" {
				restoringInvoice = &recorded.Invoice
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
		planQty := CloneQuantity(subscription.Quantity)
		applyingDowngrade := false
		preserveLifecycle := false
		paymentExists := false
		if terms := params.Prepared; terms != nil {
			if err := terms.Validate(); err != nil {
				return err
			}
			if subscription.ID != terms.SubscriptionID || subscription.CustomerID != terms.CustomerID || subscription.PspID != terms.PSPID {
				return errors.New("renewal scope does not match the accepted subscription")
			}
			if params.CreditedAmount < 0 || params.CreditedAmount > terms.Amount {
				return errors.New("credited amount exceeds accepted renewal terms")
			}
			expectedCharge := terms.Amount - params.CreditedAmount
			if !params.AmountProvided || params.Amount != expectedCharge || params.Currency != terms.Currency || (params.TransactionID == "" && expectedCharge > 0) {
				return errors.New("confirmed charge does not match the accepted renewal terms")
			}
			// A webhook or an earlier completion may already have materialized this
			// exact payment. Check before applying a change or advancing the period.
			if params.TransactionID != "" {
				existing, err := paymentService.GetByPSPTransactionID(ctx, params.Rail, params.TransactionID)
				if err == nil {
					if existing.SubscriptionID == nil || *existing.SubscriptionID != terms.SubscriptionID || existing.CustomerID != terms.CustomerID || existing.InvoiceID == nil {
						return errors.New("renewal transaction already belongs to different accepted terms")
					}
					if err := validateCompletedPayment(existing, expectedCharge, terms.Currency); err != nil {
						return err
					}
					if err := paymentHasPrice(ctx, db, existing, terms.PriceID); err != nil {
						return err
					}
					paymentExists = true
				}
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return fmt.Errorf("load accepted renewal payment: %w", err)
				}
			}
			preserveLifecycle, err = applyRenewalTerms(ctx, db, subscription, *terms, params.PreviousPeriodEnd)
			if err != nil {
				return err
			}
			price = &models.Price{ID: terms.PriceID, ProductID: terms.ProductID, Amount: terms.Amount, Currency: terms.Currency, BillingIntervalMonths: terms.RecurringIntervalMonths}
			newProduct = &models.Product{ID: terms.ProductID, DisplayName: terms.ProductName}
			applyingDowngrade = terms.ScheduledChangeAt != nil && terms.PriceID != terms.FromPriceID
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
			planQty = CloneQuantity(plan.Quantity)
		} else {
			return errors.New("renewal has neither accepted terms nor a provider bill")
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
		if params.ProviderBill == nil && params.TransactionID != "" && !paymentExists {
			now := s.now()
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
			rawMeta, err := models.ToJSONB(params.PaymentMetadata)
			if err != nil {
				return err
			}
			payRail := renewalPaymentRail(params)
			payment := &gen.BillingPayment{
				ID:             uuidutil.NewV7(),
				CustomerID:     subscription.CustomerID,
				SubscriptionID: &subscription.ID,
				Rail:           payments.RailPtr(payRail),
				PspID:          new(renewalPaymentPSPID(params, subscription)),
				TransactionID:  params.TransactionID,
				Amount:         amount,
				Currency:       currency,
				Metadata:       rawMeta,
				OccurredAt:     purchasedAt,
				CreatedAt:      now,
			}
			if tt := payments.DefaultTokenType(string(payRail), renewalPaymentCustodian(params)); tt != "" {
				payment.TokenType = &tt
			}
			recorded, err := renewalBill(ctx, db, params, subscription, payment, now)
			created := recorded.PaymentCreated
			if err != nil {
				return fmt.Errorf("failed to persist renewal payment marker: %w", err)
			}
			if !created {
				existingPayment, loadErr := paymentService.GetByPSPTransactionID(ctx, payRail, params.TransactionID)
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

		// Append scheduled-change / plan-term facts AFTER renewalBill so
		// ReprojectEngine projects the new period and plan terms atomically
		// from primary truth.
		var renewFactAt time.Time
		if !preserveLifecycle {
			q := db.Gen(ctx)
			now := s.now()
			by := subscriptionlog.By(ctx, "renewal_paid")
			if terms := params.Prepared; terms != nil {
				if terms.ScheduledChangeAt != nil {
					appAt, err := monotonicFactTime(ctx, q, subscription.MerchantID, subscription.ID, now, subscriptionlog.FactScheduledChangeApplied)
					if err != nil {
						return err
					}
					pid := terms.PriceID
					prodID := terms.ProductID
					if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
						MerchantID:     subscription.MerchantID,
						SubscriptionID: subscription.ID,
						FactType:       subscriptionlog.FactScheduledChangeApplied,
						EffectiveAt:    appAt,
						ObservedAt:     now.UTC(),
						DedupeKey:      "renewal_sched_apply:" + terms.SubscriptionID.String() + ":" + terms.PeriodStart.UTC().Format(time.RFC3339Nano),
						Source:         subscriptionlog.NormalizeFactSource(by.Origin, "system"),
						Actor:          by.Actor,
						Executor:       by.Executor,
						OperationID:    by.OperationID,
						PriceID:        &pid,
						ProductID:      &prodID,
						Payload: map[string]any{
							"from_price_id":                    terms.FromPriceID,
							"price_id":                         terms.PriceID,
							"product_id":                       terms.ProductID,
							"quantity":                         CloneQuantity(terms.Quantity),
							"calendar_anchor_at":               utcTimePtr(terms.CalendarAnchor),
							"access_duration_hours_snapshot":   terms.AccessDurationHours,
							"provider_access_default_snapshot": terms.ProviderAccessDefault,
							"decision":                         "applied",
						},
					}); err != nil {
						return err
					}
					renewFactAt = maxTime(renewFactAt, appAt)
				}
				termsChanged := terms.PriceID != subscription.PriceID ||
					terms.ProductID != subscription.ProductID ||
					!SameQuantity(terms.Quantity, subscription.Quantity) ||
					!sameTimePtrMicro(terms.CalendarAnchor, subscription.CalendarAnchorAt) ||
					!sameIntPtrVal(terms.AccessDurationHours, subscription.AccessDurationHoursSnapshot) ||
					terms.ProviderAccessDefault != subscription.ProviderAccessDefaultSnapshot
				needsZeroSpan := params.TransactionID == "" && !params.KeepCanceled
				if (termsChanged && terms.ScheduledChangeAt == nil) || needsZeroSpan {
					planAt, err := monotonicFactTime(ctx, q, subscription.MerchantID, subscription.ID, maxTime(now, renewFactAt), subscriptionlog.FactPlanChanged)
					if err != nil {
						return err
					}
					pid := terms.PriceID
					prodID := terms.ProductID
					payload := map[string]any{
						"price_id":                         terms.PriceID,
						"product_id":                       terms.ProductID,
						"quantity":                         CloneQuantity(terms.Quantity),
						"calendar_anchor_at":               utcTimePtr(terms.CalendarAnchor),
						"access_duration_hours_snapshot":   terms.AccessDurationHours,
						"provider_access_default_snapshot": terms.ProviderAccessDefault,
					}
					if !params.KeepCanceled {
						payload["period_start"] = terms.PeriodStart.UTC()
						payload["period_end"] = terms.PeriodEnd.UTC()
					}
					if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
						MerchantID:     subscription.MerchantID,
						SubscriptionID: subscription.ID,
						FactType:       subscriptionlog.FactPlanChanged,
						EffectiveAt:    planAt,
						ObservedAt:     now.UTC(),
						DedupeKey:      "renewal_terms:" + terms.SubscriptionID.String() + ":" + terms.PeriodStart.UTC().Format(time.RFC3339Nano),
						Source:         subscriptionlog.NormalizeFactSource(by.Origin, "system"),
						Actor:          by.Actor,
						Executor:       by.Executor,
						OperationID:    by.OperationID,
						PriceID:        &pid,
						ProductID:      &prodID,
						Payload:        payload,
					}); err != nil {
						return err
					}
					renewFactAt = maxTime(renewFactAt, planAt)
				}
			} else if params.ProviderBill != nil {
				termsChanged := price.ID != subscription.PriceID ||
					price.ProductID != subscription.ProductID ||
					!SameQuantity(planQty, subscription.Quantity) ||
					!sameIntPtrVal(price.AccessDurationHours, subscription.AccessDurationHoursSnapshot) ||
					price.ProviderAccessDefault != subscription.ProviderAccessDefaultSnapshot
				if termsChanged {
					planAt, err := monotonicFactTime(ctx, q, subscription.MerchantID, subscription.ID, now, subscriptionlog.FactPlanChanged)
					if err != nil {
						return err
					}
					var pidPtr *uuid.UUID
					if price.ID != uuid.Nil {
						pid := price.ID
						pidPtr = &pid
					}
					prodID := price.ProductID
					if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
						MerchantID:     subscription.MerchantID,
						SubscriptionID: subscription.ID,
						FactType:       subscriptionlog.FactPlanChanged,
						EffectiveAt:    planAt,
						ObservedAt:     now.UTC(),
						DedupeKey:      "renewal_terms:" + subscription.ID.String() + ":" + periodStartsAt.UTC().Format(time.RFC3339Nano),
						Source:         subscriptionlog.NormalizeFactSource(by.Origin, "system"),
						Actor:          by.Actor,
						Executor:       by.Executor,
						OperationID:    by.OperationID,
						PriceID:        pidPtr,
						ProductID:      &prodID,
						Payload: map[string]any{
							"price_id":                         price.ID,
							"product_id":                       price.ProductID,
							"quantity":                         CloneQuantity(planQty),
							"calendar_anchor_at":               utcTimePtr(subscription.CalendarAnchorAt),
							"access_duration_hours_snapshot":   price.AccessDurationHours,
							"provider_access_default_snapshot": price.ProviderAccessDefault,
						},
					}); err != nil {
						return err
					}
					renewFactAt = maxTime(renewFactAt, planAt)
				}
			}
		}

		// Both observed and accepted inputs share one local effect writer.
		// A payment row alone does not finish an accepted renewal.
		productName := newProduct.DisplayName
		fromProductName := ""
		if applyingDowngrade {
			previous, err := productService.GetByID(ctx, fromProductID)
			if err != nil {
				return fmt.Errorf("load previous product for applied change: %w", err)
			}
			fromProductName = previous.DisplayName
		}
		var resizedProductIDs []uuid.UUID
		if params.Prepared != nil {
			for _, item := range params.Prepared.Items {
				if item.IsPrimary {
					continue
				}
				if !SameQuantity(item.Quantity, item.FromQuantity) || item.ProductID != item.FromProductID {
					resizedProductIDs = append(resizedProductIDs, item.FromProductID)
					if item.ProductID != item.FromProductID {
						resizedProductIDs = append(resizedProductIDs, item.ProductID)
					}
				}
			}
		}
		notification, err := s.applyRenewalEffects(ctx, db, subscription, renewalEffects{
			PeriodStart: periodStartsAt, PeriodEnd: periodEndsAt,
			Amount: amount, Currency: catalogwire.Currency(currency),
			Downgrade: applyingDowngrade, ProductName: productName,
			FromProductID: fromProductID, FromProductName: fromProductName,
			PreserveLifecycle: preserveLifecycle, Reinstate: params.AllowTerminalReactivation, KeepCanceled: params.KeepCanceled,
			SeatsChanged:      !SameQuantity(subscription.Quantity, fromQuantity),
			ResizedProductIDs: resizedProductIDs,
			FactAt:            renewFactAt,
		})
		if err != nil {
			return err
		}
		if restoringInvoice != nil {
			if err := entitlements.RollCompsPastPaidRenewal(ctx, tx, *restoringInvoice, s.now()); err != nil {
				return fmt.Errorf("roll comps for restored renewal %s: %w", restoringInvoice.ID, err)
			}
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
