package nmi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/disputerules"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/modules/disputes"

	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/logx"

	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/timeutil"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/merchant"
)

type NMIWebhookService struct {
	DB                           *db.DB
	Clock                        clockwork.Clock
	PriceService                 *catalog.PriceService
	ProductService               *catalog.ProductService
	Data                         NMIWebhookEvent
	Rail                         string
	SubscriptionRepo             *subscriptions.SubscriptionRepo
	PaymentService               *payments.PaymentService
	DeduplicationService         *webhooks.DeduplicationService
	SubscriptionLifecycleService *subscriptions.SubscriptionLifecycleService
	// NMIResolver arms the account's NMI client for the reads a notice needs
	// (a refund's original sale).
	NMIResolver NMIClientResolver
	// ConvergeEnqueuer: subscription-state events are wake-up signals; the
	// handler marks the subscription dirty and the coalesced River job fetches
	// provider truth and converges it.
	ConvergeEnqueuer webhooks.SubscriptionConvergeEnqueuer
	// Disputes records each chargeback; nil records with no alerts.
	Disputes *disputes.Service
	Log      *slog.Logger
}

func (s *NMIWebhookService) disputes() *disputes.Service {
	if s.Disputes != nil {
		return s.Disputes
	}
	return disputes.New(s.DB, s.Clock)
}

