package ccbill

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/logx"

	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	ccbillint "github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// CCBillNewSubscriptionRefused is the refusal code for a NewSaleSuccess no
// collection of OpenRails' issued: a FlexForm link OpenRails did not sign.
const CCBillNewSubscriptionRefused = "ccbill_new_subscription_unsupported"

// CCBillSaleUnhonored is the refusal code for a sale of a collection
// that the invoice no longer takes, or that contradicts the attempt.
const CCBillSaleUnhonored = "ccbill_sale_unhonored"

// handleNewSaleSuccess settles the sale of the collection its
// reservationId names: the invoice completes with the subscription CCBill
// bills. A sale for a membership OpenRails holds is a replay and changes
// nothing. One for an invoice another payment completed is held for refund. A
// sale no attempt issued, or one its invoice otherwise no longer takes, is
// refused with an operator repair alert: CCBill has taken money OpenRails
// will not honour.
func (s *CCBillWebhookService) handleNewSaleSuccess(ctx context.Context) error {
	var data CCBillNewSaleSuccessEvent
	if err := json.Unmarshal(s.Data.EventBody, &data); err != nil {
		return err
	}
	railSubID := strings.TrimSpace(data.SubscriptionID)
	transactionID := strings.TrimSpace(data.TransactionID)
	if railSubID != "" {
		sub, err := s.SubscriptionRepo.GetByPSPSubscriptionID(ctx, string(models.RailCCBill), railSubID)
		if err == nil {
			s.mirrorCCBillNewSale(ctx, sub, &data)
			s.Log.InfoContext(ctx, "CCBill NewSaleSuccess for a held membership; no-op", "subscription_id", sub.ID, "rail_subscription_id", railSubID, "transaction_id", transactionID)
			return nil
		}
		if !db.IsNotFound(err) {
			return fmt.Errorf("look up CCBill subscription for NewSaleSuccess: %w", err)
		}
	}
	if attemptID, ok := ccbillReservation(data.ReservationID); ok && s.Collector != nil && railSubID != "" && transactionID != "" {
		err := s.settleInvoiceSale(ctx, attemptID, &data)
		var refused *payments.CCBillSaleUnhonored
		switch {
		case err == nil:
			s.mirrorCCBillNewSale(ctx, nil, &data)
			return nil
		case errors.As(err, &refused):
			if alertErr := incidents.RecordLedgerRepair(ctx, s.DB, s.now(), incidents.LedgerRepair{
				Provider: string(models.RailCCBill), Operation: CCBillSaleUnhonored, TransactionID: transactionID,
				IdempotencyKey: CCBillSaleUnhonored + ":" + transactionID, Err: refused,
				Metadata: map[string]any{"rail_subscription_id": railSubID, "operation_id": billing.ProviderOperationID(attemptID).String(), "reason": refused.Reason},
			}); alertErr != nil {
				return fmt.Errorf("record unhonored CCBill sale repair alert: %w", alertErr)
			}
			s.Log.ErrorContext(ctx, "Unhonored CCBill sale: refund and cancel it at CCBill", "rail_subscription_id", railSubID, "transaction_id", transactionID, "reason", refused.Reason)
			return webhooks.MarkWebhookErrorNonRetryable(&webhooks.WebhookRefusal{Code: CCBillSaleUnhonored, Err: refused})
		case !db.IsNotFound(err):
			return err
		}
	}

	refusal := fmt.Errorf("CCBill NewSaleSuccess for unknown subscription %q refused: no collection issued its FlexForm", railSubID)
	key := transactionID
	if key == "" {
		key = railSubID
	}
	if key != "" {
		if err := incidents.RecordLedgerRepair(ctx, s.DB, s.now(), incidents.LedgerRepair{
			Provider:       string(models.RailCCBill),
			Operation:      "ccbill_new_sale_refused",
			TransactionID:  transactionID,
			IdempotencyKey: "ccbill_new_sale_refused:" + key,
			Err:            refusal,
			Metadata: map[string]any{
				"rail_subscription_id": railSubID,
				"username":             strings.TrimSpace(data.Username),
				"event_type":           string(s.Data.EventType),
			},
		}); err != nil {
			return fmt.Errorf("record refused CCBill new sale repair alert: %w", err)
		}
	}
	s.Log.ErrorContext(ctx, "Refused CCBill NewSaleSuccess: OpenRails does not enroll new CCBill subscriptions", "rail_subscription_id", railSubID, "transaction_id", transactionID)
	return webhooks.MarkWebhookErrorNonRetryable(&webhooks.WebhookRefusal{Code: CCBillNewSubscriptionRefused, Err: refusal})
}

// ccbillReservation is the collection a FlexForm's reservationId names.
func ccbillReservation(raw string) (uuid.UUID, bool) {
	return webhooks.ProviderOperationID(raw)
}

