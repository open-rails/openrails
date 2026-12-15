package ccbill

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/disputerules"
	"github.com/open-rails/openrails/internal/modules/disputes"
	"github.com/open-rails/openrails/internal/rails"

	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/checkout"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	identitydir "github.com/open-rails/openrails/internal/identity"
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
	"github.com/jonboulle/clockwork"
	ccbillint "github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

type CCBillWebhookService struct {
	Data                         CCBillWebhookEvent
	DB                           *db.DB
	Clock                        clockwork.Clock
	CCBillClient                 *ccbillint.RESTClient
	ProductService               *catalog.ProductService
	PriceService                 *catalog.PriceService
	SubscriptionRepo             *subscriptions.SubscriptionRepo
	SubscriptionLifecycleService *subscriptions.SubscriptionLifecycleService
	ProfileRepo                  *identitydir.Customers
	PaymentService               *payments.PaymentService
	DeduplicationService         *webhooks.DeduplicationService
	Collector                    *checkout.Collector
	// Disputes records each chargeback; nil records with no alerts.
	Disputes *disputes.Service
	Log      *slog.Logger
}

// now returns the current time from the service's clock, or time.Now() if no clock is set.
func (s *CCBillWebhookService) now() time.Time { return timeutil.FirstClock(s.Clock).Now() }

func (s *CCBillWebhookService) mirrorSchedule(ctx context.Context, d *db.DB, sub *models.Subscription, rs reconcile.RemoteSubscription, now time.Time) {
	if d == nil || strings.TrimSpace(rs.RailSubscriptionID) == "" {
		return
	}
	if sub != nil && sub.CollectionPolicy == models.CollectionPolicyEngine {
		return
	}
	var merchantID, pspID uuid.UUID
	if sub != nil {
		merchantID, pspID = sub.MerchantID, sub.PspID
	}
	if merchantID == uuid.Nil {
		if mid, ok := merchant.FromContext(ctx); ok {
			merchantID = mid.UUID()
		}
	}
	if pspID == uuid.Nil {
		pspID = db.PSPIDFromContext(ctx)
	}
	if merchantID == uuid.Nil || pspID == uuid.Nil {
		return
	}
	if len(rs.Raw) == 0 && len(s.Data.EventBody) > 0 {
		rs.Raw = s.Data.EventBody
	}
	if err := reconcile.MirrorProviderSchedule(ctx, d.Gen(ctx), merchantID, pspID, reconcile.ProviderCCBill, rs, now, reconcile.ObservationSourceWebhook, nil); err != nil {
		s.Log.WarnContext(ctx, "ccbill webhook: mirroring provider schedule failed", "event_type", s.Data.EventType, "rail_subscription_id", rs.RailSubscriptionID, logx.Err(err))
	}
}

// parseCCBillDateUsingTimestamp parses a date-only field (nextRenewalDate,
// nextRetryDate) as the END of that day, so no access gap opens.
func parseCCBillDateUsingTimestamp(dateStr string) (*time.Time, error) {
	if strings.TrimSpace(dateStr) == "" {
		return nil, nil
	}
	d, err := ccbillint.ParseDate(dateStr)
	if err != nil {
		return nil, err
	}
	end := ccbillint.DayEnd(d)
	return &end, nil
}

// ccbillGraceCap bounds how far past the paid term end the CCBill-announced
// retry date a notice names may fall.
const ccbillGraceCap = 72 * time.Hour

func capCCBillRetryAt(nextRetryAt, paidTermEnd *time.Time) *time.Time {
	if nextRetryAt == nil {
		return nil
	}
	candidate := nextRetryAt.UTC()
	if paidTermEnd != nil {
		maxGraceEnd := paidTermEnd.UTC().Add(ccbillGraceCap)
		if candidate.After(maxGraceEnd) {
			candidate = maxGraceEnd
		}
	}
	return &candidate
}

func parseCCBillPositiveAmountCents(currency, rawAmount, parseFieldName, invalidFieldName string) (moneyutil.Cents, error) {
	return parseCCBillAmountCents(currency, rawAmount, parseFieldName, invalidFieldName, false)
}

// parseCCBillAmountCents reads CCBill's major-unit amount in the currency the
// same event declares, as rail minor units.
func parseCCBillAmountCents(currency, rawAmount, parseFieldName, invalidFieldName string, allowZero bool) (moneyutil.Cents, error) {
	amountCents, err := moneyutil.DecimalToRailMinor(currency, rawAmount)
	if err != nil {
		return 0, fmt.Errorf("failed to parse %s '%s': %w", parseFieldName, rawAmount, err)
	}

	if amountCents < 0 || (!allowZero && amountCents == 0) {
		return 0, fmt.Errorf("invalid %s: %d cents - must be greater than 0", invalidFieldName, amountCents)
	}

	return amountCents, nil
}

// requireCCBillCurrency is the CCBill currency ingestion boundary: its result
// is written to a payments row, so it returns the canonical upper-case code.
// CCBill sends the ISO-4217 numeric code; an alpha code is upper-cased.
func requireCCBillCurrency(currencyCode rails.Stringish, fieldName string) (string, error) {
	normalized := strings.ToUpper(currencyCode.Trimmed())
	if normalized == "" {
		return "", webhooks.NewBillingError(
			webhooks.ErrorTypeValidation,
			"missing required currency code",
			map[string]interface{}{"field": fieldName},
			nil,
		)
	}

	// The outbound FlexForm's currency table, read in reverse: every billable
	// currency maps back, so a real charge is never refused here as a mismatch.
	if currency, ok := ccbillint.CurrencyFromCode(currencyCode.Trimmed()); ok {
		return currency, nil
	}
	return normalized, nil
}

func ccbillPriceLookupID(rboID, flexID string) string {
	if id := strings.TrimSpace(rboID); id != "" {
		return id
	}
	return strings.TrimSpace(flexID)
}

func (s *CCBillWebhookService) ensureFlexFormMatches(price *models.Price, flexID string) error {
	expectedFlexID, ok := price.GetCCBillFlexID()
	if !ok {
		return fmt.Errorf("price %s is missing CCBill flexform configuration", price.ID)
	}
	if strings.TrimSpace(flexID) != expectedFlexID {
		return fmt.Errorf("payment form id mismatch: got %s, want %s", flexID, expectedFlexID)
	}
	return nil
}

func (s *CCBillWebhookService) ensureCCBillPriceMatches(price *models.Price, flexID, rboID string) error {
	if expectedRBO, ok := price.GetCCBillRecurringBillingOption(); ok && strings.TrimSpace(rboID) != "" {
		if strings.TrimSpace(rboID) != expectedRBO {
			return fmt.Errorf("recurring billing option mismatch: got %s, want %s", rboID, expectedRBO)
		}
		return nil
	}
	return s.ensureFlexFormMatches(price, flexID)
}

func (s *CCBillWebhookService) resolveUserID(ctx context.Context, username string) (string, error) {
	if s.ProfileRepo == nil {
		return "", fmt.Errorf("profile repo is not configured")
	}
	userID, err := s.ProfileRepo.GetUserIDByUsername(ctx, username)
	if err != nil {
		return "", fmt.Errorf("failed to resolve username '%s': %w", username, err)
	}
	return userID, nil
}

func (s *CCBillWebhookService) paymentService() *payments.PaymentService {
	if s.PaymentService != nil {
		return s.PaymentService
	}
	if s.DB != nil {
		return payments.NewPaymentService(s.DB, s.Clock)
	}
	return nil
}

func ccbillPayloadStringField(payload map[string]interface{}, key string) string {
	if payload == nil {
		return ""
	}
	value, ok := payload[key]
	if !ok || value == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(value))
}

func (s *CCBillWebhookService) stableDedupeEventKey() string {
	body := json.RawMessage(s.Data.EventBody)
	if len(body) == 0 {
		sum := sha256.Sum256([]byte(strings.TrimSpace(string(s.Data.EventType))))
		return "ccbill:empty:" + hex.EncodeToString(sum[:8])
	}

	var payload map[string]interface{}
	if err := json.Unmarshal(body, &payload); err != nil {
		sum := sha256.Sum256(body)
		return "ccbill:raw:" + hex.EncodeToString(sum[:8])
	}

	if s.Data.EventType == EventTypeRefund {
		var refund CCBillRefundEvent
		if json.Unmarshal(body, &refund) == nil {
			if id, ok := ccbillRefundID(&refund); ok {
				return id + ":" + refund.ClientSubacc + ":" + ccbillint.TransactionID(refund.SubscriptionID) + ":" + string(refund.CurrencyCode)
			}
		}
	} else if txID := ccbillPayloadStringField(payload, "transactionId"); txID != "" && s.Data.EventType != EventTypeChargeback {
		return "tx:" + txID
	}

	canonical, err := json.Marshal(payload)
	if err != nil {
		sum := sha256.Sum256(body)
		return "ccbill:raw:" + hex.EncodeToString(sum[:8])
	}

	sum := sha256.Sum256(canonical)
	return "ccbill:event:" + hex.EncodeToString(sum[:8])
}

// ccbillRefundID names one Refund notice; it is the notice's dedupe key and
// its reversal's transaction id. CCBill does not say whether transactionId is
// the refund's or the refunded charge's: if the charge's, every partial
// refund of it shares one, so the event time and amount tell them apart, and
// a redelivery repeats all three. false when the notice has no time.
func ccbillRefundID(data *CCBillRefundEvent) (string, bool) {
	at, timeErr := ccbillint.ParseInstant(data.Timestamp)
	currency, err := requireCCBillCurrency(data.CurrencyCode, "currencyCode")
	if err != nil || timeErr != nil {
		return "", false
	}
	cents, err := parseCCBillPositiveAmountCents(currency, data.Amount, "refund amount", "amount")
	if err != nil {
		return "", false
	}
	return "refund:" + ccbillint.TransactionID(data.TransactionID) + ":" + at.Format("20060102150405.999999") + ":" + strconv.FormatInt(int64(cents), 10), true
}

const (
	EventTypeNewSaleSuccess     CCBillWebhookEventType = "NewSaleSuccess"
	EventTypeNewSaleFailure     CCBillWebhookEventType = "NewSaleFailure"
	EventTypeRenewalSuccess     CCBillWebhookEventType = "RenewalSuccess"
	EventTypeRenewalFailure     CCBillWebhookEventType = "RenewalFailure"
	EventTypeUpgradeSuccess     CCBillWebhookEventType = "UpgradeSuccess"
	EventTypeUpgradeFailure     CCBillWebhookEventType = "UpgradeFailure"
	EventTypeCancellation       CCBillWebhookEventType = "Cancellation"
	EventTypeExpiration         CCBillWebhookEventType = "Expiration"
	EventTypeBillingDateChange  CCBillWebhookEventType = "BillingDateChange"
	EventTypeCustomerDataUpdate CCBillWebhookEventType = "CustomerDataUpdate"
	EventTypeUserReactivation   CCBillWebhookEventType = "UserReactivation"
	EventTypeRefund             CCBillWebhookEventType = "Refund"
	EventTypeVoid               CCBillWebhookEventType = "Void"
	EventTypeChargeback         CCBillWebhookEventType = "Chargeback"
)

func (s *CCBillWebhookService) logBillingError(ctx context.Context, err *webhooks.BillingError, additionalFields []any) {
	fields := []any{"error_type", err.Type, "error_message", err.Message, "error_context", err.Context}
	for k, v := range additionalFields {
		fields = append(fields, k, v)
	}
	s.Log.With(fields...).ErrorContext(ctx, "Billing operation failed")
}