// recordNMIChargeback records one batch entry under its case reference
// (cb.ID), matched to its charge or not, with its reason code and text. NMI
// reports no outcome.
func (s *NMIWebhookService) recordNMIChargeback(ctx context.Context, rail string, cb NMIChargebackEntry, match *nmiChargebackMatch, reasonCode, reasonText string) (*disputes.Case, error) {
	if s.DB == nil {
		return nil, nil
	}
	psp, err := db.RequirePSPID(ctx)
	if err != nil {
		return nil, fmt.Errorf("record NMI chargeback: %w", err)
	}
	report := disputes.Report{PSPID: psp, Rail: models.Rail(rail), ProviderRef: cb.ID.Trimmed(), Kind: billing.DisputeChargeback, Status: billing.DisputeUnreported,
		ReasonCode: reasonCode, ProviderReason: reasonText}
	var original *gen.BillingPayment
	if match != nil {
		if s.PaymentService == nil {
			return nil, errors.New("payment service unavailable for NMI chargeback")
		}
		if original, err = s.PaymentService.GetByID(ctx, match.PaymentID); err != nil {
			return nil, fmt.Errorf("load NMI charged-back payment: %w", err)
		}
		report.Payment, report.Amount, report.Currency = original, match.Chargeback, match.Currency
	} else {
		report.Network = disputerules.Network(nmiint.CardBrandFromMaskedPAN(cb.CCNumber))
	}
	rec, err := s.disputes().Record(ctx, s.DB, report)
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

// now returns the current time from the service's clock, or time.Now() if no clock is set.
func (s *NMIWebhookService) now() time.Time { return timeutil.FirstClock(s.Clock).Now() }

func (s *NMIWebhookService) normalizedRail() (string, error) {
	rail := strings.TrimSpace(strings.ToLower(s.Rail))
	if rail == "" {
		return "", errors.New("nmi webhook rail is required")
	}
	return rail, nil
}

const (
	// Subscription lifecycle events
	EventTypeNMIAddSubscription    NMIWebhookEventType = "recurring.subscription.add"
	EventTypeNMIUpdateSubscription NMIWebhookEventType = "recurring.subscription.update"
	EventTypeNMIDeleteSubscription NMIWebhookEventType = "recurring.subscription.delete"

	// Transaction events - sales
	EventTypeNMITransactionSuccess NMIWebhookEventType = "transaction.sale.success"
	EventTypeNMITransactionFailure NMIWebhookEventType = "transaction.sale.failure"
	EventTypeNMITransactionUnknown NMIWebhookEventType = "transaction.sale.unknown"

	// Transaction events - refunds
	EventTypeNMIRefundSuccess NMIWebhookEventType = "transaction.refund.success"
	EventTypeNMIRefundFailure NMIWebhookEventType = "transaction.refund.failure"

	// Transaction events - voids
	EventTypeNMIVoidSuccess NMIWebhookEventType = "transaction.void.success"
	EventTypeNMIVoidFailure NMIWebhookEventType = "transaction.void.failure"

	// Automatic Card Updater (ACU) events
	EventTypeNMIACUUpdated         NMIWebhookEventType = "acu.summary.automaticallyupdated"
	EventTypeNMIACUContactCustomer NMIWebhookEventType = "acu.summary.contactcustomer"
	EventTypeNMIACUClosedAccount   NMIWebhookEventType = "acu.summary.closedaccount"

	// Chargeback events
	EventTypeNMIChargebackComplete NMIWebhookEventType = "chargeback.batch.complete"
)

func (s *NMIWebhookService) parseRecurringEventBody() (*NMIRecurringEventBody, error) {
	var body NMIRecurringEventBody
	if err := json.Unmarshal(s.Data.EventBody, &body); err != nil {
		return nil, fmt.Errorf("failed to parse recurring event body: %w", err)
	}
	return &body, nil
}

func (s *NMIWebhookService) parseTransactionEventBody() (*NMITransactionEventBody, error) {
	var body NMITransactionEventBody
	if err := json.Unmarshal(s.Data.EventBody, &body); err != nil {
		return nil, fmt.Errorf("failed to parse transaction event body: %w", err)
	}
	return &body, nil
}

func (s *NMIWebhookService) parseACUEventBody() (*NMIACUEventBody, error) {
	var body NMIACUEventBody
	if err := json.Unmarshal(s.Data.EventBody, &body); err != nil {
		return nil, fmt.Errorf("failed to parse ACU event body: %w", err)
	}
	return &body, nil
}

func (s *NMIWebhookService) parseChargebackBatchEventBody() (*NMIChargebackBatchEventBody, error) {
	var body NMIChargebackBatchEventBody
	if err := json.Unmarshal(s.Data.EventBody, &body); err != nil {
		return nil, fmt.Errorf("failed to parse chargeback batch event body: %w", err)
	}
	return &body, nil
}

// nmiEventDate is the date a transaction event's action names. dated=false
// when it names none: a recurring or account-updater wake-up, whose effect is
// a read of NMI's own record, or a chargeback batch, whose entries are dated
// by their sales and arrive months after them; each entry is booked once, by
// its case reference (nmiChargebackRefs), in the permanent ledger, so a
// replayed batch finds it booked.
func nmiEventDate(body json.RawMessage) (time.Time, bool) {
	type action struct {
		Date string `json:"date"`
	}
	var dates struct {
		Action      *action `json:"action"`
		Transaction *struct {
			Action *action `json:"action"`
		} `json:"transaction"`
	}
	if json.Unmarshal(body, &dates) != nil {
		return time.Time{}, false
	}
	var named []action
	if dates.Action != nil {
		named = append(named, *dates.Action)
	}
	if dates.Transaction != nil && dates.Transaction.Action != nil {
		named = append(named, *dates.Transaction.Action)
	}
	var newest time.Time
	for _, a := range named {
		at, err := timeutil.ParseFirstUTC(a.Date, "20060102150405", time.RFC3339, "2006-01-02 15:04:05", "2006-01-02")
		if err == nil && at.After(newest) {
			newest = at
		}
	}
	return newest, !newest.IsZero()
}

func transactionSubscriptionID(body *NMITransactionEventBody) string {
	if body == nil {
		return ""
	}

	candidates := []string{}
	if body.Subscription != nil {
		candidates = append(candidates, body.Subscription.SubscriptionID.Trimmed())
	}
	if body.TransactionDetail != nil && body.TransactionDetail.Subscription != nil && !body.TransactionDetail.Subscription.SubscriptionID.IsEmpty() {
		candidates = append(candidates, body.TransactionDetail.Subscription.SubscriptionID.Trimmed())
	}
	candidates = append(candidates, body.OrderID.Trimmed())
	if body.TransactionDetail != nil {
		candidates = append(candidates, body.TransactionDetail.OrderID.Trimmed())
	}
	candidates = append(candidates, body.PONumber.Trimmed())
	if body.TransactionDetail != nil {
		candidates = append(candidates, body.TransactionDetail.PONumber.Trimmed())
	}

	for _, candidate := range candidates {
		if strings.TrimSpace(candidate) != "" {
			return strings.TrimSpace(candidate)
		}
	}

	return ""
}

func transactionAmountCandidates(body *NMITransactionEventBody) []string {
	if body == nil {
		return nil
	}
	candidates := []string{body.Amount.Trimmed()}
	if body.TransactionDetail != nil {
		candidates = append(candidates, body.TransactionDetail.Amount.Trimmed())
	}
	if body.Action != nil {
		candidates = append(candidates, body.Action.Amount.Trimmed())
	}
	if body.TransactionDetail != nil && body.TransactionDetail.Action != nil {
		candidates = append(candidates, body.TransactionDetail.Action.Amount.Trimmed())
	}
	return candidates
}

func getOriginalTransactionID(body *NMITransactionEventBody) string {
	if body == nil || body.TransactionDetail == nil {
		return ""
	}
	return strings.TrimSpace(body.TransactionDetail.TransactionID.Trimmed())
}

// transactionCurrency is the currency the event names, if any.
func transactionCurrency(body *NMITransactionEventBody) string {
	if body == nil {
		return ""
	}
	if currency := body.Currency.Trimmed(); currency != "" {
		return currency
	}
	if body.TransactionDetail != nil {
		return body.TransactionDetail.Currency.Trimmed()
	}
	return ""
}

// transactionAmount reads the first parseable amount candidate as rail minor
// units of currency.
func transactionAmount(body *NMITransactionEventBody, currency string) (moneyutil.Cents, error) {
	if body == nil {
		return 0, fmt.Errorf("transaction body is nil")
	}
	var firstErr error
	for _, raw := range transactionAmountCandidates(body) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		amount, err := moneyutil.DecimalToRailMinor(currency, raw)
		if err == nil {
			return amount, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	if firstErr != nil {
		return 0, firstErr
	}
	return 0, fmt.Errorf("amount not provided")
}

func (s *NMIWebhookService) HandleNMIWebhook(ctx context.Context) error {
	if s.DeduplicationService != nil {
		return s.DeduplicationService.ProcessWebhook(
			ctx,
			s.Data.EventID,
			s.Data.EventType,
			models.Rail(s.Rail).EventSource(),
			s.handleWebhook,
		)
	}

	return s.handleWebhook(ctx)
}

func (s *NMIWebhookService) handleWebhook(ctx context.Context) error {
	switch s.Data.EventType {
	// Subscription-state events are wake-up signals: parse only the dirty
	// subscription's identity and enqueue fetch-and-converge. Fetched provider
	// truth (query.php + v5 GET), never the payload, decides the transition.
	case EventTypeNMIAddSubscription, EventTypeNMIUpdateSubscription, EventTypeNMIDeleteSubscription:
		return s.markDirtyFromRecurringEvent(ctx)
	case EventTypeNMITransactionSuccess, EventTypeNMITransactionFailure, EventTypeNMITransactionUnknown:
		return s.markDirtyFromTransactionEvent(ctx)

	case EventTypeNMIRefundSuccess:
		return s.handleRefundSuccess(ctx)
	case EventTypeNMIRefundFailure:
		return s.handleRefundFailure(ctx)

	case EventTypeNMIVoidSuccess:
		return s.handleVoidSuccess(ctx)
	case EventTypeNMIVoidFailure:
		return s.handleVoidFailure(ctx)

	case EventTypeNMIACUUpdated, EventTypeNMIACUContactCustomer, EventTypeNMIACUClosedAccount:
		return s.handleACUEvent(ctx)

	case EventTypeNMIChargebackComplete:
		return s.handleChargebackComplete(ctx)

	default:
		s.Log.WarnContext(ctx, "Unsupported NMI webhook event type", "rail", s.Rail, "event_type", s.Data.EventType)
		return webhooks.MarkWebhookErrorNonRetryable(fmt.Errorf("unsupported event type: %s", s.Data.EventType))
	}
}

// markDirtyFromRecurringEvent parses only the subscription id from a
// recurring.subscription.* event and enqueues fetch-and-converge.
func (s *NMIWebhookService) markDirtyFromRecurringEvent(ctx context.Context) error {
	body, err := s.parseRecurringEventBody()
	if err != nil {
		return err
	}
	nmiSubID := body.SubscriptionID.Trimmed()
	if nmiSubID == "" {
		// Redelivery resends the same bytes; a payload with no identity can
		// never converge — terminal.
		return webhooks.MarkWebhookErrorNonRetryable(webhooks.NewBillingError(webhooks.ErrorTypeValidation, "Missing subscription ID", map[string]interface{}{
			"event_type": s.Data.EventType,
		}, nil))
	}
	if s.Data.EventType == EventTypeNMIDeleteSubscription && s.DB != nil {
		if mid, merr := merchant.Require(ctx); merr == nil {
			if pspID := db.PSPIDFromContext(ctx); pspID != uuid.Nil {
				q := s.DB.Gen(ctx)
				if sub, serr := q.GetSubscriptionByPSPSubID(ctx, gen.GetSubscriptionByPSPSubIDParams{
					MerchantID: mid.UUID(), PspID: pspID, Rail: string(models.RailNMI), RailSubscriptionID: nmiSubID,
				}); serr == nil {
					if active, aerr := q.HasActiveNMIScheduleTakeover(ctx, gen.HasActiveNMIScheduleTakeoverParams{
						MerchantID: mid.UUID(), SubscriptionID: sub.ID,
					}); aerr == nil && active {
						s.Log.InfoContext(ctx, "NMI recurring.subscription.delete suppressed while nmi_schedule_takeover is active",
							"subscription_id", sub.ID, "rail_subscription_id", nmiSubID)
						return nil
					}
				}
			}
		}
	}
	return webhooks.MarkSubscriptionDirty(ctx, s.Log, s.ConvergeEnqueuer, s.Rail, nmiSubID, s.Data.EventType, 0)
}

// markDirtyFromTransactionEvent parses only the subscription/order reference
// from a transaction.sale.* event and enqueues fetch-and-converge. Events
// without any reference (one-off sales) carry no subscription state — the
// purchase path owns those.
func (s *NMIWebhookService) markDirtyFromTransactionEvent(ctx context.Context) error {
	body, err := s.parseTransactionEventBody()
	if err != nil {
		return err
	}
	reference := transactionSubscriptionID(body)
	if reference == "" {
		return webhooks.MarkWebhookErrorNonRetryable(webhooks.NewBillingError(webhooks.ErrorTypeValidation, "Missing subscription reference", map[string]interface{}{
			"event_type": s.Data.EventType,
		}, nil))
	}
	return webhooks.MarkSubscriptionDirty(ctx, s.Log, s.ConvergeEnqueuer, s.Rail, reference, s.Data.EventType, 0)
}

type nmiChargebackMatch struct {
	PaymentID            uuid.UUID
	PaymentTransactionID string
	SubscriptionID       uuid.UUID
	RailSubscriptionID   string
	UserID               string
	Amount               int64
	Chargeback           int64 // the chargeback's amount in the charge's currency
	Currency             string
	PurchasedAt          time.Time
	CardLast4            string
}

func (s *NMIWebhookService) nmiChargebackMatchFromPayment(ctx context.Context, payment *gen.BillingPayment, chargeback int64) (*nmiChargebackMatch, error) {
	match := &nmiChargebackMatch{
		PaymentID: payment.ID, PaymentTransactionID: payment.TransactionID,
		UserID: payment.CustomerID.String(), Amount: payment.Amount, Currency: payment.Currency, PurchasedAt: payment.OccurredAt,
		Chargeback: chargeback,
	}
	if payment.CardLast4 != nil {
		match.CardLast4 = *payment.CardLast4
	}
	if payment.SubscriptionID != nil {
		sub, err := s.SubscriptionRepo.GetByID(ctx, *payment.SubscriptionID)
		if err != nil {
			return nil, fmt.Errorf("load payment subscription: %w", err)
		}
		match.SubscriptionID, match.RailSubscriptionID = sub.ID, sub.RailSubscriptionID
	}
	return match, nil
}

func normalizeNMIChargebackLast4(raw string) string {
	digits := strings.Builder{}
	for _, r := range raw {
		if unicode.IsDigit(r) {
			digits.WriteRune(r)
		}
	}
	value := digits.String()
	if len(value) < 4 {
		return ""
	}
	return value[len(value)-4:]
}

// nmiChargebackReadings is every positive reading of a chargeback amount in a
// registered fiat currency, as native units. The batch names no currency, so
// the charge it matches decides: 500.00 is $500 or ¥500, never 50 000 yen.
func nmiChargebackReadings(raw string) (currencies []string, amounts []int64) {
	for _, code := range moneyutil.CurrencyCodes() {
		if moneyutil.RequireFiatCurrency(code) != nil {
			continue
		}
		minor, err := moneyutil.DecimalToRailMinor(code, raw)
		if err != nil || minor <= 0 {
			continue
		}
		native, err := moneyutil.RailMinorToNative(code, minor)
		if err != nil {
			continue
		}
		currencies, amounts = append(currencies, code), append(amounts, native)
	}
	return currencies, amounts
}

func nmiChargebackAmount(raw, currency string) (int64, bool) {
	currencies, amounts := nmiChargebackReadings(raw)
	if i := slices.Index(currencies, currency); i >= 0 {
		return amounts[i], true
	}
	return 0, false
}

func parseNMIChargebackDate(raw string) (time.Time, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}, false
	}
	return parseNMIDate(trimmed)
}