// settleInvoiceSale hands the sale, as CCBill billed it, to its collection.
func (s *CCBillWebhookService) settleInvoiceSale(ctx context.Context, attemptID uuid.UUID, data *CCBillNewSaleSuccessEvent) error {
	currency, err := requireCCBillCurrency(data.BilledCurrencyCode, "billedCurrencyCode")
	if err != nil {
		return &payments.CCBillSaleUnhonored{Reason: "terms_mismatch", Detail: err.Error()}
	}
	initial, err := parseCCBillAmountCents(currency, data.BilledInitialPrice, "billedInitialPrice", "billedInitialPrice", false)
	if err != nil {
		return &payments.CCBillSaleUnhonored{Reason: "terms_mismatch", Detail: err.Error()}
	}
	sale := payments.CCBillSale{
		SubscriptionID: strings.TrimSpace(data.SubscriptionID), ClientSubacc: strings.TrimSpace(data.ClientSubacc),
		TransactionID: strings.TrimSpace(data.TransactionID), Username: strings.TrimSpace(data.Username),
		FlexID: strings.TrimSpace(data.FlexID), RecurringBillingOptionID: strings.TrimSpace(data.SubscriptionTypeID),
		Currency: currency, InitialMinor: int64(initial), SoldAt: ccbillEventPurchasedAt(data.Timestamp),
		Card: models.ParseCard(data.CardType, data.Last4, ""),
	}
	if strings.TrimSpace(data.BilledRecurringPrice) != "" {
		recurring, err := parseCCBillAmountCents(currency, data.BilledRecurringPrice, "billedRecurringPrice", "billedRecurringPrice", false)
		if err != nil {
			return &payments.CCBillSaleUnhonored{Reason: "terms_mismatch", Detail: err.Error()}
		}
		minor := int64(recurring)
		sale.RecurringMinor = &minor
	}
	if sale.NextRenewalAt, err = parseCCBillDateUsingTimestamp(data.NextRenewalDate); err != nil {
		return &payments.CCBillSaleUnhonored{Reason: "terms_mismatch", Detail: err.Error()}
	}
	return s.Collector.SettleInvoiceCCBill(ctx, attemptID, sale)
}

func (s *CCBillWebhookService) mirrorCCBillNewSale(ctx context.Context, sub *models.Subscription, data *CCBillNewSaleSuccessEvent) {
	railSubID := strings.TrimSpace(data.SubscriptionID)
	if railSubID == "" {
		return
	}
	rs := reconcile.RemoteSubscription{
		RailSubscriptionID: railSubID,
		Status:             reconcile.SubscriptionStatusActive,
		RawStatus:          string(EventTypeNewSaleSuccess),
		PlanID:             ccbillPriceLookupID(data.SubscriptionTypeID, data.FlexID),
	}
	if soldAt := ccbillEventPurchasedAt(data.Timestamp); soldAt != nil {
		rs.StartedAt = soldAt
		rs.LastBilledAt = soldAt
	}
	if next, err := parseCCBillDateUsingTimestamp(data.NextRenewalDate); err == nil && next != nil {
		rs.NextBillingAt = next
	}
	if cur, err := requireCCBillCurrency(data.BilledCurrencyCode, "billedCurrencyCode"); err == nil {
		rs.Currency = cur
		rawAmt := strings.TrimSpace(data.BilledRecurringPrice)
		if rawAmt == "" {
			rawAmt = strings.TrimSpace(data.BilledInitialPrice)
		}
		if cents, err := parseCCBillAmountCents(cur, rawAmt, "billedRecurringPrice", "billedRecurringPrice", false); err == nil {
			rs.AmountCents = int64(cents)
		}
	}
	if days, err := strconv.Atoi(strings.TrimSpace(string(data.RecurringPeriod))); err == nil && days > 0 && days <= 36500 {
		rs.IntervalDays = days
	}
	s.mirrorSchedule(ctx, s.DB, sub, rs, s.now())
}

// ccbillEventPurchasedAt parses a CCBill event `timestamp` ("YYYY-MM-DD
// HH:MM:SS") into the provider's transaction time; nil when absent or not an
// instant, so the payment row records now() rather than a guessed time.
func ccbillEventPurchasedAt(ts string) *time.Time {
	parsed, err := ccbillint.ParseInstant(ts)
	if err != nil {
		return nil
	}
	return &parsed
}