func shouldTreatCCBillErrorAsNonRetryable(err error) bool {
	if err == nil {
		return false
	}

	var billingErr *webhooks.BillingError
	if errors.As(err, &billingErr) {
		switch billingErr.Type {
		case webhooks.ErrorTypeValidation, webhooks.ErrorTypeAmount, webhooks.ErrorTypeDuplicate, webhooks.ErrorTypeStatusChange:
			return true
		case webhooks.ErrorTypeBusinessLogic, webhooks.ErrorTypeDatabase, webhooks.ErrorTypeNotFound:
			return false
		}
	}

	// Subscription lookups can fail due to out-of-order webhook delivery.
	// Keep these retryable.
	if db.IsNotFound(err) {
		return false
	}

	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "failed to parse billedinitialprice") ||
		strings.Contains(msg, "failed to parse billedamount") ||
		strings.Contains(msg, "invalid billedamount") ||
		strings.Contains(msg, "failed to parse nextrenewaldate") ||
		strings.Contains(msg, "payment form id mismatch") ||
		strings.Contains(msg, "payment form name mismatch") {
		return true
	}

	return false
}

func wrapCCBillWebhookErrorForRetry(err error) error {
	if err == nil {
		return nil
	}
	if shouldTreatCCBillErrorAsNonRetryable(err) {
		return webhooks.MarkWebhookErrorNonRetryable(err)
	}
	return err
}

func (s *CCBillWebhookService) HandleCCBillWebhook(ctx context.Context) error {
	if err := s.validateWebhookAuth(ctx); err != nil {
		return webhooks.MarkWebhookErrorNonRetryable(err)
	}
	if s.Data.EventType != EventTypeNewSaleSuccess && s.Data.EventType != EventTypeRenewalSuccess && s.DeduplicationService != nil {
		return s.DeduplicationService.ProcessWebhook(
			ctx,
			s.stableDedupeEventKey(),
			string(s.Data.EventType),
			models.RailCCBill.EventSource(),
			s.handleCCBillWebhookDispatch,
		)
	}
	return s.handleCCBillWebhookDispatch(ctx)
}

func (s *CCBillWebhookService) handleCCBillWebhookDispatch(ctx context.Context) error {
	var err error
	switch s.Data.EventType {
	case EventTypeNewSaleSuccess:
		err = s.handleNewSaleSuccess(ctx)
	case EventTypeNewSaleFailure:
		err = s.handleNewSaleFailure(ctx)
	case EventTypeRenewalSuccess:
		err = s.handleRenewalSuccess(ctx)
	case EventTypeRenewalFailure:
		err = s.handleRenewalFailure(ctx)
	case EventTypeUpgradeSuccess:
		err = s.handleUpgradeSuccess(ctx)
	case EventTypeUpgradeFailure:
		err = s.handleUpgradeFailure(ctx)
	case EventTypeCancellation:
		err = s.handleCancel(ctx)
	case EventTypeExpiration:
		err = s.handleExpiration(ctx)
	case EventTypeBillingDateChange:
		err = s.handleBillingDateChange(ctx)
	case EventTypeCustomerDataUpdate:
		err = s.handleCustomerDataUpdate(ctx)
	case EventTypeUserReactivation:
		err = s.handleUserReactivation(ctx)
	case EventTypeRefund:
		err = s.handleRefund(ctx)
	case EventTypeVoid:
		err = s.handleVoid(ctx)
	case EventTypeChargeback:
		err = s.handleChargeback(ctx)
	default:
		s.Log.WarnContext(ctx, "Unsupported CCBill webhook event type", "rail", "ccbill", "event_type", s.Data.EventType)
		return webhooks.MarkWebhookErrorNonRetryable(fmt.Errorf("unsupported event type: %s", s.Data.EventType))
	}
	if err != nil {
		return err
	}
	if s.Data.EventType != EventTypeRefund && s.Data.EventType != EventTypeChargeback {
		s.persistWebhookSubacc(ctx)
	}
	return nil
}

// persistWebhookSubacc records the webhook payload's validated clientSubacc in
// billing.subscriptions.rail_state["client_subacc"] for any local CCBill
// subscription referenced by the event. Best-effort so a lookup miss on a
// non-subscription event (e.g. failed sale or held refund) never fails delivery.
func (s *CCBillWebhookService) persistWebhookSubacc(ctx context.Context) {
	if s.DB == nil || s.SubscriptionRepo == nil {
		return
	}
	var refs struct {
		ClientSubacc      string `json:"clientSubacc"`
		SubscriptionID    string `json:"subscriptionId"`
		NewSubscriptionID string `json:"newSubscriptionId"`
	}
	if err := json.Unmarshal(s.Data.EventBody, &refs); err != nil {
		return
	}
	subacc := strings.TrimSpace(refs.ClientSubacc)
	if subacc == "" {
		return
	}
	now := s.now()
	seen := map[string]struct{}{}
	for _, rawID := range []string{refs.SubscriptionID, refs.NewSubscriptionID} {
		railSubID := strings.TrimSpace(rawID)
		if railSubID == "" {
			continue
		}
		if _, dup := seen[railSubID]; dup {
			continue
		}
		seen[railSubID] = struct{}{}
		sub, err := s.SubscriptionRepo.GetByPSPSubscriptionID(ctx, string(models.RailCCBill), railSubID)
		if err != nil || sub == nil || sub.CCBillSubacc() == subacc {
			continue
		}
		if _, err := subscriptionlog.SetCCBillSubacc(ctx, s.DB.Gen(ctx), gen.SetSubscriptionCCBillSubaccParams{
			MerchantID: sub.MerchantID,
			ID:         sub.ID,
			Subacc:     subacc,
			Now:        now,
		}); err != nil && s.Log != nil {
			s.Log.WarnContext(ctx, "ccbill webhook: failed to persist client_subacc in rail_state", "subscription_id", sub.ID, "err", err)
		}
	}
}

func (s *CCBillWebhookService) validateWebhookAuth(ctx context.Context) error {
	// Fail CLOSED: the accnum/subacc match against the ctx merchant's armed
	// account is the only per-merchant authentication a CCBill callback gets
	// (the rail has no HMAC). No client = nothing to check it against.
	if s.CCBillClient == nil {
		return fmt.Errorf("ccbill webhook auth failed: no armed ccbill account to authenticate against")
	}

	var common CCBillCommonFields
	if err := json.Unmarshal(s.Data.EventBody, &common); err != nil {
		return fmt.Errorf("parse ccbill webhook auth fields: %w", err)
	}
	clientAccnum := common.ClientAccnum.Trimmed()
	clientSubacc := strings.TrimSpace(common.ClientSubacc)
	if err := s.CCBillClient.ValidateWebhookAuth(clientAccnum, clientSubacc); err != nil {
		s.Log.WarnContext(ctx, "CCBill webhook rejected due to account mismatch", "event_type", s.Data.EventType, "client_accnum_set", clientAccnum != "", "client_subacc_set", clientSubacc != "")
		return fmt.Errorf("ccbill webhook auth failed: %w", err)
	}
	return nil
}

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

func (s *CCBillWebhookService) handleUpgradeSuccess(ctx context.Context) error {
	s.Log.InfoContext(ctx, "Processing CCBill upgrade success notification", "eventType", s.Data.EventType)

	var data CCBillUpgradeSuccessEvent
	if err := json.Unmarshal(s.Data.EventBody, &data); err != nil {
		return err
	}

	flexID := strings.TrimSpace(data.FlexID)
	ccBillSubID := strings.TrimSpace(data.SubscriptionID)
	transactionID := ccbillint.TransactionID(data.TransactionID)
	originalSubscriptionID := strings.TrimSpace(data.OriginalSubscriptionID)
	billedAmountStr := strings.TrimSpace(data.BilledInitialPrice)

	if billedAmountStr == "" {
		return fmt.Errorf("missing required field: billedInitialPrice")
	}

	if strings.TrimSpace(ccBillSubID) == "" {
		return fmt.Errorf("missing required field: subscriptionId")
	}

	if originalSubscriptionID == "" {
		return fmt.Errorf("missing required field: originalSubscriptionId")
	}

	if transactionID == "" {
		return fmt.Errorf("missing required field: transactionId")
	}

	currencyValue, err := requireCCBillCurrency(data.BilledCurrencyCode, "billedCurrencyCode")
	if err != nil {
		return err
	}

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
				at := ccbillEventPurchasedAt(data.Timestamp)
				end, dateErr := parseCCBillDateUsingTimestamp(data.NextRenewalDate)
				missingOriginal = amountErr == nil && minor > 0 && dateErr == nil && at != nil && end != nil && end.After(*at)
				return fmt.Errorf("subscription not found for original rail subscription ID: %s", originalSubscriptionID)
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
			return err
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
		purchasedAt := ccbillEventPurchasedAt(data.Timestamp)
		periodEnd, err := parseCCBillDateUsingTimestamp(data.NextRenewalDate)
		if err != nil || purchasedAt == nil || periodEnd == nil || !periodEnd.After(*purchasedAt) {
			return errors.New("CCBill upgrade requires its receipt time and next billing boundary")
		}
		amount, err := moneyutil.RailMinorToNative(currencyValue, billedAmountCents)
		if err != nil {
			return err
		}
		recurringDays, err := strconv.Atoi(strings.TrimSpace(string(data.RecurringPeriod)))
		if err != nil || recurringDays <= 0 || recurringDays > 36500 {
			return errors.New("CCBill upgrade requires its accepted recurring period")
		}
		recurringCents, err := parseCCBillPositiveAmountCents(currencyValue, data.BilledRecurringPrice, "billedRecurringPrice", "billedRecurringPrice")
		if err != nil {
			return err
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

		bill := ccbillUpgradeBill(subscription, newPrice, &data, amount, currencyValue, *purchasedAt, *periodEnd)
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

// handleBillingDateChange records CCBill moving its next rebill date. A date is
// not a payment, so the paid period never moves here; the next RenewalSuccess
// pays for the next period.
func (s *CCBillWebhookService) handleBillingDateChange(ctx context.Context) error {
	var data CCBillBillingDateChangeEvent
	if err := json.Unmarshal(s.Data.EventBody, &data); err != nil {
		return err
	}
	next, err := parseCCBillDateUsingTimestamp(data.NextRenewalDate)
	if err != nil {
		return fmt.Errorf("failed to parse nextRenewalDate '%s': %w", data.NextRenewalDate, err)
	}
	if next == nil {
		return fmt.Errorf("missing nextRenewalDate")
	}
	unknown := false
	if err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		sub, err := subscriptions.NewSubscriptionRepo(db.NewWithPgxTx(s.Log, tx)).GetByPSPSubscriptionID(ctx, string(models.RailCCBill), data.SubscriptionID)
		if err != nil {
			if db.IsNotFound(err) {
				unknown = true
				return nil
			}
			return fmt.Errorf("failed to get subscription: %w", err)
		}
		s.Log.InfoContext(ctx, "CCBill moved the next rebill date; the paid period is unchanged", "subscription_id", sub.ID, "rail_subscription_id", data.SubscriptionID, "next_rebill", next, "current_period_ends_at", sub.CurrentPeriodEndsAt)
		s.mirrorSchedule(ctx, db.NewWithPgxTx(s.Log, tx), sub, reconcile.RemoteSubscription{
			RailSubscriptionID: strings.TrimSpace(data.SubscriptionID),
			Status:             reconcile.SubscriptionStatusActive,
			RawStatus:          string(EventTypeBillingDateChange),
			NextBillingAt:      next,
		}, s.now())
		return webhooks.MarkWebhookProcessedInTx(ctx, tx)
	}); err != nil {
		return err
	}
	if unknown {
		return s.keepForSubscription(ctx, data.SubscriptionID)
	}
	return nil
}