func parseNMIDate(raw string) (time.Time, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}, false
	}
	layouts := []string{
		"2006-01-02",
		"2006/01/02",
		"20060102",
		"1/2/2006",
		"01/02/2006",
		"1-2-2006",
		"01-02-2006",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05Z07:00",
		time.RFC3339,
	}
	if ts, err := timeutil.ParseFirstUTC(trimmed, layouts...); err == nil {
		return ts.UTC(), true
	}
	return time.Time{}, false
}

func splitNMIChargebackReason(rawReason, rawReasonCode string) (string, string) {
	reasonCode := strings.TrimSpace(rawReasonCode)
	reason := strings.TrimSpace(rawReason)

	if reasonCode == "" {
		if idx := strings.Index(reason, ":"); idx > 0 {
			candidate := strings.TrimSpace(reason[:idx])
			allDigits := candidate != ""
			for _, r := range candidate {
				if !unicode.IsDigit(r) {
					allDigits = false
					break
				}
			}
			if allDigits {
				reasonCode = candidate
				reason = strings.TrimSpace(reason[idx+1:])
			}
		}
	}

	return reasonCode, reason
}

func (s *NMIWebhookService) reconcileNMIChargebackEntry(ctx context.Context, rail string, cb NMIChargebackEntry) (*nmiChargebackMatch, map[string]interface{}, error) {
	meta := map[string]interface{}{
		"reconciliation_status": "unmatched",
	}
	if s == nil || s.DB == nil {
		meta["reconciliation_error"] = "database unavailable"
		return nil, meta, nil
	}

	if txnID := cb.TransactionID.Trimmed(); txnID != "" {
		meta["transaction_id"] = txnID
		if s.PaymentService != nil {
			payment, err := s.PaymentService.GetByPSPTransactionID(ctx, models.Rail(rail), txnID)
			if err != nil {
				if db.IsNotFound(err) {
					return nil, meta, nil
				}
				return nil, meta, fmt.Errorf("lookup NMI chargeback payment %s: %w", txnID, err)
			}
			if !payments.IsCharge(payment) {
				meta["reconciliation_status"] = "insufficient_identifiers"
				return nil, meta, nil
			}
			amount, ok := nmiChargebackAmount(cb.Amount, payment.Currency)
			if !ok {
				meta["reconciliation_status"] = "insufficient_identifiers"
				return nil, meta, nil
			}
			match, err := s.nmiChargebackMatchFromPayment(ctx, payment, amount)
			if err != nil {
				return nil, meta, err
			}
			meta["reconciliation_status"] = "matched"
			meta["matched_payment_id"] = match.PaymentID.String()
			meta["matched_transaction_id"] = match.PaymentTransactionID
			meta["matched_subscription_id"] = match.SubscriptionID.String()
			meta["matched_rail_subscription_id"] = match.RailSubscriptionID
			meta["matched_user_id"] = match.UserID
			meta["matched_payment_purchased_at"] = match.PurchasedAt.Format(time.RFC3339)
			meta["matched_amount"] = moneyutil.FormatAmount(match.Amount, match.Currency)
			if strings.TrimSpace(match.CardLast4) != "" {
				meta["matched_card_last4"] = strings.TrimSpace(match.CardLast4)
			}
			return match, meta, nil
		}
	}

	last4 := normalizeNMIChargebackLast4(cb.CCNumber)
	if last4 != "" {
		meta["cc_last4_normalized"] = last4
	}

	currencies, amounts := nmiChargebackReadings(cb.Amount)
	if len(amounts) == 0 {
		meta["amount_parse_error"] = fmt.Sprintf("%q is not a positive amount in any registered currency", cb.Amount)
	}

	targetTs, dateParsed := parseNMIChargebackDate(cb.Date)
	if dateParsed {
		meta["chargeback_date_parsed"] = targetTs.Format(time.RFC3339)
	} else {
		meta["chargeback_date_parse_error"] = cb.Date
	}
	if len(amounts) == 0 || last4 == "" || !dateParsed {
		meta["reconciliation_status"] = "insufficient_identifiers"
		return nil, meta, nil
	}

	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, meta, err
	}
	pspID, err := db.RequirePSPID(ctx)
	if err != nil {
		return nil, meta, err
	}
	rows, err := s.DB.Gen(ctx).MatchChargebackPayments(ctx, gen.MatchChargebackPaymentsParams{MerchantID: mid.UUID(), PspID: pspID,
		Rail:       string(rail),
		Currencies: currencies,
		Amounts:    amounts,
		Last4:      last4,
		FromAt:     targetTs.Add(-7 * 24 * time.Hour),
		ToAt:       targetTs.Add(7 * 24 * time.Hour),
		DayStart:   targetTs,
		DayEnd:     targetTs.Add(24 * time.Hour),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, meta, nil
		}
		return nil, meta, err
	}
	if len(rows) == 0 {
		return nil, meta, nil
	}
	r := rows[0]
	// A sole candidate matches. Among one customer's several identical
	// charges, nearness is no evidence of which one the cardholder disputed:
	// the unreversed charge matches only when it is the one candidate inside
	// the chargeback's own day, or when every candidate is one subscription's
	// charge, whose chargeback ends that subscription whichever it is.
	matched := r.Candidates == 1 ||
		(r.CustomerCandidates == r.Candidates && r.Unreversed && (r.OneSubscription || (r.SameDay == 1 && r.DayDistance == 0)))
	if !matched {
		meta["reconciliation_status"] = "ambiguous"
		meta["candidate_count"] = r.Candidates
		return nil, meta, nil
	}
	match := &nmiChargebackMatch{
		PaymentID:            r.PaymentID,
		PaymentTransactionID: r.PaymentTransactionID,
		RailSubscriptionID:   r.RailSubscriptionID,
		UserID:               r.UserID,
		Amount:               r.Amount,
		Chargeback:           amounts[slices.Index(currencies, r.Currency)],
		Currency:             r.Currency,
		PurchasedAt:          r.OccurredAt,
		CardLast4:            r.CardLast4,
	}
	if r.SubscriptionID != nil {
		match.SubscriptionID = *r.SubscriptionID
	}

	meta["reconciliation_status"] = "matched"
	meta["matched_payment_id"] = match.PaymentID.String()
	meta["matched_transaction_id"] = match.PaymentTransactionID
	meta["matched_subscription_id"] = match.SubscriptionID.String()
	meta["matched_rail_subscription_id"] = match.RailSubscriptionID
	meta["matched_user_id"] = match.UserID
	meta["matched_payment_purchased_at"] = match.PurchasedAt.Format(time.RFC3339)
	meta["matched_amount"] = moneyutil.FormatAmount(match.Amount, match.Currency)
	if strings.TrimSpace(match.CardLast4) != "" {
		meta["matched_card_last4"] = strings.TrimSpace(match.CardLast4)
	}

	return match, meta, nil
}