func (s *CCBillWebhookService) handleNewSaleFailure(ctx context.Context) error {
	s.Log.InfoContext(ctx, "Processing CCBill new sale failure notification", "eventType", s.Data.EventType)

	var data CCBillNewSaleFailureEvent
	if err := json.Unmarshal(s.Data.EventBody, &data); err != nil {
		return err
	}

	formID := data.FlexID
	failureCode := data.FailureCode
	transactionID := data.TransactionID
	failureReason := data.FailureReason
	price, priceLookupErr := s.PriceService.GetByCCBillPriceID(ctx, data.SubscriptionTypeID, data.FlexID)
	if _, err := requireCCBillCurrency(data.BilledCurrencyCode, "billedCurrencyCode"); err != nil {
		return err
	}
	// The decline of a collection's sale: the invoice takes another
	// payment, and the attempt names its customer.
	ordered := ""
	if attemptID, ok := ccbillReservation(data.ReservationID); ok && s.Collector != nil {
		customer, err := s.Collector.DeclineInvoiceCCBill(ctx, attemptID, failureCode, failureReason)
		switch {
		case err == nil:
			ordered = customer.String()
		case !db.IsNotFound(err):
			return err
		}
	}

	if err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		userID := ordered
		if userID == "" {
			var err error
			if userID, err = s.resolveUserID(ctx, data.Username); err != nil {
				return err
			}
		}

		if priceLookupErr != nil {
			s.Log.WarnContext(ctx, "Unable to validate CCBill form for new sale failure", logx.Err(priceLookupErr), "flex_id", formID)
		} else if err := s.ensureCCBillPriceMatches(price, formID, data.SubscriptionTypeID); err != nil {
			s.Log.WarnContext(ctx, "Payment form mismatch in new sale failure", logx.Err(err), "flex_id", formID)
		}

		customer, _ := billing.ParseCustomerID(userID)
		if userID != "" {
			notification := &models.NotificationEvent{
				ID:         uuidutil.NewV7(),
				CustomerID: customer.UUID(),
				EventType:  models.NotificationPaymentMethodFailed,
				Data: models.NotificationData{Source: "customer_checkout", FailureCode: failureCode, FailureReason: failureReason,
					PSPID: billing.PSPID(db.PSPIDFromContext(ctx)), Rail: billing.RailCCBill,
					RetryStatus: billing.NotificationRetryStopped, RecoveryAction: billing.NotificationRecoveryUpdatePaymentMethod},
			}
			if err := s.recordNotices(ctx, db.NewWithPgxTx(s.Log, tx), notification); err != nil {
				return err
			}
		}

		// The declined new sale is an attempt, and moved no money.
		if price != nil && userID != "" {
			psp, err := db.RequirePSPID(ctx)
			if err != nil {
				return err
			}
			if err := payments.RecordAttempt(ctx, db.NewWithPgxTx(s.Log, tx).Gen(ctx), payments.Attempt{
				MerchantID: price.MerchantID, CustomerID: customer.UUID(), PSPID: psp, Rail: string(models.RailCCBill),
				Kind: payments.AttemptKindInitial, Owner: payments.OwnerProvider, NewCard: true, ObservedVia: "webhook", Target: price.ID.String(),
				Answer: decline.Evidence{Code: strings.TrimSpace(failureCode), Text: strings.TrimSpace(failureReason)}, TransactionID: strings.TrimSpace(transactionID),
				Amount: price.Amount, Currency: price.Currency, At: s.now(),
			}); err != nil {
				return fmt.Errorf("record CCBill new-sale decline: %w", err)
			}
		}

		s.Log.InfoContext(ctx, "Handled new sale failure", "userID", userID, "failureCode", failureCode, "failureReason", failureReason, "transactionID", transactionID)

		return nil
	}); err != nil {
		return err
	}
	return nil
}

type parsedCCBillUpgrade struct {
	flexID                 string
	ccBillSubID            string
	transactionID          string
	originalSubscriptionID string
	billedAmountStr        string
	recurringAmountStr     string
	currency               string
	purchasedAt            time.Time
	periodEnd              time.Time
	recurringDays          int
}

