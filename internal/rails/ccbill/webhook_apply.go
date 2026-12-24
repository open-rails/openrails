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
	"github.com/open-rails/openrails/internal/modules/disputes"
	"github.com/open-rails/openrails/internal/rails"

	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/checkout"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	identitydir "github.com/open-rails/openrails/internal/identity"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/subscriptionlog"

	"github.com/google/uuid"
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

type ccbillCancelMirrorParams struct {
	Sub               *models.Subscription
	RailSubID         string
	Now               time.Time
	DedupeKey         string
	Source            string
	EndReason         models.EndReason
	Immediate         bool
	CancelReason      string
	IncludeReasonKey  bool
	CanceledAtPayload *time.Time
	MirrorCanceledAt  *time.Time
	RawStatus         string
	EndedNoticeReason subscriptions.SubscriptionEndReason
	ErrPrefix         string
}

func (s *CCBillWebhookService) cancelAndMirrorSubscription(ctx context.Context, d *db.DB, p ccbillCancelMirrorParams) (subscriptions.ReprojectOutcome, error) {
	wrap := func(err error) error {
		if p.ErrPrefix != "" {
			return fmt.Errorf("%s: %w", p.ErrPrefix, err)
		}
		return err
	}
	factAt, err := ccbillCancelFactTime(ctx, d.Gen(ctx), p.Sub.MerchantID, p.Sub.ID, p.Now)
	if err != nil {
		return subscriptions.ReprojectOutcome{}, wrap(err)
	}
	endReasonStr := string(p.EndReason)
	payload := map[string]any{
		"reason":    endReasonStr,
		"immediate": p.Immediate,
	}
	if p.IncludeReasonKey {
		payload["cancel_reason"] = p.CancelReason
	}
	if p.CanceledAtPayload != nil {
		payload["canceled_at"] = p.CanceledAtPayload.UTC()
	}
	if !p.Immediate && p.Sub.CurrentPeriodEndsAt != nil && p.Sub.CurrentPeriodEndsAt.After(p.Now) {
		// Keep the paid boundary when a later roster observation supersedes the live one.
		payload["provider_paid_through"] = p.Sub.CurrentPeriodEndsAt.UTC()
	}
	if err := subscriptionlog.AppendFact(ctx, d.Gen(ctx), subscriptionlog.FactParams{
		MerchantID:     p.Sub.MerchantID,
		SubscriptionID: p.Sub.ID,
		FactType:       subscriptionlog.FactCancelRequested,
		EffectiveAt:    factAt,
		ObservedAt:     p.Now,
		DedupeKey:      p.DedupeKey,
		Source:         p.Source,
		EndReason:      &endReasonStr,
		Immediate:      &p.Immediate,
		Reason:         p.CancelReason,
		Payload:        payload,
	}); err != nil {
		return subscriptions.ReprojectOutcome{}, wrap(err)
	}
	reprojectNow := p.Now
	if factAt.After(reprojectNow) {
		reprojectNow = factAt
	}
	by := subscriptionlog.By(ctx, "cancel")
	by.CancelReason = p.CancelReason
	reprojectCtx := subscriptions.WithProviderRead(ctx, p.Sub.PspID, reprojectNow)
	outcome, err := s.lifecycleIn(d).ReprojectAndSync(reprojectCtx, d, p.Sub.ID, reprojectNow, subscriptions.ReprojectOptions{
		Attribution:            &by,
		SuppressEndedNotice:    true,
		SuppressCanceledNotice: true,
		IgnorePSPStale:         true,
	})
	if err != nil {
		return subscriptions.ReprojectOutcome{}, wrap(err)
	}
	if outcome.Before.Status != models.StatusEnded && outcome.After.Status == models.StatusEnded {
		if err := s.recordNotices(ctx, d, ccbillEndedNotice(outcome.After, p.EndedNoticeReason)); err != nil {
			return subscriptions.ReprojectOutcome{}, err
		}
	}
	mirrorCanceledAt := p.MirrorCanceledAt
	if mirrorCanceledAt == nil {
		mirrorCanceledAt = &p.Now
	}
	var paidThrough *time.Time
	if outcome.After.CancelAtPeriodEnd {
		paidThrough = outcome.After.CurrentPeriodEndsAt
	}
	s.mirrorSchedule(ctx, d, outcome.After, reconcile.RemoteSubscription{
		RailSubscriptionID: strings.TrimSpace(p.RailSubID),
		Status:             reconcile.SubscriptionStatusCanceled,
		RawStatus:          p.RawStatus,
		CanceledAt:         mirrorCanceledAt,
		EndReason:          endReasonStr,
		NextBillingAt:      paidThrough,
	}, reprojectNow)
	return outcome, nil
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
	if err := moneyutil.ValidateCurrency(normalized); err != nil {
		return "", webhooks.NewBillingError(
			webhooks.ErrorTypeValidation,
			"invalid currency code",
			map[string]interface{}{"field": fieldName, "value": normalized},
			err,
		)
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
		case webhooks.ErrorTypeValidation, webhooks.ErrorTypeDuplicate, webhooks.ErrorTypeStatusChange:
			return true
		case webhooks.ErrorTypeAmount, webhooks.ErrorTypeBusinessLogic, webhooks.ErrorTypeDatabase, webhooks.ErrorTypeNotFound:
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
		strings.Contains(msg, "failed to parse nextrenewaldate") {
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