// unreadableChargebackBatch records a chargeback batch OpenRails cannot read
// as an event the ledger could not book, then answers it done: a redelivery
// reads the same. Until the record lands the delivery is retried.
func (s *NMIWebhookService) unreadableChargebackBatch(ctx context.Context, rail string, parseErr error) error {
	batch := strings.TrimSpace(s.Data.EventID)
	key := ""
	if batch != "" {
		key = rail + ":chargeback_batch:" + batch
	}
	if err := incidents.RecordLedgerRepair(ctx, s.DB, s.now(), incidents.LedgerRepair{
		Provider: rail, Operation: "chargeback_batch", IdempotencyKey: key, Err: parseErr,
		Metadata: map[string]any{"batch_id": batch, "event_type": s.Data.EventType},
	}); err != nil {
		return fmt.Errorf("record unreadable NMI chargeback batch: %w", err)
	}
	s.Log.ErrorContext(ctx, "Unreadable NMI chargeback batch recorded", logx.Err(parseErr), "batch_id", batch)
	return webhooks.MarkWebhookErrorNonRetryable(parseErr)
}

func (s *NMIWebhookService) handleChargebackComplete(ctx context.Context) error {
	s.Log.InfoContext(ctx, "Processing NMI chargeback batch notification", "eventType", s.Data.EventType)

	batchID := s.Data.EventID
	rail, err := s.normalizedRail()
	if err != nil {
		return err
	}
	body, err := s.parseChargebackBatchEventBody()
	if err != nil {
		return s.unreadableChargebackBatch(ctx, rail, err)
	}

	chargebackCount := len(body.Chargebacks)
	if body.Batch != nil && body.Batch.Count > 0 {
		chargebackCount = body.Batch.Count
	} else if body.Count > 0 {
		chargebackCount = body.Count
	}

	var (
		reconciledCount int
		unmatchedCount  int
	)
	var effects nmiChargebackEffects
	processedSubs := make(map[uuid.UUID]struct{})

	refs := nmiChargebackRefs(body.Chargebacks)
	for i, cb := range body.Chargebacks {
		// From here on the entry is named by its case reference.
		cb.ID = rails.Stringish(refs[i])
		cbMetadata := map[string]interface{}{
			"batch_id":      batchID,
			"batch_index":   i,
			"chargeback_id": cb.ID.Trimmed(),
			"date":          cb.Date,
			"amount":        cb.Amount,
			"customer_name": cb.CustomerName,
			"cc_last4":      cb.CCNumber,
		}
		reasonCode, reasonText := splitNMIChargebackReason(cb.Reason, cb.ReasonCode)
		if reasonCode != "" {
			cbMetadata["reason_code"] = reasonCode
		}
		cbMetadata["reason"] = reasonText

		// A failed match is retried: the batch delivered again books nothing
		// twice, as every entry is its case by its reference.
		match, reconcileMeta, err := s.reconcileNMIChargebackEntry(ctx, rail, cb)
		if err != nil {
			return fmt.Errorf("match NMI chargeback %s: %w", cb.ID.Trimmed(), err)
		}
		for key, value := range reconcileMeta {
			cbMetadata[key] = value
		}
		recorded, err := s.recordNMIChargeback(ctx, rail, cb, match, reasonCode, reasonText)
		if err != nil {
			return fmt.Errorf("record NMI chargeback %s: %w", cb.ID.Trimmed(), err)
		}

		// The charge the case is recorded against, and the amount it was
		// recorded at, decide, so a heuristic that later finds another
		// candidate never acts on that one.
		if recorded != nil && recorded.PaymentID != nil && (match == nil || match.PaymentID != *recorded.PaymentID) {
			payment, err := s.PaymentService.GetByID(ctx, *recorded.PaymentID)
			if err != nil {
				return fmt.Errorf("load attached NMI chargeback payment: %w", err)
			}
			match, err = s.nmiChargebackMatchFromPayment(ctx, payment, *recorded.Amount)
			if err != nil {
				return err
			}
		}

		if match == nil {
			psp, err := db.RequirePSPID(ctx)
			if err != nil {
				return err
			}
			if txnID := cb.TransactionID.Trimmed(); txnID != "" && cbMetadata["reconciliation_status"] == "unmatched" {
				// The chargeback may race the sale: keep this entry (without
				// customer name) until the charge lands so it attaches, books
				// the reversal, and ends access automatically.
				kept := NMIChargebackBatchEventBody{
					Count: 1,
					Chargebacks: []NMIChargebackEntry{{
						ID:            cb.ID,
						TransactionID: cb.TransactionID,
						Date:          cb.Date,
						CCNumber:      cb.CCNumber,
						Amount:        cb.Amount,
						ReasonCode:    cb.ReasonCode,
						Reason:        cb.Reason,
					}},
				}
				if err := webhooks.KeepEvent(ctx, s.DB, blocks.ChargeUnknown(psp, txnID), rail, string(EventTypeNMIChargebackComplete), cb.ID.Trimmed(), kept, s.now()); err != nil {
					return err
				}
				continue
			}
			unmatchedCount++
			cbMetadata["requires_manual_review"] = true
			disputeID := ""
			if recorded != nil {
				disputeID = billing.DisputeID(recorded.BillingDispute.ID).String()
			}
			cbMetadata["psp_id"] = billing.PSPID(psp).String()
			// An unmatched chargeback is durable operator work, never a log line.
			if err := incidents.RecordLedgerRepair(ctx, s.DB, s.now(), incidents.LedgerRepair{
				Provider:       rail,
				Operation:      "chargeback_unmatched",
				IdempotencyKey: unmatchedChargebackKey(cb.ID.Trimmed(), psp),
				Action:         fmt.Sprintf("NMI chargeback %s (%s, card ending %s, dated %s) matched no single charge (%v). Nothing was revoked or canceled. Find the charge at NMI, then run `openrails disputes attach --dispute %s --payment <pay_...> --actor NAME --reason TEXT` to book it against that charge.", cb.ID.Trimmed(), cb.Amount, normalizeNMIChargebackLast4(cb.CCNumber), cb.Date, cbMetadata["reconciliation_status"], disputeID),
				TransactionID:  "chargeback:" + cb.ID.Trimmed(),
				Err:            fmt.Errorf("NMI chargeback %s matched no single charge (%v)", cb.ID.Trimmed(), cbMetadata["reconciliation_status"]),
				Metadata:       cbMetadata,
			}); err != nil {
				effects.reconcileErrors++
				if effects.ledgerAlertErr == nil {
					effects.ledgerAlertErr = err
				}
			}
		}

		if match != nil {
			reconciledCount++
			if err := s.applyNMIChargeback(ctx, rail, cb, match, recorded, cbMetadata, processedSubs, &effects); err != nil {
				return err
			}
			if psp, err := db.RequirePSPID(ctx); err == nil {
				if err := incidents.ClearOn(ctx, s.DB, incidents.LedgerUnbooked, "", unmatchedChargebackKey(cb.ID.Trimmed(), psp)); err != nil {
					return fmt.Errorf("clear unmatched NMI chargeback finding: %w", err)
				}
			}
		}

	}

	s.Log.WarnContext(ctx, "NMI chargeback batch processed with automated reconciliation", "eventID", s.Data.EventID, "eventType", s.Data.EventType, "chargeback_count", chargebackCount, "reconciled_count", reconciledCount, "canceled_count", effects.canceledCount, "already_canceled", effects.alreadyCanceled, "unmatched_count", unmatchedCount, "reconcile_failures", effects.reconcileErrors)
	if effects.ledgerAlertErr != nil {
		effects.terminationErr = errors.Join(effects.terminationErr, fmt.Errorf("persist NMI chargeback ledger repair alert: %w", effects.ledgerAlertErr))
	}
	if effects.terminationErr != nil {
		return fmt.Errorf("terminate subscriptions for NMI chargeback batch: %w", effects.terminationErr)
	}
	return nil
}