func parseCCBillUpgradeSuccess(data *CCBillUpgradeSuccessEvent) (parsedCCBillUpgrade, error) {
	u := parsedCCBillUpgrade{
		flexID:                 strings.TrimSpace(data.FlexID),
		ccBillSubID:            strings.TrimSpace(data.SubscriptionID),
		transactionID:          ccbillint.TransactionID(data.TransactionID),
		originalSubscriptionID: strings.TrimSpace(data.OriginalSubscriptionID),
		billedAmountStr:        strings.TrimSpace(data.BilledInitialPrice),
		recurringAmountStr:     strings.TrimSpace(data.BilledRecurringPrice),
	}
	if u.billedAmountStr == "" {
		return u, webhooks.NewBillingError(webhooks.ErrorTypeValidation, "missing required field: billedInitialPrice", map[string]interface{}{"field": "billedInitialPrice"}, nil)
	}
	if u.ccBillSubID == "" {
		return u, webhooks.NewBillingError(webhooks.ErrorTypeValidation, "missing required field: subscriptionId", map[string]interface{}{"field": "subscriptionId"}, nil)
	}
	if u.originalSubscriptionID == "" {
		return u, webhooks.NewBillingError(webhooks.ErrorTypeValidation, "missing required field: originalSubscriptionId", map[string]interface{}{"field": "originalSubscriptionId"}, nil)
	}
	if u.transactionID == "" {
		return u, webhooks.NewBillingError(webhooks.ErrorTypeValidation, "missing required field: transactionId", map[string]interface{}{"field": "transactionId"}, nil)
	}
	currencyValue, err := requireCCBillCurrency(data.BilledCurrencyCode, "billedCurrencyCode")
	if err != nil {
		return u, err
	}
	u.currency = currencyValue

	initialNative, err := moneyutil.ParseMoney(u.currency, catalogwire.Decimal(u.billedAmountStr))
	if err != nil || initialNative < 0 {
		return u, webhooks.NewBillingError(webhooks.ErrorTypeValidation, "invalid billedInitialPrice", map[string]interface{}{"field": "billedInitialPrice", "value": u.billedAmountStr}, err)
	}
	purchasedAt := ccbillEventPurchasedAt(data.Timestamp)
	periodEnd, err := parseCCBillDateUsingTimestamp(data.NextRenewalDate)
	if err != nil || purchasedAt == nil || periodEnd == nil || !periodEnd.After(*purchasedAt) {
		return u, webhooks.NewBillingError(webhooks.ErrorTypeValidation, "CCBill upgrade requires its receipt time and next billing boundary", map[string]interface{}{"timestamp": data.Timestamp, "next_renewal_date": data.NextRenewalDate}, err)
	}
	u.purchasedAt, u.periodEnd = *purchasedAt, *periodEnd

	recurringDays, err := strconv.Atoi(strings.TrimSpace(string(data.RecurringPeriod)))
	if err != nil || recurringDays <= 0 || recurringDays > 36500 {
		return u, webhooks.NewBillingError(webhooks.ErrorTypeValidation, "CCBill upgrade requires its accepted recurring period", map[string]interface{}{"field": "recurringPeriod", "value": string(data.RecurringPeriod)}, err)
	}
	u.recurringDays = recurringDays

	if u.recurringAmountStr == "" {
		return u, webhooks.NewBillingError(webhooks.ErrorTypeValidation, "missing required field: billedRecurringPrice", map[string]interface{}{"field": "billedRecurringPrice"}, nil)
	}
	recurringNative, err := moneyutil.ParseMoney(u.currency, catalogwire.Decimal(u.recurringAmountStr))
	if err != nil || recurringNative <= 0 {
		return u, webhooks.NewBillingError(webhooks.ErrorTypeValidation, "invalid billedRecurringPrice", map[string]interface{}{"field": "billedRecurringPrice", "value": u.recurringAmountStr}, err)
	}
	return u, nil
}

func isCCBillValidationError(err error) bool {
	var billingErr *webhooks.BillingError
	return errors.As(err, &billingErr) && billingErr.Type == webhooks.ErrorTypeValidation
}

func (s *CCBillWebhookService) recordMalformedUpgrade(ctx context.Context, u parsedCCBillUpgrade, validationErr error) error {
	if u.transactionID == "" {
		return nil
	}
	psp, err := db.RequirePSPID(ctx)
	if err != nil {
		return err
	}
	meta := map[string]any{
		"psp_id":     psp.String(),
		"event_type": string(s.Data.EventType),
	}
	if u.originalSubscriptionID != "" {
		meta["original_subscription_id"] = u.originalSubscriptionID
	}
	if u.ccBillSubID != "" {
		meta["rail_subscription_id"] = u.ccBillSubID
	}
	return incidents.RecordLedgerRepair(ctx, s.DB, s.now(), incidents.LedgerRepair{
		Provider:       string(models.RailCCBill),
		Operation:      "malformed_upgrade",
		TransactionID:  u.transactionID,
		IdempotencyKey: "ccbill:upgrade_malformed:" + psp.String() + ":" + u.transactionID,
		Err:            validationErr,
		Metadata:       meta,
		Action:         fmt.Sprintf("CCBill upgrade %s could not be parsed (%v) and was acknowledged without booking. Inspect the upgrade in CCBill and reconcile the subscription and payment manually.", u.transactionID, validationErr),
	})
}

func (s *CCBillWebhookService) handleUpgradeSuccess(ctx context.Context) error {
	s.Log.InfoContext(ctx, "Processing CCBill upgrade success notification", "eventType", s.Data.EventType)

	var data CCBillUpgradeSuccessEvent
	if err := json.Unmarshal(s.Data.EventBody, &data); err != nil {
		validationErr := webhooks.NewBillingError(webhooks.ErrorTypeValidation, "invalid UpgradeSuccess payload", nil, err)
		var raw map[string]any
		if json.Unmarshal(s.Data.EventBody, &raw) == nil {
			u := parsedCCBillUpgrade{
				transactionID:          ccbillint.TransactionID(ccbillPayloadStringField(raw, "transactionId")),
				ccBillSubID:            ccbillPayloadStringField(raw, "subscriptionId"),
				originalSubscriptionID: ccbillPayloadStringField(raw, "originalSubscriptionId"),
			}
			if alertErr := s.recordMalformedUpgrade(ctx, u, validationErr); alertErr != nil {
				return fmt.Errorf("record malformed CCBill upgrade repair alert: %w", alertErr)
			}
		}
		return wrapCCBillWebhookErrorForRetry(validationErr)
	}

	return wrapCCBillWebhookErrorForRetry(s.handleUpgradeSuccessInternal(ctx, &data))
}