func (s *CCBillWebhookService) handleCustomerDataUpdate(ctx context.Context) error {
	s.Log.InfoContext(ctx, "Processing CCBill customer data update notification", "eventType", s.Data.EventType)

	var data CCBillCustomerDataUpdateEvent
	if err := json.Unmarshal(s.Data.EventBody, &data); err != nil {
		return err
	}

	pSubscriptionID := data.SubscriptionID

	if err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := db.NewWithPgxTx(s.Log, tx)
		subRepo := subscriptions.NewSubscriptionRepo(txdb, s.Clock)

		sub, err := subRepo.GetByPSPSubscriptionID(ctx, string(models.RailCCBill), pSubscriptionID)
		if err != nil {
			if db.IsNotFound(err) {
				s.Log.WarnContext(ctx, "CCBill notice names a subscription OpenRails does not hold; answered without effect", "eventType", s.Data.EventType, "rail_subscription_id", pSubscriptionID)
				return webhooks.MarkWebhookProcessedInTx(ctx, tx)
			}
			return fmt.Errorf("failed to get subscription: %w", err)
		}

		s.Log.InfoContext(ctx, "Processed customer data update successfully", "subscriptionID", sub.ID, "userID", sub.CustomerID.String(), "railSubscriptionID", pSubscriptionID)

		// The dedup mark commits atomically with the customer-data effect.
		return webhooks.MarkWebhookProcessedInTx(ctx, tx)
	}); err != nil {
		return err
	}

	return nil
}

// handleUserReactivation carries no payment. It resumes a canceled membership
// only inside a period already paid for; anything else is a finding, never
// access.
func (s *CCBillWebhookService) handleUserReactivation(ctx context.Context) error {
	var data CCBillUserReactivationEvent
	if err := json.Unmarshal(s.Data.EventBody, &data); err != nil {
		return err
	}
	railSubID := strings.TrimSpace(data.SubscriptionID)
	if railSubID == "" {
		return fmt.Errorf("missing required field: subscriptionId")
	}
	if strings.TrimSpace(data.TransactionID) == "" {
		return fmt.Errorf("missing required field: transactionId")
	}
	unknown := false
	err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := db.NewWithPgxTx(s.Log, tx)
		sub, err := lockCCBillSubscription(ctx, d, railSubID)
		if err != nil {
			if db.IsNotFound(err) {
				unknown = true
				return nil
			}
			return fmt.Errorf("load subscription for reactivation: %w", err)
		}
		now := s.now().UTC()
		if sub.Status != models.StatusEnded && !sub.CancelAtPeriodEnd {
			// Its cancel may still be on its way (CCBill retries a failed
			// post): the reactivation is kept so that cancel is held.
			s.Log.InfoContext(ctx, "CCBill UserReactivation on a live subscription; access follows payments", "subscription_id", sub.ID, "status", sub.Status)
			rs := reconcile.RemoteSubscription{RailSubscriptionID: railSubID, Status: reconcile.SubscriptionStatusActive, RawStatus: string(EventTypeUserReactivation)}
			if next, err := parseCCBillDateUsingTimestamp(data.NextRenewalDate); err == nil && next != nil {
				rs.NextBillingAt = next
			}
			s.mirrorSchedule(ctx, d, sub, rs, now)
			return subscriptionlog.Reactivated(ctx, d.Gen(ctx), sub.MerchantID, sub.ID, now, subscriptionlog.By(ctx, ccbillReactivated))
		}
		rs := reconcile.RemoteSubscription{RailSubscriptionID: railSubID, Status: reconcile.SubscriptionStatusActive, RawStatus: string(EventTypeUserReactivation)}
		if next, err := parseCCBillDateUsingTimestamp(data.NextRenewalDate); err == nil && next != nil {
			rs.NextBillingAt = next
		}
		s.mirrorSchedule(ctx, d, sub, rs, now)
		if !ccbillCanResume(sub, now) {
			return raiseCCBillIncident(ctx, d, sub, ccbillReactivationUnapplied,
				"CCBill reactivated a membership with no paid period left. Access returns with CCBill's next RenewalSuccess; confirm the charge in CCBill.",
				map[string]any{"transaction_id": data.TransactionID, "next_renewal_date": data.NextRenewalDate, "end_reason": subscriptions.NormalizeEndReason(sub.EndReason)})
		}
		if err := subscriptionlog.AppendFact(ctx, d.Gen(ctx), subscriptionlog.FactParams{
			MerchantID:     sub.MerchantID,
			SubscriptionID: sub.ID,
			FactType:       subscriptionlog.FactResumeRequested,
			EffectiveAt:    now,
			ObservedAt:     now,
			DedupeKey:      "ccbill_reactivation:" + s.stableDedupeEventKey(),
			Source:         "provider",
		}); err != nil {
			return fmt.Errorf("append ccbill resume fact: %w", err)
		}
		by := subscriptionlog.By(ctx, "resume")
		reprojectCtx := subscriptions.WithProviderRead(ctx, sub.PspID, now)
		outcome, err := s.lifecycleIn(d).ReprojectAndSync(reprojectCtx, d, sub.ID, now, subscriptions.ReprojectOptions{
			Attribution:            &by,
			SuppressEndedNotice:    true,
			SuppressCanceledNotice: true,
			IgnorePSPStale:         true,
		})
		if err != nil {
			return err
		}
		if outcome.Changed {
			return s.recordNotices(ctx, d, &models.NotificationEvent{CustomerID: sub.CustomerID, EventType: models.NotificationSubscriptionStarted, Data: models.NotificationData{SubscriptionID: billing.SubscriptionID(sub.ID)}})
		}
		return nil
	})
	if err != nil {
		return err
	}
	if unknown {
		return s.keepForSubscription(ctx, railSubID)
	}
	return nil
}

func (s *CCBillWebhookService) handleRefund(ctx context.Context) error {
	s.Log.InfoContext(ctx, "Processing CCBill refund notification", "eventType", s.Data.EventType)

	var data CCBillRefundEvent
	if err := json.Unmarshal(s.Data.EventBody, &data); err != nil {
		return err
	}

	pSubscriptionID := data.SubscriptionID
	refundAmountStr := data.Amount
	refundTransactionID := data.TransactionID
	refundReason := data.Reason
	currency, err := requireCCBillCurrency(data.CurrencyCode, "currencyCode")
	if err != nil {
		return err
	}
	refundAmountCents, err := parseCCBillPositiveAmountCents(currency, refundAmountStr, "refund amount", "amount")
	if err != nil {
		return err
	}
	reversalID, identified := ccbillRefundID(&data)
	amount, err := moneyutil.RailMinorToNative(currency, refundAmountCents)
	if err != nil {
		return err
	}
	o := ccbillNoticeReversal(payments.ReversalRefund, data.ClientSubacc, pSubscriptionID, data.Timestamp, currency, amount, refundAmountCents)
	bookingID := reversalID
	if o.hasDataLinkIdentity() {
		// The same receipt can close a reservation or arrive in the export.
		bookingID = o.receiptID()
	}

	unknown := false
	unknownCharge := false
	canonicalRefundRef := ccbillint.TransactionID(refundTransactionID)
	if err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := s.DB.NewWithPgxTx(tx)
		svc := payments.NewPaymentService(txdb, s.Clock)
		// A sale held for refund opened a subscription OpenRails never took:
		// its payment names it instead (ccbillint.SaleSubscriptionKey).
		sub, err := lockCCBillSubscription(ctx, txdb, pSubscriptionID)
		if err != nil && !db.IsNotFound(err) {
			return fmt.Errorf("lock refunded CCBill subscription: %w", err)
		}
		existing, err := svc.GetByPSPTransactionID(ctx, models.RailCCBill, reversalID)
		var original *gen.BillingPayment
		if identified && err == nil && existing.RefundedPaymentID != nil {
			original, err = svc.GetByID(ctx, *existing.RefundedPaymentID)
		} else if canonicalRefundRef != "" && (!identified || db.IsNotFound(err)) {
			original, err = svc.GetByPSPTransactionID(ctx, models.RailCCBill, canonicalRefundRef)
		}
		if err != nil && !db.IsNotFound(err) {
			return err
		}
		if db.IsNotFound(err) {
			original = nil
		}
		if identified && original == nil && (sub == nil || sub.CCBillSubacc() == "" || sub.CCBillSubacc() == o.subaccount) {
			// CCBill may name the refund rather than the sale: the refund an
			// operation sent on the subscription for this amount books it.
			if booked, err := BookCCBillRefundOfSubscription(ctx, txdb, s.Clock, o, bookingID); err != nil || booked {
				if err == nil && sub != nil {
					return o.clear(ctx, txdb, sub)
				}
				return err
			}
		}
		held := original != nil && original.SubscriptionID == nil && ccbillint.TransactionID(saleSubscription(original)) == ccbillint.TransactionID(pSubscriptionID)
		if sub == nil && !held {
			unknown = true
			return nil
		}
		unbooked := func(original *uuid.UUID, reason error) error {
			repair := incidents.LedgerRepair{
				Provider: "ccbill", Operation: "refund_reversal", TransactionID: refundTransactionID, OriginalPaymentID: original, Err: reason,
				Metadata: map[string]any{"rail_subscription_id": pSubscriptionID, "refund_amount_cents": refundAmountCents, "refund_reason": refundReason, "refund_timestamp": data.Timestamp},
			}
			if sub != nil {
				repair.CustomerID, repair.SubscriptionID = sub.CustomerID.String(), &sub.ID
			}
			if identified {
				repair.IdempotencyKey = "ccbill:" + db.PSPIDFromContext(ctx).String() + ":" + reversalID
			}
			return incidents.RecordLedgerRepair(ctx, txdb, s.now(), repair)
		}
		if !identified || o.at.IsZero() {
			return unbooked(nil, fmt.Errorf("CCBill refund has no timestamp to tell it from another refund of the transaction"))
		}
		if original == nil {
			if canonicalRefundRef != "" {
				unknownCharge = true
				return nil
			}
			// The notice does not prove which paid period was refunded. Never
			// substitute the latest charge: it may fund unrelated newer access.
			return unbooked(nil, fmt.Errorf("CCBill refund does not identify a recorded original payment"))
		}
		if (!held && !o.matchesCharge(sub, original)) || !payments.IsCharge(original) || original.Currency != currency {
			return unbooked(&original.ID, errCCBillReversalConflict)
		}
		if held {
			if subacc, _ := payments.MetadataOf(original)[ccbillint.SaleSubaccountKey].(string); subacc != "" && subacc != o.subaccount {
				return unbooked(&original.ID, errCCBillReversalConflict)
			}
		}
		if !held {
			receipts, err := o.receipts(ctx, txdb, sub)
			if err != nil {
				return err
			}
			matches := 0
			for _, receipt := range receipts {
				if receipt.RefundedPaymentID != nil && *receipt.RefundedPaymentID == original.ID {
					matches++
				} else if receipt.TransactionID == o.receiptID() || payments.MetadataOf(&receipt)["source"] == "ccbill_datalink_history" {
					return unbooked(&original.ID, errCCBillReversalConflict)
				}
			}
			if matches > 1 {
				return unbooked(&original.ID, errCCBillReversalConflict)
			}
			if matches == 1 {
				if len(receipts) == 1 {
					if err := o.clear(ctx, txdb, sub); err != nil {
						return err
					}
				}
				return ClearCCBillRefundRepair(ctx, txdb, original)
			}
		}
		// The refund OpenRails sent through DataLink is booked here, once.
		if booked, err := BookCCBillRefund(ctx, txdb, s.Clock, original, bookingID, amount); err != nil || booked {
			if err == nil && sub != nil {
				return o.clear(ctx, txdb, sub)
			}
			return err
		}
		metadata := map[string]any{ccbillint.SaleSubaccountKey: o.subaccount}
		if o.hasDataLinkIdentity() {
			metadata["ccbill_datalink_receipt"] = o.receiptID()
		}
		_, err = svc.RecordObservedRefund(ctx, original.ID, reversalID, amount, payments.ReversalRefund, o.at, metadata)
		if errors.Is(err, payments.ErrRefundExceedsPayment) {
			// More refunded than the named charge took: booking it would
			// overstate the refund, so a person places it.
			return unbooked(&original.ID, err)
		}
		if err != nil {
			return err
		}
		if sub != nil {
			if err := o.clear(ctx, txdb, sub); err != nil {
				return err
			}
		}
		return ClearCCBillRefundRepair(ctx, txdb, original)
	}); err != nil {
		return err
	}
	if unknown {
		// Its subscription may yet land (the sale's notice racing it): the
		// refund applies then; until then a person sees it kept.
		return s.keepForSubscription(ctx, pSubscriptionID)
	}
	if unknownCharge {
		// Its charge may yet land (a renewal notice racing it): the refund
		// applies once the charge is recorded.
		return s.keepForCharge(ctx, canonicalRefundRef)
	}
	return nil
}