// nmiChargebackRefs is each entry's case reference: its NMI id, or for an
// entry without one a digest of its own fields, numbered among identical
// entries of the batch. It never names the charge the entry matched, so a
// reprocessed batch finds the case it booked even when the charge it would
// match now differs. An entry equal to one of an earlier batch is that case.
func nmiChargebackRefs(entries []NMIChargebackEntry) []string {
	refs := make([]string, len(entries))
	seen := map[string]int{}
	for i, cb := range entries {
		if id := cb.ID.Trimmed(); id != "" {
			refs[i] = id
			continue
		}
		raw, _ := json.Marshal([]string{strings.TrimSpace(cb.Date), strings.TrimSpace(cb.Amount), strings.TrimSpace(cb.CCNumber),
			strings.TrimSpace(cb.CustomerName), strings.TrimSpace(cb.ReasonCode), strings.TrimSpace(cb.Reason)})
		sum := sha256.Sum256(raw)
		ref := "entry:" + hex.EncodeToString(sum[:12])
		seen[ref]++
		if n := seen[ref]; n > 1 {
			ref = fmt.Sprintf("%s-%d", ref, n)
		}
		refs[i] = ref
	}
	return refs
}

// unmatchedChargebackKey names the finding of an NMI chargeback no charge
// matched; consistency findings carry no psp_id, so the key separates accounts.
func unmatchedChargebackKey(chargebackID string, psp uuid.UUID) string {
	return "nmi:chargeback_unmatched:chargeback:" + chargebackID + ":" + psp.String()
}

type nmiChargebackEffects struct {
	canceledCount, alreadyCanceled, reconcileErrors int
	ledgerErr, ledgerAlertErr, terminationErr       error
}