func (s *CCBillWebhookService) handleUpgradeSuccessInternal(ctx context.Context, data *CCBillUpgradeSuccessEvent) error {
	u, err := parseCCBillUpgradeSuccess(data)
	if err != nil {
		if alertErr := s.recordMalformedUpgrade(ctx, u, err); alertErr != nil {
			return fmt.Errorf("record malformed CCBill upgrade repair alert: %w", alertErr)
		}
		return err
	}
	flexID := u.flexID
	ccBillSubID := u.ccBillSubID
	transactionID := u.transactionID
	originalSubscriptionID := u.originalSubscriptionID
	billedAmountStr := u.billedAmountStr
	currencyValue := u.currency

	psp, err := db.RequirePSPID(ctx)
	if err != nil {
		return err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	repairKey := "ccbill:upgrade:" + psp.String() + ":" + transactionID
	clearRepair := func(ctx context.Context, d *db.DB) error {
		_, err := incidents.Clear(ctx, d.Gen(ctx), mid.UUID(), incidents.LedgerUnbooked, repairKey)
		return err
	}
	q := s.DB.Gen(ctx)
	payment, err := s.paymentService().GetByPSPTransactionID(ctx, models.RailCCBill, transactionID)
	if err != nil && !db.IsNotFound(err) {
		return fmt.Errorf("failed to check existing upgrade payment: %w", err)
	}
	if err == nil && payment.InvoiceID != nil {
		invoice, err := q.GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: mid.UUID(), ID: *payment.InvoiceID})
		if err != nil {
			return err
		}
		if models.DerefStr(invoice.SourceKind) == "ccbill_upgrade" && models.DerefStr(invoice.SourceKey) == originalSubscriptionID+":"+ccBillSubID {
			return clearRepair(ctx, s.DB)
		}
		return errors.New("CCBill upgrade transaction already identifies another bill")
	}
	var missingOriginal bool

	var mismatchRepairAlert *incidents.LedgerRepair
	if err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := db.NewWithPgxTx(s.Log, tx)
		priceService := catalog.NewPriceService(txdb)

		subscription, err := lockCCBillSubscription(ctx, txdb, originalSubscriptionID)
		if err != nil {
			if db.IsNotFound(err) {
				minor, amountErr := parseCCBillPositiveAmountCents(currencyValue, billedAmountStr, "billedInitialPrice", "billedAmount")
				_, recurringErr := parseCCBillPositiveAmountCents(currencyValue, u.recurringAmountStr, "billedRecurringPrice", "billedRecurringPrice")
				missingOriginal = amountErr == nil && minor > 0 && recurringErr == nil
				return fmt.Errorf("subscription not found for original rail subscription ID %s: %w", originalSubscriptionID, err)
			}
			return fmt.Errorf("failed to get subscription: %w", err)
		}

		oldPriceID := subscription.PriceID

		priceLookupID := ccbillPriceLookupID(data.SubscriptionTypeID, data.FlexID)
		newPrice, err := priceService.GetByCCBillPriceID(ctx, data.SubscriptionTypeID, data.FlexID)
		if err != nil {
			return fmt.Errorf("failed to find new price for CCBill price ID %s: %w", priceLookupID, err)
		}
		if err := s.ensureCCBillPriceMatches(newPrice, flexID, data.SubscriptionTypeID); err != nil {
			return err
		}

		// Validate the billed amount matches the new price.
		// Another currency is a mismatch even when its amount does not parse.
		billedAmountCents, err := parseCCBillAmountCents(currencyValue, billedAmountStr, "billedInitialPrice", "billedAmount", newPrice.Amount == 0)
		if err != nil && currencyValue == newPrice.Currency {
			return webhooks.NewBillingError(webhooks.ErrorTypeValidation, "invalid billedInitialPrice", map[string]interface{}{"field": "billedInitialPrice", "value": billedAmountStr}, err)
		}
		expectedAmountCents, err := moneyutil.NativeToRailMinorExact(newPrice.Currency, newPrice.Amount)
		if err != nil {
			return err
		}
		tolerance := expectedAmountCents * 2 / 100 // 2% tolerance, integer-only
		if currencyValue != newPrice.Currency || billedAmountCents < (expectedAmountCents-tolerance) || billedAmountCents > (expectedAmountCents+tolerance) {
			billingErr := webhooks.NewBillingError(webhooks.ErrorTypeAmount,
				"Upgrade billed amount does not match expected price",
				map[string]interface{}{
					"expected_amount_cents":       expectedAmountCents,
					"expected_currency":           newPrice.Currency,
					"billed_amount_cents":         billedAmountCents,
					"billed_amount":               billedAmountStr,
					"billed_currency":             currencyValue,
					"tolerance_cents":             tolerance,
					"new_price_id":                newPrice.ID.String(),
					"new_flex_id":                 flexID,
					"recurring_billing_option_id": data.SubscriptionTypeID,
					"original_subscription_id":    originalSubscriptionID,
					"new_subscription_id":         ccBillSubID,
				}, nil)

			s.logBillingError(ctx, billingErr, []any{"transaction_id", transactionID, "subscription_id", subscription.ID})
			// Durable operator trace for the real drifted charge, written after
			// the tx rolls back (see mismatchRepairAlert).
			subscriptionID := subscription.ID
			mismatchRepairAlert = &incidents.LedgerRepair{
				Provider:       string(models.RailCCBill),
				Operation:      "amount_mismatch",
				TransactionID:  transactionID,
				CustomerID:     subscription.CustomerID.String(),
				SubscriptionID: &subscriptionID,
				Err:            billingErr,
				Metadata:       billingErr.Context,
			}
			return billingErr
		}

		now := s.now()
		purchasedAt := &u.purchasedAt
		periodEnd := &u.periodEnd
		amount, err := moneyutil.RailMinorToNative(currencyValue, billedAmountCents)
		if err != nil {
			return err
		}
		recurringDays := u.recurringDays
		recurringCents, err := parseCCBillPositiveAmountCents(currencyValue, u.recurringAmountStr, "billedRecurringPrice", "billedRecurringPrice")
		if err != nil {
			return webhooks.NewBillingError(webhooks.ErrorTypeValidation, "invalid billedRecurringPrice", map[string]interface{}{"field": "billedRecurringPrice", "value": u.recurringAmountStr}, err)
		}
		recurringAmount, err := moneyutil.RailMinorToNative(currencyValue, recurringCents)
		if err != nil {
			return err
		}
		payment := &gen.BillingPayment{
			ID:             uuidutil.NewV7(),
			CustomerID:     subscription.CustomerID,
			SubscriptionID: &subscription.ID,
			Rail:           new(string(models.RailCCBill)),
			TransactionID:  transactionID,
			Amount:         amount,
			Currency:       currencyValue,
			OccurredAt:     *purchasedAt,
			CreatedAt:      now,
		}
		payments.SetCard(payment, models.ParseCard(data.CardType, data.Last4, ""))

		bill := ccbillUpgradeBill(subscription, newPrice, data, amount, currencyValue, *purchasedAt, *periodEnd)
		bill.Payment = payment
		result, err := observed.Record(ctx, txdb, bill, now)
		if err != nil {
			return fmt.Errorf("record CCBill upgrade bill: %w", err)
		}
		if err := clearRepair(ctx, txdb); err != nil {
			return err
		}
		if !result.PaymentCreated {
			s.Log.InfoContext(ctx, "Duplicate CCBill UpgradeSuccess transaction detected in transaction, skipping", "transaction_id", transactionID, "subscription_id", subscription.ID)
			return nil
		}

		if _, terminal := subscriptions.TerminalCancelReason(subscription); terminal {
			// Record retained money and its review finding without restoring
			// canceled access or adopting the replacement collection agreement.
			return nil
		}
		candidate := *subscription
		if err = candidate.ActivateWithPrice(newPrice); err != nil {
			return fmt.Errorf("failed to activate subscription: %w", err)
		}
		candidate.RailSubscriptionID = ccBillSubID
		// The provider's accepted upgrade period is authoritative; it need not
		// start at the old subscription's mutable paid-through value.
		candidate.CurrentPeriodStartsAt, candidate.CurrentPeriodEndsAt = purchasedAt, periodEnd

		if err = candidate.Validate(int64(billedAmountCents), now); err != nil {
			return fmt.Errorf("failed to validate subscription: %w", err)
		}

		q := txdb.Gen(ctx)
		nowUTC := now.UTC()
		if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
			MerchantID:     subscription.MerchantID,
			SubscriptionID: subscription.ID,
			FactType:       subscriptionlog.FactScheduleBound,
			EffectiveAt:    nowUTC,
			ObservedAt:     nowUTC,
			DedupeKey:      "ccbill_upgrade_bind:" + ccBillSubID,
			Source:         "provider",
			Payload: map[string]any{
				"rail_subscription_id": ccBillSubID,
				"psp_id":               subscription.PspID,
			},
		}); err != nil {
			return fmt.Errorf("append ccbill upgrade schedule binding: %w", err)
		}
		if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
			MerchantID:     subscription.MerchantID,
			SubscriptionID: subscription.ID,
			FactType:       subscriptionlog.FactPlanChanged,
			EffectiveAt:    nowUTC,
			ObservedAt:     nowUTC,
			DedupeKey:      "ccbill_upgrade_plan:" + ccBillSubID,
			Source:         "provider",
			PriceID:        &newPrice.ID,
			ProductID:      &newPrice.ProductID,
			Payload: map[string]any{
				"price_id":                         newPrice.ID,
				"product_id":                       newPrice.ProductID,
				"access_duration_hours_snapshot":   newPrice.AccessDurationHours,
				"provider_access_default_snapshot": newPrice.ProviderAccessDefault,
				"period_start":                     purchasedAt.UTC(),
				"period_end":                       periodEnd.UTC(),
			},
		}); err != nil {
			return fmt.Errorf("append ccbill upgrade plan fact: %w", err)
		}
		if (subscription.CurrentPeriodEndsAt != nil && !periodEnd.After(*subscription.CurrentPeriodEndsAt)) ||
			subscription.Status != models.StatusActive || subscription.CancelAtPeriodEnd {
			if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
				MerchantID:     subscription.MerchantID,
				SubscriptionID: subscription.ID,
				FactType:       subscriptionlog.FactReinstateRequested,
				EffectiveAt:    nowUTC,
				ObservedAt:     nowUTC,
				DedupeKey:      "ccbill_upgrade_period:" + ccBillSubID,
				Source:         "provider",
				Payload: map[string]any{
					"period_start": purchasedAt.UTC(),
					"period_end":   periodEnd.UTC(),
				},
			}); err != nil {
				return fmt.Errorf("append ccbill upgrade period fact: %w", err)
			}
		}

		if err := observed.AcceptTerms(ctx, txdb, "ccbill_upgrade:"+ccBillSubID, observed.Terms{SubscriptionID: subscription.ID, PriceID: newPrice.ID,
			Amount: recurringAmount, Currency: bill.Currency, FromDue: *periodEnd, Hours: recurringDays * 24}, now); err != nil {
			return fmt.Errorf("record accepted CCBill upgrade schedule: %w", err)
		}

		by := subscriptionlog.By(ctx, "paid_upgrade")
		if _, err := subscriptions.ReprojectEngine(ctx, txdb, subscription, nowUTC, by); err != nil {
			return fmt.Errorf("failed to update subscription: %w", err)
		}

		if err := s.updateAccessForUpgrade(ctx, txdb, priceService, subscription, oldPriceID, newPrice); err != nil {
			return fmt.Errorf("move access to the upgraded product: %w", err)
		}
		s.mirrorSchedule(ctx, txdb, subscription, reconcile.RemoteSubscription{
			RailSubscriptionID: originalSubscriptionID,
			Status:             reconcile.SubscriptionStatusCanceled,
			RawStatus:          string(EventTypeUpgradeSuccess),
			CanceledAt:         &now,
			EndReason:          string(models.EndReasonUser),
		}, now)
		s.mirrorSchedule(ctx, txdb, subscription, reconcile.RemoteSubscription{
			RailSubscriptionID: ccBillSubID,
			Status:             reconcile.SubscriptionStatusActive,
			RawStatus:          string(EventTypeUpgradeSuccess),
			PlanID:             priceLookupID,
			AmountCents:        int64(recurringCents),
			Currency:           currencyValue,
			IntervalDays:       recurringDays,
			LastBilledAt:       purchasedAt,
			NextBillingAt:      periodEnd,
			StartedAt:          purchasedAt,
		}, now)

		{
			notification := &models.NotificationEvent{
				ID:         uuidutil.NewV7(),
				CustomerID: subscription.CustomerID,
				EventType:  models.NotificationSubscriptionChanged,
				Data:       models.NotificationData{SubscriptionID: billing.SubscriptionID(subscription.ID), ToPriceID: newPrice.PublicID},
			}
			if err := s.recordNotices(ctx, db.NewWithPgxTx(s.Log, tx), notification); err != nil {
				return err
			}
		}

		s.Log.InfoContext(ctx, "Processed subscription upgrade successfully", "subscriptionID", subscription.ID, "userID", subscription.CustomerID.String(), "oldPriceID", oldPriceID, "newPriceID", newPrice.ID, "billedAmount", moneyutil.FormatRailMinor(billedAmountCents, currencyValue), "transactionID", transactionID, "newFlexID", flexID, "originalSubscriptionID", originalSubscriptionID, "newSubscriptionID", ccBillSubID)

		return nil
	}); err != nil {
		if isCCBillValidationError(err) {
			if alertErr := s.recordMalformedUpgrade(ctx, u, err); alertErr != nil {
				return fmt.Errorf("record malformed CCBill upgrade repair alert: %w", alertErr)
			}
		}
		if missingOriginal {
			if alertErr := incidents.RecordLedgerRepair(ctx, s.DB, s.now(), incidents.LedgerRepair{
				Provider: "ccbill", Operation: "provider_bill_unresolved", TransactionID: transactionID, IdempotencyKey: repairKey, Err: err,
				Metadata: map[string]any{"psp_id": psp.String(), "original_subscription_id": originalSubscriptionID, "rail_subscription_id": ccBillSubID},
				Action:   "Confirm the original subscription in CCBill and OpenRails. CCBill redelivers the upgrade notice until it books.",
			}); alertErr != nil {
				return alertErr
			}
		}
		if mismatchRepairAlert != nil {
			if alertErr := incidents.RecordLedgerRepair(ctx, s.DB, s.now(), *mismatchRepairAlert); alertErr != nil {
				return fmt.Errorf("record CCBill upgrade amount mismatch repair alert: %w", alertErr)
			}
		}
		return err
	}
	return nil
}