// saleSubscription is the CCBill subscription a sale's payment names.
func saleSubscription(p *gen.BillingPayment) string {
	ref, _ := payments.MetadataOf(p)[ccbillint.SaleSubscriptionKey].(string)
	return strings.TrimSpace(ref)
}

func (s *CCBillWebhookService) handleVoid(ctx context.Context) error {
	s.Log.InfoContext(ctx, "Processing CCBill void notification", "eventType", s.Data.EventType)

	var data CCBillVoidEvent
	if err := json.Unmarshal(s.Data.EventBody, &data); err != nil {
		return err
	}

	pSubscriptionID := data.SubscriptionID
	voidAmountStr := data.Amount
	voidTransactionID := data.TransactionID
	currency, err := requireCCBillCurrency(data.CurrencyCode, "currencyCode")
	if err != nil {
		return err
	}
	voidAmountCents, err := parseCCBillPositiveAmountCents(currency, voidAmountStr, "void amount", "amount")
	if err != nil {
		return err
	}

	unknown := false
	unknownCharge := false
	canonicalVoidRef := ccbillint.TransactionID(voidTransactionID)
	if err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := s.DB.NewWithPgxTx(tx)
		repo := subscriptions.NewSubscriptionRepo(txdb)
		paymentService := payments.NewPaymentService(txdb, s.Clock)

		sub, err := lockCCBillSubscription(ctx, txdb, pSubscriptionID)
		if err != nil {
			if db.IsNotFound(err) {
				unknown = true
				return nil
			}
			return fmt.Errorf("failed to get subscription: %w", err)
		}

		s.Log.InfoContext(ctx, "Void event for existing subscription", "subscriptionID", sub.ID, "userID", sub.CustomerID.String(), "voidAmount", moneyutil.FormatRailMinor(voidAmountCents, currency), "voidTransactionID", voidTransactionID, "originalTransactionID", voidTransactionID)

		originalPayment, paymentErr := paymentService.GetByPSPTransactionID(ctx, models.RailCCBill, voidTransactionID)
		if paymentErr != nil && !db.IsNotFound(paymentErr) {
			return fmt.Errorf("lookup original payment for void: %w", paymentErr)
		}
		if originalPayment != nil {
			reversalID := payments.VoidTransactionID(voidTransactionID)
			if existingVoid, lookupErr := paymentService.GetByPSPTransactionID(ctx, models.RailCCBill, reversalID); lookupErr == nil && existingVoid != nil {
				s.Log.InfoContext(ctx, "Void reversal already recorded", "void_transaction_id", reversalID)
			} else if lookupErr != nil && !db.IsNotFound(lookupErr) {
				return fmt.Errorf("lookup existing void reversal: %w", lookupErr)
			} else {
				amount := int64(moneyutil.CentsToMicros(moneyutil.Cents(voidAmountCents)))
				if amount > originalPayment.Amount {
					amount = originalPayment.Amount
				}
				if _, refundErr := paymentService.Refund(ctx, originalPayment.ID, reversalID, int64(amount), payments.ReversalRefund); refundErr != nil {
					return fmt.Errorf("record void reversal: %w", refundErr)
				}
			}
			if originalPayment.SubscriptionID != nil {
				voided := sub
				if *originalPayment.SubscriptionID != sub.ID {
					if voided, err = repo.GetByIDForUpdate(ctx, *originalPayment.SubscriptionID); err != nil {
						return fmt.Errorf("lock voided subscription: %w", err)
					}
				}
				now := s.now().UTC()
				factAt, err := ccbillCancelFactTime(ctx, txdb.Gen(ctx), voided.MerchantID, voided.ID, now)
				if err != nil {
					return fmt.Errorf("cancel voided subscription %s: %w", voided.ID, err)
				}
				endReasonStr := string(models.EndReasonMerchant)
				imm := true
				cancelReason := ""
				if voided.Status != models.StatusEnded {
					cancelReason = "CCBill void processed"
				}
				if err := subscriptionlog.AppendFact(ctx, txdb.Gen(ctx), subscriptionlog.FactParams{
					MerchantID:     voided.MerchantID,
					SubscriptionID: voided.ID,
					FactType:       subscriptionlog.FactCancelRequested,
					EffectiveAt:    factAt,
					ObservedAt:     now,
					DedupeKey:      "ccbill_void:" + s.stableDedupeEventKey(),
					Source:         "system",
					EndReason:      &endReasonStr,
					Immediate:      &imm,
					Reason:         cancelReason,
					Payload: map[string]any{
						"reason":        endReasonStr,
						"immediate":     imm,
						"cancel_reason": cancelReason,
					},
				}); err != nil {
					return fmt.Errorf("cancel voided subscription %s: %w", voided.ID, err)
				}
				reprojectNow := now
				if factAt.After(reprojectNow) {
					reprojectNow = factAt
				}
				by := subscriptionlog.By(ctx, "cancel")
				by.CancelReason = cancelReason
				reprojectCtx := subscriptions.WithProviderRead(ctx, voided.PspID, reprojectNow)
				outcome, err := s.lifecycleIn(txdb).ReprojectAndSync(reprojectCtx, txdb, voided.ID, reprojectNow, subscriptions.ReprojectOptions{
					Attribution:            &by,
					SuppressEndedNotice:    true,
					SuppressCanceledNotice: true,
					IgnorePSPStale:         true,
				})
				if err != nil {
					return fmt.Errorf("cancel voided subscription %s: %w", voided.ID, err)
				}
				if outcome.Before.Status != models.StatusEnded && outcome.After.Status == models.StatusEnded {
					if err := s.recordNotices(ctx, txdb, ccbillEndedNotice(outcome.After, subscriptions.SubscriptionEndReasonRail)); err != nil {
						return err
					}
				}
				s.mirrorSchedule(ctx, txdb, outcome.After, reconcile.RemoteSubscription{
					RailSubscriptionID: strings.TrimSpace(pSubscriptionID),
					Status:             reconcile.SubscriptionStatusCanceled,
					RawStatus:          string(EventTypeVoid),
					CanceledAt:         &now,
					EndReason:          string(models.EndReasonMerchant),
				}, now)
			}
		} else if canonicalVoidRef != "" {
			unknownCharge = true
			return nil
		} else {
			s.Log.WarnContext(ctx, "Unable to resolve original payment for CCBill void", "void_transaction_id", voidTransactionID, "subscription_id", sub.ID)
			return fmt.Errorf("unable to resolve original payment for CCBill void transaction %q", voidTransactionID)
		}

		s.Log.InfoContext(ctx, "Processed void successfully", "subscriptionID", sub.ID, "userID", sub.CustomerID.String(), "voidAmount", moneyutil.FormatRailMinor(voidAmountCents, currency), "voidTransactionID", voidTransactionID)

		return nil
	}); err != nil {
		return err
	}
	if unknown {
		// The void may race NewSaleSuccess: it applies once the sale lands,
		// so the sale never grants access for a voided charge.
		return s.keepForSubscription(ctx, pSubscriptionID)
	}
	if unknownCharge {
		// The void may race a renewal notice: it applies once the charge lands.
		return s.keepForCharge(ctx, canonicalVoidRef)
	}
	return nil
}

// keepForSubscription keeps the event, which names a subscription OpenRails
// has no record of, until the subscription lands (keepEvent).
func (s *CCBillWebhookService) keepForSubscription(ctx context.Context, subscriptionID string) error {
	psp, err := db.RequirePSPID(ctx)
	if err != nil {
		return err
	}
	cause := blocks.SubscriptionUnknown(psp, rails.SubscriptionKey(string(models.RailCCBill), subscriptionID))
	body := webhooks.PickedFields(s.Data.EventBody, "transactionId", "subscriptionId", "clientAccnum", "clientSubacc", "timestamp", "amount", "currency", "currencyCode", "reason", "cardType", "source", "nextRenewalDate", "nextRetryDate", "renewalDate", "failureCode", "failureReason")
	return webhooks.KeepEvent(ctx, s.DB, cause, string(models.RailCCBill), string(s.Data.EventType), s.stableDedupeEventKey(), body, s.now())
}

// keepForCharge keeps the event, which names a charge OpenRails has no record
// of yet, until that charge is recorded.
func (s *CCBillWebhookService) keepForCharge(ctx context.Context, transactionID string) error {
	psp, err := db.RequirePSPID(ctx)
	if err != nil {
		return err
	}
	cause := blocks.ChargeUnknown(psp, ccbillint.TransactionID(transactionID))
	body := webhooks.PickedFields(s.Data.EventBody, "transactionId", "subscriptionId", "clientAccnum", "clientSubacc", "timestamp", "amount", "currency", "currencyCode", "reason", "cardType")
	return webhooks.KeepEvent(ctx, s.DB, cause, string(models.RailCCBill), string(s.Data.EventType), s.stableDedupeEventKey(), body, s.now())
}