func (s *NMIWebhookService) applyNMIChargeback(ctx context.Context, rail string, cb NMIChargebackEntry, match *nmiChargebackMatch, recorded *disputes.Case, cbMetadata map[string]any, processedSubs map[uuid.UUID]struct{}, effects *nmiChargebackEffects) error {
	batchID := s.Data.EventID
	reasonCode, reasonText := splitNMIChargebackReason(cb.Reason, cb.ReasonCode)
	var entryLedgerErr error
	chargebackTransactionID := "chargeback:" + cb.ID.Trimmed()
	rememberTerminationError := func(err error) {
		if effects.terminationErr == nil {
			effects.terminationErr = err
		}
	}
	cbMetadata["requires_manual_review"] = false
	if s.PaymentService == nil {
		effects.reconcileErrors++
		cbMetadata["chargeback_payment_status"] = "failed"
		cbMetadata["chargeback_payment_error"] = "payment service unavailable"
		entryLedgerErr = fmt.Errorf("payment service unavailable for NMI chargeback ledger reversal")
		if effects.ledgerErr == nil {
			effects.ledgerErr = entryLedgerErr
			s.Log.ErrorContext(ctx, "Failed to record NMI chargeback reversal; continuing entitlement revocation", logx.Err(effects.ledgerErr))
		}
	} else {
		if existing, lookupErr := s.PaymentService.GetByPSPTransactionID(ctx, models.Rail(rail), chargebackTransactionID); lookupErr == nil && existing != nil {
			if recorded != nil && recorded.ReversalPaymentID == nil {
				if err := s.disputes().Link(ctx, s.DB, *recorded, &existing.ID, nil); err != nil {
					return fmt.Errorf("link NMI chargeback reversal: %w", err)
				}
			}
			cbMetadata["chargeback_payment_status"] = "already_recorded"
		} else if lookupErr != nil && !db.IsNotFound(lookupErr) {
			effects.reconcileErrors++
			cbMetadata["chargeback_payment_status"] = "failed"
			cbMetadata["chargeback_payment_error"] = lookupErr.Error()
			entryLedgerErr = fmt.Errorf("lookup NMI chargeback reversal: %w", lookupErr)
			if effects.ledgerErr == nil {
				effects.ledgerErr = entryLedgerErr
				s.Log.ErrorContext(ctx, "Failed to lookup NMI chargeback reversal; continuing entitlement revocation", logx.Err(effects.ledgerErr))
			}
		} else {
			// Book the chargeback's own amount. Refund refuses more than the charge has left.
			var refundErr error
			err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				d := s.DB.NewWithPgxTx(tx)
				reversal, err := payments.NewPaymentService(d, s.PaymentService.Clock()).Refund(ctx, match.PaymentID, chargebackTransactionID, match.Chargeback, payments.ReversalChargeback)
				if err != nil {
					refundErr = err
					return err
				}
				if recorded != nil {
					return s.disputes().Link(ctx, d, *recorded, &reversal.ID, nil)
				}
				return nil
			})
			if refundErr != nil {
				var refunded int64
				if errors.Is(refundErr, payments.ErrRefundExceedsPayment) {
					mid, err := merchant.Require(ctx)
					if err != nil {
						return err
					}
					rows, err := s.DB.Gen(ctx).ListRefundsForPayment(ctx, gen.ListRefundsForPaymentParams{MerchantID: mid.UUID(), RefundedPaymentID: &match.PaymentID})
					if err != nil {
						return fmt.Errorf("read refunds of NMI charged-back payment: %w", err)
					}
					for _, row := range rows {
						if row.Status != nil && *row.Status == "succeeded" && row.ReversalKind != nil && *row.ReversalKind == "refund" {
							refunded -= row.Amount
						}
					}
				}
				if refunded >= match.Amount {
					cbMetadata["chargeback_payment_status"] = "already_refunded"
				} else {
					effects.reconcileErrors++
					cbMetadata["chargeback_payment_status"] = "failed"
					cbMetadata["chargeback_payment_error"] = refundErr.Error()
					entryLedgerErr = fmt.Errorf("record NMI chargeback reversal: %w", refundErr)
					if effects.ledgerErr == nil {
						effects.ledgerErr = entryLedgerErr
						s.Log.ErrorContext(ctx, "Failed to record NMI chargeback reversal; continuing entitlement revocation", logx.Err(effects.ledgerErr))
					}
				}
			} else if err != nil {
				return fmt.Errorf("link NMI chargeback reversal: %w", err)
			} else {
				cbMetadata["chargeback_payment_status"] = "recorded"
				cbMetadata["chargeback_payment_transaction_id"] = chargebackTransactionID
			}
		}
	}

	if match.SubscriptionID == uuid.Nil {
		// A charged-back one-time purchase loses what it bought, exactly
		// as a Stripe dispute of a one-off does.
		if err := s.revokeNMIChargedBackPurchase(ctx, match.PaymentID); err != nil {
			effects.reconcileErrors++
			cbMetadata["termination_status"] = "failed"
			cbMetadata["termination_error"] = err.Error()
			rememberTerminationError(err)
		} else {
			cbMetadata["termination_status"] = "access_revoked"
		}
	}
	subscriptionIDs, err := webhooks.PaymentSubscriptionIDs(ctx, s.DB, match.PaymentID)
	if err != nil {
		effects.reconcileErrors++
		cbMetadata["termination_status"] = "failed"
		cbMetadata["termination_error"] = err.Error()
		rememberTerminationError(err)
	}
	for _, subscriptionID := range subscriptionIDs {
		if _, seen := processedSubs[subscriptionID]; seen {
			cbMetadata["termination_status"] = "already_processed_in_batch"
			continue
		}
		processedSubs[subscriptionID] = struct{}{}
		if s.SubscriptionLifecycleService == nil {
			effects.reconcileErrors++
			cbMetadata["termination_status"] = "failed"
			cbMetadata["termination_error"] = "subscription lifecycle service unavailable"
			rememberTerminationError(errors.New("subscription lifecycle service unavailable"))
		} else if s.SubscriptionRepo == nil {
			effects.reconcileErrors++
			cbMetadata["termination_status"] = "failed"
			cbMetadata["termination_error"] = "subscription service unavailable"
			rememberTerminationError(errors.New("subscription service unavailable"))
		} else {

			subscription, subErr := s.SubscriptionRepo.GetByID(ctx, subscriptionID)
			if subErr != nil {
				effects.reconcileErrors++
				cbMetadata["termination_status"] = "failed"
				cbMetadata["termination_error"] = fmt.Sprintf("failed to load subscription: %v", subErr)
				rememberTerminationError(fmt.Errorf("load subscription %s: %w", subscriptionID, subErr))
			} else {
				reasonCodeDisplay := reasonCode
				if reasonCodeDisplay == "" {
					reasonCodeDisplay = "unknown"
				}
				reasonDisplay := reasonText
				if reasonDisplay == "" {
					reasonDisplay = strings.TrimSpace(cb.Reason)
				}
				reason := fmt.Sprintf(
					"CHARGEBACK: %s (Code: %s, Dispute: %s)",
					reasonDisplay,
					reasonCodeDisplay,
					strings.TrimSpace(cb.ID.Trimmed()),
				)
				proc := models.Rail(rail)
				subProcID := strings.TrimSpace(subscription.RailSubscriptionID)
				params := &subscriptions.CancelMembershipParams{
					RevokeAccess:   true,
					Rail:           &proc,
					SubscriptionID: &subscriptionID,
					EndReason:      models.EndReasonChargeback,
					Reason:         &reason,
				}
				if subProcID != "" {
					params.RailSubscriptionID = &subProcID
				}
				if err := s.SubscriptionLifecycleService.CancelMembership(ctx, params); err != nil {
					effects.reconcileErrors++
					cbMetadata["termination_status"] = "failed"
					cbMetadata["termination_error"] = err.Error()
					rememberTerminationError(fmt.Errorf("cancel subscription %s: %w", subscriptionID, err))
				} else {
					if subscription.Status == models.StatusEnded {
						effects.alreadyCanceled++
						cbMetadata["termination_status"] = "already_canceled"
					} else {
						effects.canceledCount++
						cbMetadata["termination_status"] = "canceled_immediate"
					}
				}
			}
		}
	}

	if entryLedgerErr != nil {
		paymentID := match.PaymentID
		var subID *uuid.UUID
		if match.SubscriptionID != uuid.Nil {
			id := match.SubscriptionID
			subID = &id
		}
		action := ""
		if errors.Is(entryLedgerErr, payments.ErrRefundExceedsPayment) {
			action = fmt.Sprintf("NMI chargeback %s is on charge %s (transaction %s), whose refunds leave less than the charged amount to reverse, so OpenRails books no second reversal. Contest the chargeback with your processor and cite the refund; if a refund of it is still unresolved, resolve that first. If you lose the chargeback, the loss is outside OpenRails' books.", cb.ID.Trimmed(), billing.PaymentID(match.PaymentID).String(), match.PaymentTransactionID)
		}
		key := ""
		if psp, err := db.RequirePSPID(ctx); err == nil {
			// A batch and an operator's attach of one chargeback are one loss.
			key = "nmi:chargeback_reversal:" + cb.ID.Trimmed() + ":" + psp.String()
		}
		if err := incidents.RecordLedgerRepair(ctx, s.DB, s.now(), incidents.LedgerRepair{
			Action:            action,
			Provider:          rail,
			Operation:         "chargeback_reversal",
			IdempotencyKey:    key,
			TransactionID:     chargebackTransactionID,
			CustomerID:        match.UserID,
			OriginalPaymentID: &paymentID,
			SubscriptionID:    subID,
			Err:               entryLedgerErr,
			Metadata: map[string]any{
				"batch_id":                        batchID,
				"chargeback_id":                   cb.ID.Trimmed(),
				"rail_subscription_id":            match.RailSubscriptionID,
				"original_payment_transaction_id": match.PaymentTransactionID,
			},
		}); err != nil {
			effects.reconcileErrors++
			cbMetadata["ledger_repair_alert_status"] = "failed"
			cbMetadata["ledger_repair_alert_error"] = err.Error()
			if effects.ledgerAlertErr == nil {
				effects.ledgerAlertErr = err
			}
			s.Log.ErrorContext(ctx, "Failed to persist NMI chargeback ledger repair alert", logx.Err(err))
		} else {
			cbMetadata["ledger_repair_alert_status"] = "recorded"
		}
	}
	return nil
}