// ccbillUpgradeBill freezes the authenticated replacement enrollment's actual
// amount and service period. Its identity is the replacement agreement, not a
// delivery or payment ID; replaying its receipt cannot create a second invoice.
func ccbillUpgradeBill(sub *models.Subscription, price *models.Price, event *CCBillUpgradeSuccessEvent, amount int64, currency string, start, end time.Time) observed.Bill {
	description := strings.TrimSpace(event.ProductDesc)
	if description == "" {
		description = "CCBill subscription upgrade"
	}
	return observed.Bill{PSPID: sub.PspID, CustomerID: sub.CustomerID, SubscriptionID: &sub.ID,
		Owner: string(sub.CollectionPolicy), Kind: "adjustment", SourceKind: "ccbill_upgrade",
		SourceKey:         strings.TrimSpace(event.OriginalSubscriptionID) + ":" + strings.TrimSpace(event.SubscriptionID),
		ProviderReference: strings.TrimSpace(event.SubscriptionID), Currency: currency, Total: amount,
		PeriodStart: start, PeriodEnd: end, DueAt: start, Settled: true, SettlementSource: "cash",
		Lines: []observed.Line{{PriceID: &price.ID, ProductID: &price.ProductID, Description: description,
			UnitAmount: amount, Amount: amount, BillingIntervalHours: price.BillingIntervalHours,
			AccessDurationHours: price.AccessDurationHours, ProviderAccessDefault: price.ProviderAccessDefault}}}
}