func (s *CCBillWebhookService) handleChargeback(ctx context.Context) error {
	s.Log.WarnContext(ctx, "Processing CCBill chargeback notification - immediate termination required", "eventType", s.Data.EventType)

	var data CCBillChargebackEvent
	if err := json.Unmarshal(s.Data.EventBody, &data); err != nil {
		return err
	}

	pSubscriptionID := data.SubscriptionID
	chargebackAmountStr := data.Amount
	chargebackTransactionID := data.TransactionID
	chargebackReason := data.Reason
	currency, err := requireCCBillCurrency(data.CurrencyCode, "currencyCode")
	if err != nil {
		return err
	}
	chargebackAmountCents, err := parseCCBillPositiveAmountCents(currency, chargebackAmountStr, "chargeback amount", "amount")
	if err != nil {
		return err
	}
	amount, err := moneyutil.RailMinorToNative(currency, chargebackAmountCents)
	if err != nil {
		return err
	}
	o := ccbillNoticeReversal(payments.ReversalChargeback, data.ClientSubacc, data.SubscriptionID, data.Timestamp, currency, amount, chargebackAmountCents)
	var ledgerErr error
	var chargebackRepairAlert *incidents.LedgerRepair
	unknown := false
	unknownCharge := false
	canonicalChargeRef := ccbillint.TransactionID(chargebackTransactionID)

	if err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := db.NewWithPgxTx(s.Log, tx)
		paymentService := payments.NewPaymentService(txdb, s.Clock)

		sub, err := lockCCBillSubscription(ctx, txdb, pSubscriptionID)
		if err != nil {
			if db.IsNotFound(err) {
				unknown = true
				return nil
			}
			return fmt.Errorf("failed to get subscription: %w", err)
		}

		var originalPayment *gen.BillingPayment
		if canonicalChargeRef != "" {
			originalPayment, err = paymentService.GetByPSPTransactionID(ctx, models.RailCCBill, canonicalChargeRef)
			if err != nil && !db.IsNotFound(err) {
				return fmt.Errorf("lookup original payment for CCBill chargeback: %w", err)
			}
		}
		if originalPayment != nil && !o.matchesCharge(sub, originalPayment) {
			ledgerErr = errCCBillReversalConflict
		} else {
			c, serviceErr := s.recordCCBillChargeback(ctx, txdb, data, sub.CustomerID, originalPayment, amount, currency)
			switch {
			case errors.Is(serviceErr, errCCBillReversalConflict):
				ledgerErr = serviceErr
			case serviceErr != nil:
				return serviceErr
			case originalPayment != nil:
				ledgerErr = applyCCBillChargeback(ctx, txdb, s.Clock, sub, c, originalPayment, o)
				if ledgerErr != nil && !errors.Is(ledgerErr, payments.ErrRefundExceedsPayment) && !errors.Is(ledgerErr, errCCBillReversalConflict) {
					return ledgerErr
				}
				if _, err := incidents.Clear(ctx, txdb.Gen(ctx), sub.MerchantID, incidents.PullChargeAfterCancel, "payment:"+originalPayment.ID.String()); err != nil {
					return fmt.Errorf("clear charge-after-cancel for charged-back payment %s: %w", originalPayment.ID, err)
				}
			case canonicalChargeRef != "":
				unknownCharge = true
			default:
				ledgerErr = errors.New("CCBill chargeback does not identify an original charge")
			}
		}

		// A chargeback ends access now, even inside a paid period.
		now := s.now().UTC()
		factAt, err := ccbillCancelFactTime(ctx, txdb.Gen(ctx), sub.MerchantID, sub.ID, now)
		if err != nil {
			return fmt.Errorf("cancel charged-back subscription %s: %w", sub.ID, err)
		}
		endReasonStr := string(models.EndReasonChargeback)
		imm := true
		cancelReason := ""
		if sub.Status != models.StatusEnded {
			cancelReason = fmt.Sprintf("CHARGEBACK: %s", chargebackReason)
		}
		factRef := canonicalChargeRef
		if factRef == "" {
			factRef = "subscription:" + o.subscription
		}
		if err := subscriptionlog.AppendFact(ctx, txdb.Gen(ctx), subscriptionlog.FactParams{
			MerchantID:     sub.MerchantID,
			SubscriptionID: sub.ID,
			FactType:       subscriptionlog.FactCancelRequested,
			EffectiveAt:    factAt,
			ObservedAt:     now,
			DedupeKey:      "ccbill_chargeback:" + factRef,
			Source:         "system",
			EndReason:      &endReasonStr,
			Immediate:      &imm,
			Reason:         cancelReason,
			Payload: map[string]any{
				"reason":        endReasonStr,
				"immediate":     imm,
				"cancel_reason": cancelReason,
			},
		}); err != nil {
			return fmt.Errorf("cancel charged-back subscription %s: %w", sub.ID, err)
		}
		reprojectNow := now
		if factAt.After(reprojectNow) {
			reprojectNow = factAt
		}
		by := subscriptionlog.By(ctx, "cancel")
		by.CancelReason = cancelReason
		reprojectCtx := subscriptions.WithProviderRead(ctx, sub.PspID, reprojectNow)
		outcome, err := s.lifecycleIn(txdb).ReprojectAndSync(reprojectCtx, txdb, sub.ID, reprojectNow, subscriptions.ReprojectOptions{
			Attribution:            &by,
			SuppressEndedNotice:    true,
			SuppressCanceledNotice: true,
			IgnorePSPStale:         true,
		})
		if err != nil {
			return fmt.Errorf("cancel charged-back subscription %s: %w", sub.ID, err)
		}
		if outcome.Before.Status != models.StatusEnded && outcome.After.Status == models.StatusEnded {
			if err := s.recordNotices(ctx, txdb, ccbillEndedNotice(outcome.After, subscriptions.SubscriptionEndReasonChargeback)); err != nil {
				return err
			}
		}
		s.mirrorSchedule(ctx, txdb, outcome.After, reconcile.RemoteSubscription{
			RailSubscriptionID: strings.TrimSpace(pSubscriptionID),
			Status:             reconcile.SubscriptionStatusCanceled,
			RawStatus:          string(EventTypeChargeback),
			CanceledAt:         &now,
			EndReason:          string(models.EndReasonChargeback),
		}, now)
		if ledgerErr != nil {
			var originalPaymentID *uuid.UUID
			if originalPayment != nil {
				id := originalPayment.ID
				originalPaymentID = &id
			}
			subscriptionID := sub.ID
			chargebackRepairAlert = &incidents.LedgerRepair{
				Provider:          "ccbill",
				Operation:         "chargeback_reversal",
				TransactionID:     chargebackTransactionID,
				CustomerID:        sub.CustomerID.String(),
				OriginalPaymentID: originalPaymentID,
				SubscriptionID:    &subscriptionID,
				Err:               ledgerErr,
				Metadata: map[string]any{
					"rail_subscription_id":    pSubscriptionID,
					"chargeback_amount_cents": chargebackAmountCents,
					"chargeback_reason":       chargebackReason,
				},
			}
			if originalPayment == nil {
				psp, err := db.RequirePSPID(ctx)
				if err != nil {
					return err
				}
				ref := strings.TrimSpace(chargebackTransactionID)
				if ref == "" {
					ref = strings.TrimSpace(pSubscriptionID)
				}
				chargebackRepairAlert.Operation = "chargeback_unmatched"
				chargebackRepairAlert.IdempotencyKey = "ccbill:chargeback_unmatched:chargeback:" + ref + ":" + psp.String()
				chargebackRepairAlert.TransactionID = "chargeback:" + ref
				chargebackRepairAlert.Action = fmt.Sprintf("CCBill chargeback %s (%s, subscription %s) names no recorded charge that can hold it, so OpenRails books nothing for it and will not book it later; the subscription was canceled and its access ended; review the chargeback in CCBill (OpenRails has no command to attach a CCBill chargeback to a charge).", ref, moneyutil.FormatRailMinor(chargebackAmountCents, currency), pSubscriptionID)
			}
		}

		s.Log.WarnContext(ctx, "User account involved in chargeback - consider fraud review", "user_id", sub.CustomerID.String(), "chargeback_amount", moneyutil.FormatRailMinor(chargebackAmountCents, currency), "dispute_id", "unknown")

		s.Log.ErrorContext(ctx, "Processed chargeback - subscription terminated immediately", "subscriptionID", sub.ID, "userID", sub.CustomerID.String(), "chargebackAmount", moneyutil.FormatRailMinor(chargebackAmountCents, currency), "chargebackTransactionID", chargebackTransactionID, "chargebackReasonCode", "unknown", "disputeID", "unknown", "subscriptionTerminated", true, "fraudFlag", true)

		return nil
	}); err != nil {
		return err
	}
	if unknown {
		// The chargeback may race the sale webhook: it terminates the
		// subscription once the sale lands.
		s.Log.WarnContext(ctx, "Chargeback event for unknown subscription; kept until the sale lands", "rail_subscription_id", pSubscriptionID, "chargeback_amount", moneyutil.FormatRailMinor(chargebackAmountCents, currency))
		return s.keepForSubscription(ctx, pSubscriptionID)
	}
	if unknownCharge {
		// The chargeback may race its charge webhook: keep it as an orphan
		// until the named charge lands rather than booking against another charge.
		s.Log.WarnContext(ctx, "Chargeback event for unknown charge; kept until the charge lands", "rail_subscription_id", pSubscriptionID, "chargeback_transaction_id", canonicalChargeRef)
		return s.keepForCharge(ctx, canonicalChargeRef)
	}
	if chargebackRepairAlert != nil {
		if err := incidents.RecordLedgerRepair(ctx, s.DB, s.now(), *chargebackRepairAlert); err != nil {
			return fmt.Errorf("record CCBill chargeback ledger repair alert: %w", err)
		}
	}
	return nil
}

// recordCCBillChargeback records the chargeback with its reason and card
// network. CCBill reports no outcome.
// customer is the subscription's, recorded on a case no charge holds.
func (s *CCBillWebhookService) recordCCBillChargeback(ctx context.Context, d *db.DB, data CCBillChargebackEvent, customer uuid.UUID, original *gen.BillingPayment, amount int64, currency string) (disputes.Case, error) {
	psp, err := db.RequirePSPID(ctx)
	if err != nil {
		return disputes.Case{}, fmt.Errorf("record CCBill chargeback: %w", err)
	}
	ref := ccbillint.TransactionID(data.TransactionID)
	if ref == "" {
		ref = strings.TrimSpace(data.SubscriptionID)
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return disputes.Case{}, err
	}
	existing, err := d.Gen(ctx).GetDisputeForUpdate(ctx, gen.GetDisputeForUpdateParams{MerchantID: mid.UUID(), PspID: psp, ProviderRef: ref})
	if err != nil && !db.IsNotFound(err) {
		return disputes.Case{}, err
	}
	if err == nil && ((existing.Amount != nil && *existing.Amount != amount) ||
		(existing.Currency != nil && *existing.Currency != currency) ||
		(original != nil && existing.PaymentID != nil && *existing.PaymentID != original.ID)) {
		return disputes.Case{}, errCCBillReversalConflict
	}
	service := s.Disputes
	if service == nil {
		service = disputes.New(s.DB, s.Clock)
	}
	var network billing.CardNetwork
	if strings.TrimSpace(data.CardType) != "" {
		network = disputerules.Network(data.CardType)
	}
	var at time.Time
	if reported := ccbillEventPurchasedAt(data.Timestamp); reported != nil {
		at = *reported
	}
	return service.Record(ctx, d, disputes.Report{PSPID: psp, Rail: models.RailCCBill, ProviderRef: ref, Payment: original, Customer: &customer,
		Kind: billing.DisputeChargeback, Status: billing.DisputeUnreported, Network: network, DisputedAt: at,
		ProviderReason: data.Reason, Amount: amount, Currency: currency})
}

func (s *CCBillWebhookService) handleRenewalSuccess(ctx context.Context) error {
	s.Log.InfoContext(ctx, "Processing CCBill renewal success notification", "eventType", s.Data.EventType)

	var data CCBillRenewalSuccessEvent
	if err := json.Unmarshal(s.Data.EventBody, &data); err != nil {
		return err
	}

	process := func(ctx context.Context) error {
		return wrapCCBillWebhookErrorForRetry(s.handleRenewalSuccessInternal(ctx, &data))
	}

	if s.DeduplicationService != nil && strings.TrimSpace(data.TransactionID) != "" {
		return s.DeduplicationService.ProcessWebhook(
			ctx,
			data.TransactionID,
			string(s.Data.EventType),
			models.RailCCBill.EventSource(),
			process,
		)
	}

	return process(ctx)
}