// revokeNMIChargedBackPurchase ends the product access a charged-back
// one-time payment funded.
func (s *NMIWebhookService) revokeNMIChargedBackPurchase(ctx context.Context, paymentID uuid.UUID) error {
	if s.DB == nil {
		return errors.New("database unavailable for NMI chargeback revocation")
	}
	if err := entitlements.NewEntitlementService(s.DB, s.Clock).EndActiveByPayment(ctx, paymentID, models.AccessRevokeChargeback); err != nil {
		return fmt.Errorf("revoke product access after NMI chargeback: %w", err)
	}
	return nil
}

// handleRefundSuccess processes NMI refund.success webhooks: the refund is
// recorded against its charge and the merchant's provider_refund_access policy
// decides whether that charge's access ends.
func (s *NMIWebhookService) handleRefundSuccess(ctx context.Context) error {
	s.Log.InfoContext(ctx, "Processing NMI refund notification", "eventType", s.Data.EventType)

	body, err := s.parseTransactionEventBody()
	if err != nil {
		return err
	}

	txnID := body.TransactionID.Trimmed()
	nmiSubID := transactionSubscriptionID(body)

	if _, err := s.normalizedRail(); err != nil {
		return err
	}

	// Try to find subscription - refund may be for a subscription payment
	var subscription *models.Subscription
	if nmiSubID != "" {
		subscription, err = s.SubscriptionRepo.GetByPSPSubscriptionID(ctx, s.Rail, nmiSubID)
		if err != nil && !db.IsNotFound(err) {
			return fmt.Errorf("resolve subscription for NMI refund: %w", err)
		} else if db.IsNotFound(err) {
			s.Log.WarnContext(ctx, "Received refund for unknown subscription (by rail_subscription_id); continuing without lifecycle actions", "rail_subscription_id", nmiSubID)
		}
	}

	// No local subscription (a one-time purchase, or the refund raced the
	// sale): resolve by transaction id and reverse, as Stripe's one-off path does.
	if subscription == nil {
		return s.handleNMIOneOffRefund(ctx, body, txnID)
	}

	var refunded *gen.BillingPayment

	// Record the refund as a negative payment linked to the original payment.
	if s.PaymentService != nil && subscription != nil && txnID != "" {
		rail := models.Rail(s.Rail)
		existingRefund, lookupErr := s.PaymentService.GetByPSPTransactionID(ctx, rail, txnID)
		switch {
		case lookupErr == nil && existingRefund != nil && webhooks.RefundDecidedByOpenRails(existingRefund):
			return nil
		case lookupErr == nil && existingRefund != nil:
			s.Log.InfoContext(ctx, "Refund payment already exists; skipping duplicate ledger insert", "refund_transaction_id", txnID, "payment_id", existingRefund.ID)
			if existingRefund.RefundedPaymentID != nil {
				if refunded, err = s.PaymentService.GetByID(ctx, *existingRefund.RefundedPaymentID); err != nil {
					return fmt.Errorf("lookup original NMI payment for existing refund: %w", err)
				}
			}
		case lookupErr != nil && !db.IsNotFound(lookupErr):
			s.Log.WarnContext(ctx, "Failed to check existing refund payment by transaction ID", logx.Err(lookupErr), "refund_transaction_id", txnID)
			return fmt.Errorf("check existing refund payment: %w", lookupErr)
		default:
			refunded, err = s.recordNMIRefund(ctx, body, txnID)
			if err != nil {
				var notFound *nmiRefundOriginalNotFoundError
				if errors.As(err, &notFound) {
					return s.keepNMIRefundForCharge(ctx, body, txnID, notFound.originalID)
				}
				return fmt.Errorf("record NMI refund: %w", err)
			}
		}
	}

	if refunded != nil && s.PaymentService != nil {
		if err := s.PaymentService.ApplyRefundAccessPolicy(ctx, refunded.ID); err != nil {
			return err
		}
	}

	s.Log.InfoContext(ctx, "NMI refund processed", "transaction_id", txnID)

	return nil
}

// handleNMIOneOffRefund reverses a refund with no local subscription (dashboard
// refunds of one-time purchases), as the Stripe one-off path does: resolve the
// original payment by transaction id, record the negative payment, and revoke
// what the payment funded once fully refunded.
func (s *NMIWebhookService) handleNMIOneOffRefund(ctx context.Context, body *NMITransactionEventBody, txnID string) error {
	if s.PaymentService == nil {
		return fmt.Errorf("payment service is required for NMI refund")
	}
	if txnID == "" {
		return webhooks.MarkWebhookErrorNonRetryable(webhooks.NewBillingError(webhooks.ErrorTypeValidation, "Missing refund transaction ID", map[string]interface{}{}, nil))
	}
	rail := models.Rail(s.Rail)
	var original *gen.BillingPayment
	if existing, err := s.PaymentService.GetByPSPTransactionID(ctx, rail, txnID); err == nil && existing != nil {
		if existing.RefundedPaymentID == nil || webhooks.RefundDecidedByOpenRails(existing) {
			return nil // not a reversal, or OpenRails already applied its decision
		}
		original, err = s.PaymentService.GetByID(ctx, *existing.RefundedPaymentID)
		if err != nil {
			return fmt.Errorf("lookup original NMI payment for existing refund: %w", err)
		}
	} else if err != nil && !db.IsNotFound(err) {
		return fmt.Errorf("lookup NMI refund payment: %w", err)
	}
	if original == nil {
		var err error
		original, err = s.recordNMIRefund(ctx, body, txnID)
		if err != nil {
			var notFound *nmiRefundOriginalNotFoundError
			if errors.As(err, &notFound) {
				return s.keepNMIRefundForCharge(ctx, body, txnID, notFound.originalID)
			}
			return fmt.Errorf("record NMI refund: %w", err)
		}
	}
	return s.PaymentService.ApplyRefundAccessPolicy(ctx, original.ID)
}