// updateAccessForUpgrade moves the subscription's access to the upgraded
// product as every in-place tier change does: its windows and grace close now
// and the new product opens for the rest of the paid period. A price change
// within one product keeps its window.
func (s *CCBillWebhookService) updateAccessForUpgrade(ctx context.Context, d *db.DB, priceService *catalog.PriceService, subscription *models.Subscription, oldPriceID uuid.UUID, newPrice *models.Price) error {
	oldPrice, err := priceService.GetByID(ctx, oldPriceID)
	if err != nil {
		return fmt.Errorf("failed to get old price: %w", err)
	}
	if oldPrice.ProductID == newPrice.ProductID {
		return nil
	}
	return s.lifecycleIn(d).SwitchTierAccess(ctx, d, subscription, s.now())
}

func (s *CCBillWebhookService) handleUpgradeFailure(ctx context.Context) error {
	s.Log.InfoContext(ctx, "Processing CCBill upgrade failure notification", "eventType", s.Data.EventType)

	var data CCBillUpgradeFailureEvent
	if err := json.Unmarshal(s.Data.EventBody, &data); err != nil {
		return err
	}

	transactionID := data.TransactionID
	failureCode := data.FailureCode
	failureReason := data.FailureReason
	originalSubscriptionID := data.OriginalSubscriptionID
	if _, err := requireCCBillCurrency(data.BilledCurrencyCode, "billedCurrencyCode"); err != nil {
		return err
	}

	if err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		userID, err := s.resolveUserID(ctx, data.Username)
		if err != nil {
			return err
		}

		if userID != "" {
			customer, _ := billing.ParseCustomerID(userID)
			notification := &models.NotificationEvent{
				ID:         uuidutil.NewV7(),
				CustomerID: customer.UUID(),
				EventType:  models.NotificationPaymentMethodFailed,
				Data: models.NotificationData{Source: "customer_subscription_change", FailureCode: failureCode, FailureReason: failureReason,
					PSPID: billing.PSPID(db.PSPIDFromContext(ctx)), Rail: billing.RailCCBill,
					RetryStatus: billing.NotificationRetryStopped, RecoveryAction: billing.NotificationRecoveryUpdatePaymentMethod},
			}
			if err := s.recordNotices(ctx, db.NewWithPgxTx(s.Log, tx), notification); err != nil {
				return err
			}
		}

		s.Log.InfoContext(ctx, "Handled upgrade failure", "userID", userID, "failureCode", failureCode, "failureReason", failureReason, "transactionID", transactionID, "originalSubscriptionID", originalSubscriptionID)

		return nil
	}); err != nil {
		return err
	}
	return nil
}