// handleRenewalSuccessInternal applies a CCBill rebill under the row lock. A
// charge is never dropped: one that cannot renew (a terminal row, or a period
// already paid) is recorded without renewal, and on a terminal row it goes to
// refund review.
func (s *CCBillWebhookService) handleRenewalSuccessInternal(ctx context.Context, data *CCBillRenewalSuccessEvent) error {
	railSubID := data.SubscriptionID
	transactionID := strings.TrimSpace(data.TransactionID)
	if transactionID == "" {
		return webhooks.NewBillingError(webhooks.ErrorTypeValidation, "missing required field: transactionId", map[string]interface{}{"field": "transactionId"}, nil)
	}
	currencyValue, err := requireCCBillCurrency(data.BilledCurrencyCode, "billedCurrencyCode")
	if err != nil {
		return err
	}
	billedAmountCents, err := parseCCBillPositiveAmountCents(currencyValue, data.BilledAmount, "billedAmount", "billedAmount")
	if err != nil {
		return err
	}
	announced, err := parseCCBillDateUsingTimestamp(data.NextRenewalDate)
	if err != nil {
		return fmt.Errorf("failed to parse nextRenewalDate '%s': %w", data.NextRenewalDate, err)
	}

	var blocked error
	var sub *models.Subscription
	err = s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := db.NewWithPgxTx(s.Log, tx)
		var err error
		if sub, err = subscriptions.NewSubscriptionRepo(d).GetByPSPSubscriptionIDForUpdate(ctx, string(models.RailCCBill), railSubID); err != nil {
			return fmt.Errorf("failed to get subscription for renewal: %w", err)
		}
		at := ccbillEventPurchasedAt(data.Timestamp)
		if at == nil || announced == nil {
			return errors.New("CCBill renewal requires its actual receipt time and next billing boundary")
		}
		amount, err := moneyutil.RailMinorToNative(currencyValue, billedAmountCents)
		if err != nil {
			return err
		}
		// What the renewal states of an unknown price, or of a schedule
		// none was accepted for, is applied before it is billed.
		if terms, ok := ccbillRenewalTerms(data, transactionID, currencyValue, *at); ok {
			changed, err := reconcile.ApplyCCBillRenewal(ctx, d, sub, terms, s.now())
			if err != nil {
				return err
			}
			if changed {
				if sub, err = subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, sub.ID); err != nil {
					return err
				}
			}
		}
		// The callback names its own next date, and the charge's when it
		// states its renewal date.
		chargeDay, _ := ccbillint.ParseDate(data.RenewalDate)
		bill, err := observed.ScheduleBill(ctx, d, sub, observed.ScheduleReceipt{TransactionID: transactionID, Amount: amount,
			Currency: currencyValue, OccurredAt: *at, NextBillingAt: *announced, Approved: true, Announced: true, ChargeDay: chargeDay})
		if err != nil {
			return err
		}
		bill.Payment = &gen.BillingPayment{CustomerID: sub.CustomerID, SubscriptionID: &sub.ID, PspID: &sub.PspID, Rail: new(string(models.RailCCBill)),
			TransactionID: transactionID, Amount: amount, Currency: currencyValue, OccurredAt: *at, CreatedAt: s.now()}
		payments.SetCard(bill.Payment, models.ParseCard(data.CardType, data.Last4, ""))
		bill.Settled, bill.SettlementSource = true, "cash"
		// CCBill signs nothing: its announced date is the paid-through only
		// within the verified cycle plus grace.
		periodEnd := announced.UTC()
		if limit := bill.PeriodEnd.Add(ccbillGraceCap); periodEnd.After(limit) {
			s.Log.WarnContext(ctx, "CCBill announced a period end beyond the verified cycle; bounded", "subscription_id", sub.ID, "announced", periodEnd, "bounded", limit)
			periodEnd = limit
		}
		params := &subscriptions.RenewMembershipParams{ProviderBill: &bill,
			Rail: models.RailCCBill, RailSubscriptionID: railSubID, CurrentPeriodStartsAt: &bill.PeriodStart, CurrentPeriodEndsAt: &periodEnd,
			TransactionID: transactionID, Amount: amount, AmountProvided: true, Currency: currencyValue, PurchasedAt: at}
		priorToCancel := false
		if sub.Status == models.StatusEnded || sub.CancelAtPeriodEnd {
			cancelAt := sub.CanceledAt
			if cancelAt == nil {
				cancelAt = sub.EndedAt
			}
			if cancelAt != nil && at.Before(*cancelAt) {
				priorToCancel = true
			}
		}
		reactivated := false
		if !priorToCancel {
			reactivated, err = memberReactivated(ctx, d, sub)
			if err != nil {
				return err
			}
			params.AllowTerminalReactivation = reactivated
			if _, terminal := subscriptions.TerminalCancelReason(sub); terminal && !reactivated {
				blocked = subscriptions.ErrTerminalTransitionBlocked
			}
		}
		// A payment of the rebill no attempt records came from a read, which
		// listed it under this subscription before its callback: the
		// callback's first attempt is listed then. A redelivered callback
		// finds its own attempt and stamps nothing.
		q := d.Gen(ctx)
		rail := string(models.RailCCBill)
		prior, err := q.GetPaymentByPSPTransactionID(ctx, gen.GetPaymentByPSPTransactionIDParams{MerchantID: sub.MerchantID, PspID: &sub.PspID, Channel: "rail", Rail: &rail, TransactionID: transactionID})
		if err != nil && !db.IsNotFound(err) {
			return err
		}
		read := err == nil && prior.SubscriptionID != nil && *prior.SubscriptionID == sub.ID
		inserted, err := payments.InsertAttempt(ctx, q, payments.Attempt{MerchantID: sub.MerchantID, CustomerID: sub.CustomerID, PSPID: sub.PspID, Rail: rail, Kind: payments.AttemptKindRebill, Owner: payments.OwnerProvider, ProviderSchedule: true, ObservedVia: "webhook", Approved: true, TransactionID: transactionID, Amount: bill.Total, Currency: bill.Currency, At: *at, SubscriptionID: &sub.ID, Renewal: &payments.RenewalAttempt{SubscriptionID: sub.ID, DueAt: bill.PeriodStart}, InvoiceID: nil})
		if err != nil {
			return err
		}
		if read && inserted {
			key := transactionID
			if err := q.StampListedRebills(ctx, gen.StampListedRebillsParams{MerchantID: sub.MerchantID, PspID: sub.PspID, Keys: []string{key},
				Listings: []string{key + ":" + rails.SubscriptionKey(rail, railSubID)}, ListedAt: prior.CreatedAt}); err != nil {
				return err
			}
		}
		if priorToCancel {
			// An earlier renewal arriving after a later cancellation records
			// its bill and payment without erasing the cancellation or reviving
			// the subscription past it.
			_, err = observed.Record(ctx, d, bill, s.now())
			return err
		}
		rs := reconcile.RemoteSubscription{
			RailSubscriptionID: strings.TrimSpace(railSubID),
			Status:             reconcile.SubscriptionStatusActive,
			RawStatus:          string(EventTypeRenewalSuccess),
			AmountCents:        int64(billedAmountCents),
			Currency:           currencyValue,
			LastBilledAt:       at,
			NextBillingAt:      announced,
		}
		if terms, ok := ccbillRenewalTerms(data, transactionID, currencyValue, *at); ok && terms.CycleDays > 0 {
			rs.IntervalDays = terms.CycleDays
		}
		s.mirrorSchedule(ctx, d, sub, rs, s.now())
		return s.lifecycleIn(d).RenewMembership(ctx, params)

	})
	if err != nil {
		if holdErr := incidents.RecordLedgerRepair(ctx, s.DB, s.now(), incidents.LedgerRepair{Provider: string(models.RailCCBill),
			Operation: "provider_bill_unresolved", TransactionID: transactionID, Err: err,
			Action:   fmt.Sprintf("CCBill renewal %s on subscription %s could not be booked: %v. CCBill redelivers the notice, which books it once the cause is fixed. `openrails provider-refresh --merchant NAME` books it only while the PSP's refresh watermark (psp_sync_state) is still before the rebill: a refresh reads forward from its watermark and never reads an earlier rebill again. Otherwise, or if this incident stays open, escalate it to engineering.", transactionID, railSubID, err),
			Metadata: map[string]any{"rail_subscription_id": railSubID, "next_renewal_date": data.NextRenewalDate}}); holdErr != nil {
			return holdErr
		}
		return err
	}
	if blocked == nil {
		return nil
	}
	var chargedBack bool
	if err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := db.NewWithPgxTx(s.Log, tx)
		q := d.Gen(ctx)
		if disp, err := q.GetDisputeForUpdate(ctx, gen.GetDisputeForUpdateParams{MerchantID: sub.MerchantID, PspID: sub.PspID, ProviderRef: ccbillint.TransactionID(transactionID)}); err == nil && disp.Kind == string(billing.DisputeChargeback) {
			chargedBack = true
			return nil
		} else if err != nil && !db.IsNotFound(err) {
			return err
		}
		rail := string(models.RailCCBill)
		payment, err := q.GetPaymentByPSPTransactionID(ctx, gen.GetPaymentByPSPTransactionIDParams{MerchantID: sub.MerchantID, PspID: &sub.PspID, Channel: string(models.ChannelRail), Rail: &rail, TransactionID: transactionID})
		if db.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		decides, err := q.PaymentDisputeDecides(ctx, gen.PaymentDisputeDecidesParams{MerchantID: sub.MerchantID, PaymentID: payment.ID})
		if err != nil {
			return err
		}
		chargedBack = decides
		return nil
	}); err != nil {
		return err
	}
	if chargedBack {
		s.Log.InfoContext(ctx, "CCBill RenewalSuccess arrived for a charge already under chargeback; skipping refund review", "rail_subscription_id", railSubID, "transaction_id", transactionID)
		return nil
	}
	s.Log.WarnContext(ctx, "CCBill RenewalSuccess on a canceled subscription; charge recorded for refund review", logx.Err(blocked), "rail_subscription_id", railSubID, "transaction_id", transactionID)
	if err := incidents.RecordLedgerRepair(ctx, s.DB, s.now(), incidents.LedgerRepair{
		Provider: string(models.RailCCBill), Operation: "terminal_blocked_renewal_success", TransactionID: transactionID,
		Action:     fmt.Sprintf("CCBill charged canceled membership %s again (transaction %s); the cancel stands and the charge grants nothing. OpenRails cannot refund at CCBill: refund the charge in CCBill's admin, then dismiss its pull.charge.after_cancel incident saying why.", billing.SubscriptionID(sub.ID), transactionID),
		CustomerID: sub.CustomerID.String(), SubscriptionID: &sub.ID, Err: blocked,
		Metadata: map[string]any{"rail_subscription_id": railSubID, "amount_cents": billedAmountCents, "currency": currencyValue, "event_type": string(s.Data.EventType)},
	}); err != nil {
		return fmt.Errorf("record terminal-blocked CCBill renewal success repair alert: %w", err)
	}
	// The cancel stands: the charge's refund is a person's, and a member's
	// schedule is stopped at CCBill.
	return s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := db.NewWithPgxTx(s.Log, tx)
		locked, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, sub.ID)
		if err != nil {
			return err
		}
		if err := reconcile.RaiseRefundAfterCancel(ctx, d, locked, transactionID, s.now()); err != nil {
			return err
		}
		return reconcile.StopMemberCanceled(ctx, d, locked, s.now())
	})
}