func (s *NMIWebhookService) keepNMIRefundForCharge(ctx context.Context, body *NMITransactionEventBody, txnID, originalID string) error {
	if webhooks.QuietUnknownObject(ctx, s.Log, s.DB, nmiBookID(body.MerchantDefinedFields), txnID) {
		return nil
	}
	psp, err := db.RequirePSPID(ctx)
	if err != nil {
		return err
	}
	eventType := string(s.Data.EventType)
	if eventType == "" {
		eventType = string(EventTypeNMIRefundSuccess)
	}
	key := strings.TrimSpace(s.Data.EventID)
	if key == "" {
		key = txnID
	}
	// Kept as its ids and amounts, never its billing details.
	return webhooks.KeepEvent(ctx, s.DB, blocks.ChargeUnknown(psp, originalID), s.Rail, eventType, key, body, s.now())
}

// refundAmount reads a refund in the refunded payment's currency. An unreadable
// amount is a durable alert, never a 0-amount no-op, and terminal: redelivery
// resends the same bytes.
func (s *NMIWebhookService) refundAmount(ctx context.Context, body *NMITransactionEventBody, original *gen.BillingPayment) (int64, error) {
	amount, err := nmiRefundAmount(body, original.Currency)
	if err == nil {
		return amount, nil
	}
	txnID := body.TransactionID.Trimmed()
	if alertErr := incidents.RecordLedgerRepair(ctx, s.DB, s.now(), incidents.LedgerRepair{
		Provider:      s.Rail,
		Operation:     "refund_amount_parse_failed",
		Action:        fmt.Sprintf("The amount of NMI refund transaction %s could not be read: %v. If NMI's records show it in the charge's currency, read the PSP's transactions again over a window that holds the refund (Read now in the console's Data › Provider imports, or `POST /v1/provider-reads` with `psp`, `from` and `to`): the read records the refund from NMI's own records. If it is in another currency than the charge, no command books it; escalate it to engineering.", txnID, err),
		TransactionID: txnID,
		Err:           err,
		Metadata: map[string]any{
			"original_transaction_id": getOriginalTransactionID(body),
			"rail_subscription_id":    transactionSubscriptionID(body),
		},
	}); alertErr != nil {
		return 0, fmt.Errorf("record NMI refund amount parse repair alert: %w", alertErr)
	}
	return 0, webhooks.MarkWebhookErrorNonRetryable(webhooks.NewBillingError(webhooks.ErrorTypeValidation, "Invalid refund amount", map[string]interface{}{
		"transaction_id": txnID,
	}, err))
}

// nmiRefundAmount is the refund's positive native amount in currency, the
// refunded payment's; a currency the event names must agree with it.
func nmiRefundAmount(body *NMITransactionEventBody, currency string) (int64, error) {
	if named := transactionCurrency(body); named != "" && moneyutil.NormalizeCurrency(named) != moneyutil.NormalizeCurrency(currency) {
		return 0, fmt.Errorf("refund is in %s but the refunded payment is in %s", named, currency)
	}
	minor, err := transactionAmount(body, currency)
	if err != nil {
		return 0, err
	}
	if minor < 0 {
		minor = -minor
	}
	if minor == 0 {
		return 0, errors.New("refund amount is zero")
	}
	return moneyutil.RailMinorToNative(currency, minor)
}

// handleRefundFailure logs failed refund attempts
func (s *NMIWebhookService) handleRefundFailure(ctx context.Context) error {
	s.Log.WarnContext(ctx, "Processing NMI refund failure notification", "eventType", s.Data.EventType)

	body, err := s.parseTransactionEventBody()
	if err != nil {
		return err
	}

	txnID := body.TransactionID.Trimmed()

	s.Log.InfoContext(ctx, "NMI refund failure logged", "transaction_id", txnID)
	return nil
}

// handleVoidSuccess processes NMI void.success webhooks
func (s *NMIWebhookService) handleVoidSuccess(ctx context.Context) error {
	s.Log.InfoContext(ctx, "Processing NMI void notification", "eventType", s.Data.EventType)

	body, err := s.parseTransactionEventBody()
	if err != nil {
		return err
	}

	txnID := body.TransactionID.Trimmed()

	if _, err := s.normalizedRail(); err != nil {
		return err
	}
	if s.PaymentService != nil && txnID != "" {
		originalPayment, paymentErr := s.PaymentService.GetByPSPTransactionID(ctx, models.Rail(s.Rail), txnID)
		if paymentErr != nil && !db.IsNotFound(paymentErr) {
			return fmt.Errorf("lookup original payment for void: %w", paymentErr)
		}
		if originalPayment != nil {
			reversalID := payments.VoidTransactionID(txnID)
			if existingVoid, lookupErr := s.PaymentService.GetByPSPTransactionID(ctx, models.Rail(s.Rail), reversalID); lookupErr == nil && existingVoid != nil {
				s.Log.InfoContext(ctx, "NMI void reversal already recorded", "void_transaction_id", reversalID)
			} else if lookupErr != nil && !db.IsNotFound(lookupErr) {
				return fmt.Errorf("lookup existing void reversal: %w", lookupErr)
			} else {
				amount := originalPayment.Amount
				if amount <= 0 {
					return webhooks.MarkWebhookErrorNonRetryable(fmt.Errorf("cannot void payment with non-positive amount"))
				}
				if _, refundErr := s.PaymentService.Refund(ctx, originalPayment.ID, reversalID, amount, payments.ReversalRefund); refundErr != nil {
					return fmt.Errorf("record void reversal: %w", refundErr)
				}
			}
		} else {
			// The void may race the sale webhook: it applies once the sale is
			// recorded.
			if body, perr := s.parseTransactionEventBody(); perr == nil && webhooks.QuietUnknownObject(ctx, s.Log, s.DB, nmiBookID(body.MerchantDefinedFields), txnID) {
				return nil
			}
			psp, err := db.RequirePSPID(ctx)
			if err != nil {
				return err
			}
			// Kept as its ids and amounts, never its billing details.
			return webhooks.KeepEvent(ctx, s.DB, blocks.ChargeUnknown(psp, txnID), s.Rail, string(s.Data.EventType), s.Data.EventID, body, s.now())
		}
	}

	s.Log.InfoContext(ctx, "NMI void processed", "transaction_id", txnID)
	return nil
}

// handleVoidFailure logs failed void attempts
func (s *NMIWebhookService) handleVoidFailure(ctx context.Context) error {
	s.Log.WarnContext(ctx, "Processing NMI void failure notification", "eventType", s.Data.EventType)

	body, err := s.parseTransactionEventBody()
	if err != nil {
		return err
	}

	txnID := body.TransactionID.Trimmed()

	s.Log.InfoContext(ctx, "NMI void failure logged", "transaction_id", txnID)
	return nil
}