// ccbillRenewalTerms is what a RenewalSuccess states of the terms it billed:
// its billed amount and currency, and its cycle from its renewal date to the
// next. CCBill names the zone of neither its timestamp nor its dates, so its
// renewal date may fall a day either side of the charge's UTC day; without
// one, the charge's UTC day stands in for it and the cycle may be a day off.
// False when its dates name no whole cycle.
func ccbillRenewalTerms(data *CCBillRenewalSuccessEvent, transactionID, currency string, at time.Time) (reconcile.CCBillTerms, bool) {
	renewed, inferred := at.UTC().Truncate(24*time.Hour), true
	if strings.TrimSpace(data.RenewalDate) != "" {
		day, err := ccbillint.ParseDate(data.RenewalDate)
		if err != nil || day.Sub(renewed).Abs() > 24*time.Hour {
			return reconcile.CCBillTerms{}, false
		}
		renewed, inferred = day, false
	}
	next, err := ccbillint.ParseDate(data.NextRenewalDate)
	if err != nil || !next.After(renewed) || next.Sub(renewed)%(24*time.Hour) != 0 {
		return reconcile.CCBillTerms{}, false
	}
	return reconcile.CCBillTerms{Source: reconcile.CCBillRenewal, TransactionID: transactionID, At: at, Amount: strings.TrimSpace(data.BilledAmount), Currency: currency,
		CycleDays: int(next.Sub(renewed) / (24 * time.Hour)), RenewedOn: renewed, NextOn: next, DayInferred: inferred}, true
}

// memberReactivated reports a member's own canceled membership that its
// member reactivated at CCBill after its paid time ran out (the open
// reactivation incident): CCBill's next rebill restores it, as the member
// asked. The incident resolves with that rebill.
func memberReactivated(ctx context.Context, d *db.DB, sub *models.Subscription) (bool, error) {
	if (sub.Status != models.StatusEnded && !sub.CancelAtPeriodEnd) || sub.EndReason == nil || *sub.EndReason != models.EndReasonUser {
		return false, nil
	}
	// An open item of it is the open incident; clearing it resolves that.
	n, err := incidents.ClearSubject(ctx, d.Gen(ctx), sub.MerchantID, incidents.ProviderUnapplied, ccbillReactivationUnapplied, "subscription:"+sub.ID.String())
	return err == nil && n > 0, err
}

// handleRenewalFailure mirrors a declined CCBill rebill. CCBill owns its
// retries, so the row only moves to past_due, never further, and only for the
// period still unpaid; a decline of a paid period or on a canceled row changes
// nothing.
func (s *CCBillWebhookService) handleRenewalFailure(ctx context.Context) error {
	var data CCBillRenewalFailureEvent
	if err := json.Unmarshal(s.Data.EventBody, &data); err != nil {
		return err
	}
	railSubID, transactionID := data.SubscriptionID, strings.TrimSpace(data.TransactionID)
	nextRetryAt, err := parseCCBillDateUsingTimestamp(data.NextRetryDate)
	if err != nil {
		return fmt.Errorf("failed to parse nextRetryDate '%s': %w", data.NextRetryDate, err)
	}
	renewalAt, err := parseCCBillDateUsingTimestamp(data.RenewalDate)
	if err != nil {
		return fmt.Errorf("failed to parse renewalDate '%s': %w", data.RenewalDate, err)
	}

	unknown := false
	err = s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := db.NewWithPgxTx(s.Log, tx)
		sub, err := lockCCBillSubscription(ctx, d, railSubID)
		if err != nil {
			if db.IsNotFound(err) {
				unknown = true
				return nil
			}
			return fmt.Errorf("subscription not found: %w", err)
		}
		now := s.now().UTC()
		at := ccbillEventPurchasedAt(data.Timestamp)
		if at == nil {
			return errors.New("CCBill decline requires its actual receipt time")
		}
		receipt := observed.ScheduleReceipt{TransactionID: transactionID, OccurredAt: *at}
		if renewalAt != nil {
			receipt.DueAt = *renewalAt
		}
		answer := decline.Evidence{Code: strings.TrimSpace(data.FailureCode), Text: strings.TrimSpace(data.FailureReason)}
		bill, err := observed.ScheduleBill(ctx, d, sub, receipt)
		if paid := (*observed.CyclePaidError)(nil); errors.As(err, &paid) {
			// Delivered after the retry that paid its cycle: it bills
			// nothing and is still that renewal's attempt.
			due := paid.Due
			if due.IsZero() {
				due = ccbillDeclinedPeriod(sub, renewalAt)
			}
			s.Log.InfoContext(ctx, "CCBill RenewalFailure of a period already paid changes nothing", "subscription_id", sub.ID, "renewal_date", data.RenewalDate)
			return s.recordCCBillDecline(ctx, d, sub, due, nil, transactionID, *at, answer)
		}
		if err != nil {
			return err
		}
		placed, err := observed.Record(ctx, d, bill, now)
		if err != nil {
			return err
		}
		if err := s.recordCCBillDecline(ctx, d, sub, bill.PeriodStart, &placed.Invoice.ID, transactionID, *at, answer); err != nil {
			return err
		}
		// The paid-through is CCBill's day boundary; the declined bill's due
		// day on or after it is the unpaid period.
		period := ccbillDeclinedPeriod(sub, &bill.PeriodStart)
		unpaid := sub.Status.Live() && !sub.CancelAtPeriodEnd && sub.CurrentPeriodEndsAt != nil && period.Equal(sub.CurrentPeriodEndsAt.UTC())
		if !unpaid {
			s.Log.InfoContext(ctx, "CCBill RenewalFailure changes nothing: the period is paid or the membership ended", "subscription_id", sub.ID, "status", sub.Status, "renewal_date", data.RenewalDate)
			return nil
		}
		s.mirrorSchedule(ctx, d, sub, reconcile.RemoteSubscription{
			RailSubscriptionID: strings.TrimSpace(railSubID),
			Status:             reconcile.SubscriptionStatusPastDue,
			RawStatus:          string(EventTypeRenewalFailure),
			NextBillingAt:      nextRetryAt,
		}, now)
		by := subscriptionlog.By(ctx, "renewal_declined")
		reprojectCtx := subscriptions.WithProviderRead(ctx, sub.PspID, now)
		outcome, err := s.lifecycleIn(d).ReprojectAndSync(reprojectCtx, d, sub.ID, now, subscriptions.ReprojectOptions{
			Attribution:            &by,
			SuppressEndedNotice:    true,
			SuppressCanceledNotice: true,
			IgnorePSPStale:         true,
		})
		if err != nil {
			return err
		}
		if outcome.After.Status != models.StatusPastDue {
			s.Log.InfoContext(ctx, "CCBill RenewalFailure changes nothing: the period is paid or the membership ended", "subscription_id", sub.ID, "status", outcome.After.Status, "renewal_date", data.RenewalDate)
			return nil
		}
		// CCBill's announced retry is informational and runs at CCBill:
		// OpenRails stores no schedule it does not run, and tells the
		// customer the date in the notice.
		retry := capCCBillRetryAt(nextRetryAt, outcome.After.CurrentPeriodEndsAt)
		return s.recordNotices(ctx, d, ccbillPaymentFailedNotice(outcome.After, models.NotificationData{
			Rail:               billing.RailCCBill,
			RailSubscriptionID: railSubID,
			TransactionID:      transactionID,
			FailureCode:        data.FailureCode,
			FailureReason:      data.FailureReason,
			NextAttemptAt:      retry,
		}))
	})
	if err != nil {
		return err
	}
	if unknown {
		return s.keepForSubscription(ctx, railSubID)
	}
	return nil
}

// ccbillDeclinedPeriod is the period a CCBill decline is for. CCBill dates its
// renewals by day, so a renewal date on or after the paid-through day is the
// unpaid period; an earlier one is for a period already paid.
func ccbillDeclinedPeriod(sub *models.Subscription, renewalAt *time.Time) time.Time {
	if sub.CurrentPeriodEndsAt == nil {
		return time.Time{}
	}
	paidThrough := sub.CurrentPeriodEndsAt.UTC()
	if renewalAt != nil && renewalAt.Before(paidThrough.Truncate(24*time.Hour)) {
		return renewalAt.UTC()
	}
	return paidThrough
}

// recordCCBillDecline records CCBill's declined rebill as the attempt of the
// renewal due at due (none when zero), the cycle's start as an approved
// rebill's is, naming the cycle invoice it was placed on, if any. Each answer is an attempt, once
// per transaction. CCBill's RenewalFailure states no amount or currency: the
// attempt's stay unknown, and its renewal bills its terms.
func (s *CCBillWebhookService) recordCCBillDecline(ctx context.Context, d *db.DB, sub *models.Subscription, due time.Time, invoice *uuid.UUID, transactionID string, at time.Time, answer decline.Evidence) error {
	a := payments.Attempt{
		MerchantID: sub.MerchantID, CustomerID: sub.CustomerID, PSPID: sub.PspID, Rail: string(models.RailCCBill),
		Kind: payments.AttemptKindRebill, Owner: payments.OwnerOf(sub.CollectionPolicy), ProviderSchedule: true, ObservedVia: "webhook",
		Answer: answer, TransactionID: strings.TrimSpace(transactionID), At: at, SubscriptionID: &sub.ID, PaymentMethodID: sub.PaymentMethodID,
		InvoiceID: invoice,
	}
	if !due.IsZero() {
		a.Renewal = &payments.RenewalAttempt{SubscriptionID: sub.ID, DueAt: due}
	}
	return payments.RecordAttempt(ctx, d.Gen(ctx), a)
}

// handleCancel mirrors CCBill ending its schedule. A cancel CCBill states was
// a failed rebill ends access now: CCBill could not collect. One CCBill dates
// before the paid time ran out is the member's, its paid period kept: no
// rebill was due. Any other is of unknown reason, never voluntary: CCBill
// documents no member reason, so none is read as one. CCBill already stopped
// billing, so no remote cancel is queued. A cancel CCBill dates before a
// charge OpenRails already holds is stale (CCBill retried it late): it is
// answered and changes nothing. One dated before a reactivation or resume
// OpenRails recorded is held: the row is unverified, keeping access, until
// CCBill's status read decides.
func (s *CCBillWebhookService) handleCancel(ctx context.Context) error {
	var data CCBillCancellationEvent
	if err := json.Unmarshal(s.Data.EventBody, &data); err != nil {
		return err
	}
	if data.SubscriptionID == "" {
		return fmt.Errorf("missing required field: subscriptionId")
	}
	now := s.now().UTC()
	canceled := now
	dated := false
	if at := ccbillEventPurchasedAt(data.Timestamp); at != nil && !at.After(now) {
		canceled, dated = at.UTC(), true
	}
	// Not a confirmed death: CCBill can reactivate it (UserReactivation) or
	// bill it again (RenewalSuccess).
	endedNoticeReason := subscriptions.SubscriptionEndReasonRail
	failed := ccbillFailedRebill(data.Source, data.Reason)
	if failed {
		endedNoticeReason = subscriptions.SubscriptionEndReasonExpired
	}
	unknown := false
	if err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := db.NewWithPgxTx(s.Log, tx)
		sub, err := lockCCBillSubscription(ctx, d, data.SubscriptionID)
		if err != nil {
			if db.IsNotFound(err) {
				unknown = true
				return nil
			}
			return fmt.Errorf("failed to get subscription: %w", err)
		}
		cancelReason := models.EndReasonUnknown
		immediate := false
		switch {
		case failed:
			cancelReason = models.EndReasonDunningExhausted
			immediate = true
		case sub.CurrentPeriodEndsAt != nil && ccbillDay(canceled).Before(ccbillDay(*sub.CurrentPeriodEndsAt)):
			cancelReason = models.EndReasonUser
		}
		needsPostCancelRefundCheck := false
		if dated {
			newerCharge, disputed, err := s.ccbillNewerThan(ctx, d, sub, canceled)
			if err != nil {
				return err
			}
			if newerCharge != nil {
				var previousPeriodEnd *time.Time
				if newerCharge.InvoiceID != nil {
					if inv, ierr := d.Gen(ctx).GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: sub.MerchantID, ID: *newerCharge.InvoiceID}); ierr == nil && inv.PeriodStartsAt != nil {
						t := inv.PeriodStartsAt.UTC()
						previousPeriodEnd = &t
					}
				}
				if previousPeriodEnd == nil && sub.CurrentPeriodStartsAt != nil {
					t := sub.CurrentPeriodStartsAt.UTC()
					previousPeriodEnd = &t
				}
				if !failed && previousPeriodEnd != nil && ccbillDay(canceled).Before(ccbillDay(*previousPeriodEnd)) {
					// The member canceled before the period boundary of a renewal
					// that landed first: apply the member cancel and raise refund
					// review for the post-cancel charge so Renewal->Cancel
					// converges with Cancel->Renewal.
					cancelReason = models.EndReasonUser
					immediate = false
					needsPostCancelRefundCheck = true
				} else {
					s.Log.WarnContext(ctx, "Ignoring a CCBill cancellation dated before a charge CCBill dates after it", "subscription_id", sub.ID, "canceled_at", canceled, "status", sub.Status)
					return nil
				}
			}
			if disputed && !sub.CancelAtPeriodEnd {
				// Our record and CCBill's date are on different clocks: CCBill's
				// own status read decides, the row unverified until then. What
				// the notice said is kept for the end that read confirms.
				queued, err := subscriptionlog.QueueVerification(ctx, d.Gen(ctx), sub.MerchantID, sub.ID, sub.PspID, now)
				if err != nil {
					return err
				}
				if !queued {
					return nil
				}
				s.Log.WarnContext(ctx, "Holding a CCBill cancellation dated before a reactivation; CCBill's status read decides", "subscription_id", sub.ID, "canceled_at", canceled, "status", sub.Status)
				endReasonStr := string(cancelReason)
				if err := subscriptionlog.AppendFact(ctx, d.Gen(ctx), subscriptionlog.FactParams{
					MerchantID:     sub.MerchantID,
					SubscriptionID: sub.ID,
					FactType:       subscriptionlog.FactNoticeDisputed,
					EffectiveAt:    now,
					ObservedAt:     now,
					DedupeKey:      "ccbill_notice_disputed:" + s.stableDedupeEventKey(),
					Source:         "provider",
					EndReason:      &endReasonStr,
					Reason:         data.Reason,
					Payload: map[string]any{
						"end_reason": endReasonStr,
						"reason":     data.Reason,
					},
				}); err != nil {
					return err
				}
				disputedCtx := subscriptionlog.WithHeldNotice(subscriptions.WithProviderRead(ctx, sub.PspID, now), subscriptionlog.HeldNotice{EndReason: endReasonStr, Reason: data.Reason})
				by := subscriptionlog.By(disputedCtx, "notice_disputed")
				outcome, err := s.lifecycleIn(d).ReprojectAndSync(disputedCtx, d, sub.ID, now, subscriptions.ReprojectOptions{
					Attribution:            &by,
					SuppressEndedNotice:    true,
					SuppressCanceledNotice: true,
					IgnorePSPStale:         true,
				})
				if err != nil {
					return err
				}
				if !outcome.Changed {
					if err := ccbillRecordNoticeDisputedChange(ctx, d.Gen(ctx), outcome.After, endReasonStr, data.Reason, now, by); err != nil {
						return err
					}
				}
				return nil
			}
		}
		factAt, err := ccbillCancelFactTime(ctx, d.Gen(ctx), sub.MerchantID, sub.ID, now)
		if err != nil {
			return err
		}
		endReasonStr := string(cancelReason)
		detailReason := ""
		if sub.Status != models.StatusEnded && !sub.CancelAtPeriodEnd {
			detailReason = data.Reason
		}
		payload := map[string]any{
			"reason":        endReasonStr,
			"immediate":     immediate,
			"cancel_reason": detailReason,
		}
		if dated {
			payload["canceled_at"] = canceled.UTC()
		}
		if err := subscriptionlog.AppendFact(ctx, d.Gen(ctx), subscriptionlog.FactParams{
			MerchantID:     sub.MerchantID,
			SubscriptionID: sub.ID,
			FactType:       subscriptionlog.FactCancelRequested,
			EffectiveAt:    factAt,
			ObservedAt:     now,
			DedupeKey:      "ccbill_cancel:" + s.stableDedupeEventKey(),
			Source:         "provider",
			EndReason:      &endReasonStr,
			Immediate:      &immediate,
			Reason:         detailReason,
			Payload:        payload,
		}); err != nil {
			return err
		}
		reprojectNow := now
		if factAt.After(reprojectNow) {
			reprojectNow = factAt
		}
		by := subscriptionlog.By(ctx, "cancel")
		by.CancelReason = detailReason
		reprojectCtx := subscriptions.WithProviderRead(ctx, sub.PspID, reprojectNow)
		outcome, err := s.lifecycleIn(d).ReprojectAndSync(reprojectCtx, d, sub.ID, reprojectNow, subscriptions.ReprojectOptions{
			Attribution:            &by,
			SuppressEndedNotice:    true,
			SuppressCanceledNotice: true,
			IgnorePSPStale:         true,
		})
		if err != nil {
			return err
		}
		if outcome.Before.Status != models.StatusEnded && outcome.After.Status == models.StatusEnded {
			if err := s.recordNotices(ctx, d, ccbillEndedNotice(outcome.After, endedNoticeReason)); err != nil {
				return err
			}
		}
		s.mirrorSchedule(ctx, d, outcome.After, reconcile.RemoteSubscription{
			RailSubscriptionID: strings.TrimSpace(data.SubscriptionID),
			Status:             reconcile.SubscriptionStatusCanceled,
			RawStatus:          string(EventTypeCancellation),
			CanceledAt:         &canceled,
			EndReason:          endReasonStr,
		}, now)
		if needsPostCancelRefundCheck {
			return reconcile.RaiseRefundsAfterCancel(ctx, d, outcome.After, now, nil)
		}
		return nil
	}); err != nil {
		return err
	}
	if unknown {
		return s.keepForSubscription(ctx, data.SubscriptionID)
	}
	return nil
}

// ccbillReactivated is the change-log decision of a CCBill UserReactivation
// that found its membership live; one that found it canceled is its resume.
const ccbillReactivated = "ccbill_reactivation"

// ccbillNewerThan reports what OpenRails holds of sub newer than a cancel
// CCBill dates at. newerCharge: the latest charge CCBill dates after at, both
// on CCBill's clock. disputed: a reactivation or resume recorded after at, on
// OpenRails' clock, which CCBill's undeclared zone makes no proof.
func (s *CCBillWebhookService) ccbillNewerThan(ctx context.Context, d *db.DB, sub *models.Subscription, at time.Time) (newerCharge *gen.BillingPayment, disputed bool, err error) {
	q := d.Gen(ctx)
	charge, err := q.GetLatestChargeBySubscriptionID(ctx, gen.GetLatestChargeBySubscriptionIDParams{MerchantID: sub.MerchantID, SubscriptionID: &sub.ID})
	switch {
	case err == nil && charge.OccurredAt.After(at):
		return &charge, false, nil
	case err != nil && !db.IsNotFound(err):
		return nil, false, fmt.Errorf("read latest CCBill charge of %s: %w", sub.ID, err)
	}
	disputed, err = q.SubscriptionDecidedAfter(ctx, gen.SubscriptionDecidedAfterParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID, Decisions: []string{ccbillReactivated, "resume"}, After: at})
	if err != nil {
		return nil, false, fmt.Errorf("read reactivation of %s: %w", sub.ID, err)
	}
	return nil, disputed, nil
}

// ccbillFailedRebill reports a cancellation CCBill states was a failed rebill:
// its failedRB source, or the Failed Rebill reason CCBill's cancellation
// report names.
func ccbillFailedRebill(source, reason string) bool {
	return strings.TrimSpace(source) == "failedRB" || strings.EqualFold(strings.TrimSpace(reason), "Failed Rebill")
}

// ccbillDay is t's day in CCBill's dates.
func ccbillDay(t time.Time) time.Time { return t.UTC().Truncate(24 * time.Hour) }

// handleExpiration mirrors CCBill expiring a membership. Under the row lock, a
// period a renewal already extended cannot expire; a renewal that lands after
// the expiry restores it through RenewalSuccess. An expiry names no cause: its
// reason is unknown unless an earlier cancel decided it, and its notice is
// access_ended.
func (s *CCBillWebhookService) handleExpiration(ctx context.Context) error {
	var data CCBillExpirationEvent
	if err := json.Unmarshal(s.Data.EventBody, &data); err != nil {
		return err
	}
	now := s.now().UTC()
	return s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := db.NewWithPgxTx(s.Log, tx)
		sub, err := lockCCBillSubscription(ctx, d, data.SubscriptionID)
		if err != nil {
			if db.IsNotFound(err) {
				s.Log.WarnContext(ctx, "CCBill notice names a subscription OpenRails does not hold; answered without effect", "eventType", s.Data.EventType, "rail_subscription_id", data.SubscriptionID)
				return nil
			}
			return fmt.Errorf("failed to get subscription: %w", err)
		}
		if sub.CurrentPeriodEndsAt != nil && sub.CurrentPeriodEndsAt.After(now) {
			s.Log.WarnContext(ctx, "Ignoring CCBill expiration inside a paid period", "subscription_id", sub.ID, "current_period_ends_at", sub.CurrentPeriodEndsAt)
			return nil
		}
		factAt, err := ccbillCancelFactTime(ctx, d.Gen(ctx), sub.MerchantID, sub.ID, now)
		if err != nil {
			return err
		}
		endReasonStr := string(models.EndReasonUnknown)
		imm := false
		if err := subscriptionlog.AppendFact(ctx, d.Gen(ctx), subscriptionlog.FactParams{
			MerchantID:     sub.MerchantID,
			SubscriptionID: sub.ID,
			FactType:       subscriptionlog.FactCancelRequested,
			EffectiveAt:    factAt,
			ObservedAt:     now,
			DedupeKey:      "ccbill_expiration:" + s.stableDedupeEventKey(),
			Source:         "provider",
			EndReason:      &endReasonStr,
			Immediate:      &imm,
			Payload: map[string]any{
				"reason":    endReasonStr,
				"immediate": imm,
			},
		}); err != nil {
			return err
		}
		reprojectNow := now
		if factAt.After(reprojectNow) {
			reprojectNow = factAt
		}
		by := subscriptionlog.By(ctx, "cancel")
		reprojectCtx := subscriptions.WithProviderRead(ctx, sub.PspID, reprojectNow)
		outcome, err := s.lifecycleIn(d).ReprojectAndSync(reprojectCtx, d, sub.ID, reprojectNow, subscriptions.ReprojectOptions{
			Attribution:            &by,
			SuppressEndedNotice:    true,
			SuppressCanceledNotice: true,
			IgnorePSPStale:         true,
		})
		if err != nil {
			return err
		}
		if outcome.Before.Status != models.StatusEnded && outcome.After.Status == models.StatusEnded {
			if err := s.recordNotices(ctx, d, ccbillEndedNotice(outcome.After, subscriptions.SubscriptionEndReasonAccessEnded)); err != nil {
				return err
			}
		}
		s.mirrorSchedule(ctx, d, outcome.After, reconcile.RemoteSubscription{
			RailSubscriptionID: strings.TrimSpace(data.SubscriptionID),
			Status:             reconcile.SubscriptionStatusCanceled,
			RawStatus:          string(EventTypeExpiration),
			CanceledAt:         &now,
			EndReason:          string(models.EndReasonDunningExhausted),
		}, now)
		return nil
	})
}
