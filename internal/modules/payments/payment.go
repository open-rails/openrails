package payments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

type PaymentService struct {
	db    *db.DB
	clock clockwork.Clock
}

// A reversal's statuses; a charge has none.
const (
	PaymentStatusPendingValue   = "pending"
	PaymentStatusSucceededValue = "succeeded"
	PaymentStatusFailedValue    = "failed"
)

// IsCharge reports whether p is a charge rather than a reversal of one.
func IsCharge(p *gen.BillingPayment) bool {
	return p != nil && p.ReversalKind == nil && p.RefundedPaymentID == nil
}

// RailOf returns p's rail, or empty for a manual payment.
func RailOf(p *gen.BillingPayment) models.Rail {
	if p == nil {
		return ""
	}
	return models.Rail(models.DerefStr(p.Rail))
}

// RailPtr returns a pointer to r's string, or nil when r is empty.
func RailPtr(r models.Rail) *string {
	if r == "" {
		return nil
	}
	s := string(r)
	return &s
}

// StatusOf returns p's status, or empty on a charge.
func StatusOf(p *gen.BillingPayment) string {
	if p == nil {
		return ""
	}
	return models.DerefStr(p.Status)
}

// MetadataOf decodes a payment's jsonb metadata column.
func MetadataOf(p *gen.BillingPayment) map[string]any {
	if p == nil || len(p.Metadata) == 0 {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(p.Metadata, &m); err != nil {
		return nil
	}
	return m
}

// SetCard stamps p with the brand, in lower case, and last four of the card
// it charged.
func SetCard(p *gen.BillingPayment, c models.Card) {
	c.Brand = strings.ToLower(c.Brand)
	p.CardBrand, p.CardLast4, _, _ = c.Columns()
}

// SetMethodCard stamps p with the saved method it charged and its card; a
// method that is gone leaves p as it is.
func SetMethodCard(ctx context.Context, q *gen.Queries, merchantID, methodID uuid.UUID, p *gen.BillingPayment) error {
	pm, err := q.GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: merchantID, ID: methodID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	SetCard(p, models.CardFromColumns(pm.CardBrand, pm.CardLast4, nil, nil))
	if pm.CustomerID == p.CustomerID {
		p.PaymentMethodID = &pm.ID
	}
	return nil
}

// now returns the current time from the service's clock, or time.Now() if no clock is set.
func (s *PaymentService) now() time.Time { return timeutil.FirstClock(s.clock).Now() }

func NewPaymentService(db *db.DB, clocks ...clockwork.Clock) *PaymentService {
	return &PaymentService{db: db, clock: timeutil.FirstClock(clocks...)}
}

func (s *PaymentService) Clock() clockwork.Clock {
	return s.clock
}

func (s *PaymentService) Create(ctx context.Context, payment *gen.BillingPayment) error {
	if payment != nil && payment.RefundedPaymentID != nil && payment.ReversalKind != nil && *payment.ReversalKind == ReversalDisputeReversal && payment.Amount > 0 && PaymentStatusSucceeded(StatusOf(payment)) {
		return s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			d := s.db.NewWithPgxTx(tx)
			scoped := NewPaymentService(d, s.clock)
			mid, err := merchant.Require(ctx)
			if err != nil {
				return err
			}
			if _, err := d.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: payment.CustomerID}); err != nil {
				return err
			}
			if err := scoped.insert(ctx, payment); err != nil {
				return err
			}
			return scoped.syncReversals(ctx, *payment.RefundedPaymentID, payment)
		})
	}
	return s.insert(ctx, payment)
}

// Reversal kinds of the mirror rows Refund writes: a chargeback is recorded
// like a refund, and the kind tells them apart for metrics.
const (
	ReversalRefund          = "refund"
	ReversalChargeback      = "chargeback"
	ReversalDisputeReversal = "dispute_reversal"
)

// Refund records a reversal as a negative payment entry linked by transaction
// ID. reversalKind says WHAT the reversal is (refund vs chargeback); the rails
// handle the actual money movement, this persists the event. amount is micros.
func (s *PaymentService) Refund(ctx context.Context, originalPaymentID uuid.UUID, refundTransactionID string, amount int64, reversalKind string) (*gen.BillingPayment, error) {
	return s.recordRefund(ctx, originalPaymentID, refundTransactionID, amount, reversalKind, "", time.Time{}, nil, true)
}

// RefundWithReason records a provider's refund and the reason it gives.
func (s *PaymentService) RefundWithReason(ctx context.Context, originalPaymentID uuid.UUID, refundTransactionID string, amount int64, reason billing.RefundReason) (*gen.BillingPayment, error) {
	return s.recordRefund(ctx, originalPaymentID, refundTransactionID, amount, ReversalRefund, reason, time.Time{}, nil, true)
}

// RefundObservedWithReason records a provider refund with its reason at the
// provider's occurrence time.
func (s *PaymentService) RefundObservedWithReason(ctx context.Context, originalPaymentID uuid.UUID, refundTransactionID string, amount int64, reason billing.RefundReason, occurredAt time.Time) (*gen.BillingPayment, error) {
	if occurredAt.IsZero() {
		return s.RefundWithReason(ctx, originalPaymentID, refundTransactionID, amount, reason)
	}
	return s.recordRefund(ctx, originalPaymentID, refundTransactionID, amount, ReversalRefund, reason, occurredAt.UTC().Truncate(time.Microsecond), nil, true)
}

// RecordObservedRefund retains the provider's occurrence time and provenance.
// The general ledger dates the reversal's legs at that time, when it settled;
// access and other local effects use the service clock. A replay returns the
// first accepted facts without rewriting their metadata.
func (s *PaymentService) RecordObservedRefund(ctx context.Context, originalPaymentID uuid.UUID, refundTransactionID string, amount int64, reversalKind string, occurredAt time.Time, metadata map[string]any) (*gen.BillingPayment, error) {
	if occurredAt.IsZero() {
		return nil, errors.New("observed refund requires its provider occurrence time")
	}
	return s.recordRefund(ctx, originalPaymentID, refundTransactionID, amount, reversalKind, "", occurredAt.UTC().Truncate(time.Microsecond), metadata, true)
}

// RecordImportedRefund is RecordObservedRefund for a refund an import brings
// in from the merchant's history: the customer was told at the time, so it
// records no refund receipt.
func (s *PaymentService) RecordImportedRefund(ctx context.Context, originalPaymentID uuid.UUID, refundTransactionID string, amount int64, occurredAt time.Time) (*gen.BillingPayment, error) {
	if occurredAt.IsZero() {
		return nil, errors.New("imported refund requires its provider occurrence time")
	}
	return s.recordRefund(ctx, originalPaymentID, refundTransactionID, amount, ReversalRefund, "", occurredAt.UTC().Truncate(time.Microsecond), nil, false)
}

// recordRefund records the reversal; receipt records a new refund's
// refund_completed fact with it.
func (s *PaymentService) recordRefund(ctx context.Context, originalPaymentID uuid.UUID, refundTransactionID string, amount int64, reversalKind string, reason billing.RefundReason, occurredAt time.Time, metadata map[string]any, receipt bool) (*gen.BillingPayment, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	var refund *gen.BillingPayment
	err = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		// Serialize provider facts against the original charge. Different webhook
		// event IDs can describe the same refund; validation and replay lookup must
		// share the lock so neither duplicate insertion nor double counting races.
		transactionDB := s.db.NewWithPgxTx(tx)
		original, err := NewPaymentService(transactionDB, s.clock).GetByID(ctx, originalPaymentID)
		if err != nil {
			return err
		}

		q := transactionDB.Gen(ctx)
		var lockedCustomers []uuid.UUID
		if reversalKind == ReversalChargeback {
			lockedCustomers, err = q.LockChargebackCustomers(ctx, gen.LockChargebackCustomersParams{
				MerchantID: mid.UUID(), CustomerID: original.CustomerID, PaymentID: originalPaymentID,
			})
			if err != nil {
				return err
			}
		} else if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: original.CustomerID}); err != nil {
			return err
		}
		if _, err := transactionDB.Gen(ctx).LockPaymentSubscriptions(ctx, gen.LockPaymentSubscriptionsParams{MerchantID: mid.UUID(), PaymentID: originalPaymentID}); err != nil {
			return err
		}

		if _, err := transactionDB.Gen(ctx).LockPaymentForRefund(ctx, gen.LockPaymentForRefundParams{MerchantID: mid.UUID(), PaymentID: originalPaymentID}); err != nil {
			return err
		}
		if reversalKind == ReversalChargeback {
			// Refunds that have not left yet are released, newest first, as
			// far as the chargeback needs room; the rest are still sent.
			released, err := q.ReleaseUnsentRefundReservations(ctx, gen.ReleaseUnsentRefundReservationsParams{
				MerchantID:              mid.UUID(),
				PaymentID:               originalPaymentID,
				ChargebackAmount:        amount,
				ChargebackTransactionID: refundTransactionID,
			})
			if err != nil {
				return fmt.Errorf("release unsent refunds of a charged-back payment: %w", err)
			}
			for _, reservation := range released {
				if err := ReturnConversionCredit(ctx, q, mid.UUID(), s.now(), reservation, lockedCustomers); err != nil {
					return err
				}
			}
		}
		scoped := NewPaymentService(transactionDB, s.clock)
		var created bool
		refund, created, err = scoped.refundLocked(ctx, originalPaymentID, refundTransactionID, amount, reversalKind, reason, occurredAt, metadata)
		if err != nil {
			return err
		}
		if !created {
			return nil
		}
		if receipt {
			if err := scoped.queueRefundReceipt(ctx, refund, true); err != nil {
				return err
			}
		}
		if err := scoped.syncReversals(ctx, originalPaymentID, refund); err != nil {
			return err
		}
		if reversalKind == ReversalRefund && MetadataOf(refund)["admin_refund_idempotency_key"] == nil {
			return scoped.ApplyRefundAccessPolicy(ctx, originalPaymentID)
		}
		return nil
	})
	return refund, err
}

// refundReasonOf is a reversal's reason: a refund's, unknown when none is
// named; nil on a chargeback or a won dispute.
func refundReasonOf(kind string, reason billing.RefundReason) *string {
	if kind != ReversalRefund {
		return nil
	}
	if !reason.Valid() {
		reason = billing.RefundUnknown
	}
	r := string(reason)
	return &r
}

// ErrRefundReservationPending defers a provider refund fact while an OpenRails
// refund of the same payment is unresolved.
var ErrRefundReservationPending = errors.New("an OpenRails refund of this payment is still in flight; retry")

// refundLocked records the reversal unless it is recorded already; created
// reports a new one.
func (s *PaymentService) refundLocked(ctx context.Context, originalPaymentID uuid.UUID, refundTransactionID string, amount int64, reversalKind string, reason billing.RefundReason, occurredAt time.Time, metadata map[string]any) (_ *gen.BillingPayment, created bool, _ error) {
	if reversalKind != ReversalRefund && reversalKind != ReversalChargeback && reversalKind != ReversalDisputeReversal {
		return nil, false, fmt.Errorf("invalid reversal kind %q", reversalKind)
	}
	orig, err := s.GetByID(ctx, originalPaymentID)
	if err != nil {
		return nil, false, err
	}
	if orig.PspID != nil {
		ctx = db.WithPSPID(ctx, *orig.PspID)
	}
	existing, err := s.GetByPSPTransactionID(ctx, RailOf(orig), refundTransactionID)
	if err == nil {
		if existing.RefundedPaymentID == nil || *existing.RefundedPaymentID != orig.ID || existing.Amount != -amount || existing.ReversalKind == nil || *existing.ReversalKind != reversalKind || !PaymentStatusSucceeded(StatusOf(existing)) {
			return nil, false, errors.New("refund transaction id is already bound to different payment facts")
		}
		return existing, false, nil
	}
	if !db.IsNotFound(err) {
		return nil, false, err
	}
	// While an OpenRails refund of this payment is in flight, a provider
	// refund fact may be that same refund; recording it now would count it
	// twice. The caller retries once the reservation resolves.
	if reversalKind == ReversalRefund {
		refunds, err := s.ListRefunds(ctx, orig.ID)
		if err != nil {
			return nil, false, err
		}
		for i := range refunds {
			if refunds[i].Amount < 0 && strings.EqualFold(strings.TrimSpace(StatusOf(&refunds[i])), PaymentStatusPendingValue) {
				return nil, false, ErrRefundReservationPending
			}
		}
	}
	if err := s.ValidateRefund(ctx, orig, amount); err != nil {
		return nil, false, err
	}
	if strings.TrimSpace(refundTransactionID) == "" {
		return nil, false, errors.New("refund transaction id is required")
	}
	meta, err := models.ToJSONB(metadata)
	if err != nil {
		return nil, false, err
	}
	now := s.now()
	if occurredAt.IsZero() {
		occurredAt = now
	}

	refund := &gen.BillingPayment{
		ID:                uuidutil.NewV7(),
		CustomerID:        orig.CustomerID,
		SubscriptionID:    orig.SubscriptionID,
		InvoiceID:         orig.InvoiceID,
		CheckoutSessionID: orig.CheckoutSessionID,
		RefundedPaymentID: func() *uuid.UUID {
			id := orig.ID
			return &id
		}(),
		Rail: orig.Rail,
		// A reversal is executed by the account that took the charge, so it
		// inherits the original's PSP rather than re-resolving.
		PspID:         orig.PspID,
		TransactionID: refundTransactionID,
		Amount:        -amount,
		Currency:      orig.Currency,
		CardBrand:     orig.CardBrand,
		CardLast4:     orig.CardLast4,
		Status:        new(PaymentStatusSucceededValue),
		ReversalKind:  &reversalKind,
		RefundReason:  refundReasonOf(reversalKind, reason),
		OccurredAt:    occurredAt,
		CreatedAt:     now,
		Metadata:      meta,
	}
	if err := s.Create(ctx, refund); err != nil {
		return nil, false, err
	}
	return refund, true, nil
}

func (s *PaymentService) ReserveRefund(ctx context.Context, originalPaymentID uuid.UUID, reservationTransactionID string, amount int64, reason billing.RefundReason, metadata map[string]any) (*gen.BillingPayment, error) {
	return s.ReserveRefundWithTax(ctx, originalPaymentID, reservationTransactionID, amount, reason, metadata, nil)
}

func (s *PaymentService) ReserveRefundWithTax(ctx context.Context, originalPaymentID uuid.UUID, reservationTransactionID string, amount int64, reason billing.RefundReason, metadata map[string]any, taxReversedAmount *int64) (*gen.BillingPayment, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	var reservation *gen.BillingPayment
	err = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.db.NewWithPgxTx(tx)
		scoped := NewPaymentService(d, s.clock)
		original, err := scoped.GetByID(ctx, originalPaymentID)
		if err != nil {
			return err
		}
		if _, err := d.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: original.CustomerID}); err != nil {
			return err
		}
		if _, err := d.Gen(ctx).LockPaymentForRefund(ctx, gen.LockPaymentForRefundParams{MerchantID: mid.UUID(), PaymentID: originalPaymentID}); err != nil {
			return err
		}
		if reservation, err = scoped.reserveRefundLocked(ctx, originalPaymentID, reservationTransactionID, amount, reason, metadata, taxReversedAmount); err != nil {
			return err
		}
		return nil
	})
	return reservation, err
}

func (s *PaymentService) reserveRefundLocked(ctx context.Context, originalPaymentID uuid.UUID, reservationTransactionID string, amount int64, reason billing.RefundReason, metadata map[string]any, taxReversedAmount *int64) (*gen.BillingPayment, error) {
	orig, err := s.GetByID(ctx, originalPaymentID)
	if err != nil {
		return nil, err
	}
	if err := s.ValidateRefund(ctx, orig, amount); err != nil {
		return nil, err
	}
	reservationTransactionID = strings.TrimSpace(reservationTransactionID)
	if reservationTransactionID == "" {
		return nil, errors.New("refund reservation transaction id is required")
	}
	meta, err := models.ToJSONB(metadata)
	if err != nil {
		return nil, err
	}

	now := s.now()
	kind := ReversalRefund
	refund := &gen.BillingPayment{
		ID:                uuidutil.NewV7(),
		CustomerID:        orig.CustomerID,
		SubscriptionID:    orig.SubscriptionID,
		InvoiceID:         orig.InvoiceID,
		CheckoutSessionID: orig.CheckoutSessionID,
		RefundedPaymentID: func() *uuid.UUID {
			id := orig.ID
			return &id
		}(),
		Rail: orig.Rail,
		// Same account as the charge it reverses.
		PspID:             orig.PspID,
		TransactionID:     reservationTransactionID,
		Amount:            -amount,
		Currency:          orig.Currency,
		CardBrand:         orig.CardBrand,
		CardLast4:         orig.CardLast4,
		Status:            new(PaymentStatusPendingValue),
		ReversalKind:      &kind,
		RefundReason:      refundReasonOf(kind, reason),
		TaxReversedAmount: taxReversedAmount,
		Metadata:          meta,
		OccurredAt:        now,
		CreatedAt:         now,
	}
	if err := s.Create(ctx, refund); err != nil {
		return nil, err
	}
	return refund, nil
}

func (s *PaymentService) CompleteRefundReservation(ctx context.Context, reservationID uuid.UUID, refundTransactionID string, metadata map[string]any) (*gen.BillingPayment, error) {
	if strings.TrimSpace(refundTransactionID) == "" {
		return nil, errors.New("refund transaction id is required")
	}
	var result *gen.BillingPayment
	err := s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.db.NewWithPgxTx(tx)
		scoped := NewPaymentService(d, s.clock)
		reservation, err := scoped.GetByID(ctx, reservationID)
		if err != nil {
			return err
		}
		mid, err := merchant.Require(ctx)
		if err != nil {
			return err
		}
		if _, err := d.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: reservation.CustomerID}); err != nil {
			return err
		}
		if err := scoped.completeRefundReservation(ctx, reservationID, strings.TrimSpace(refundTransactionID), metadata); err != nil {
			return err
		}
		if result, err = scoped.GetByID(ctx, reservationID); err != nil {
			return err
		}
		if reservation.RefundedPaymentID != nil {
			if err := scoped.syncReversals(ctx, *reservation.RefundedPaymentID, result); err != nil {
				return err
			}
		}
		return scoped.queueRefundReceipt(ctx, result, false)
	})
	return result, err
}

// syncReversals records what a payment's reversal does beyond the cash, in
// the transaction that settled or linked it, once: to the credit balance it
// bought, and to the owed a usage invoice's payment paid
// (ledger.SyncUsageReversals). Revenue reads the reversal itself.
func (s *PaymentService) syncReversals(ctx context.Context, paymentID uuid.UUID, current *gen.BillingPayment) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	if err := s.adjustPurchasedUnits(ctx, mid.UUID(), paymentID, current.ID); err != nil {
		return err
	}
	if current.InvoiceID == nil && current.CheckoutSessionID != nil &&
		models.DerefStr(current.ReversalKind) == ReversalRefund && PaymentStatusSucceeded(StatusOf(current)) {
		if err := s.returnLateCheckoutCredit(ctx, mid.UUID(), paymentID, *current.CheckoutSessionID); err != nil {
			return err
		}
	}
	return ledger.SyncUsageReversals(ctx, s.db, mid.UUID(), paymentID, s.clock)
}

// returnLateCheckoutCredit gives back the wallet share once the card share of
// a checkout that fulfilled nothing has been refunded in full.
func (s *PaymentService) returnLateCheckoutCredit(ctx context.Context, merchantID, paymentID, checkoutID uuid.UUID) error {
	q := s.db.Gen(ctx)
	row, err := q.LockCheckoutSession(ctx, gen.LockCheckoutSessionParams{MerchantID: merchantID, ID: checkoutID})
	if err != nil {
		return err
	}
	if row.Status != string(billing.CheckoutSessionExpired) || row.CreditedAmount == 0 || row.PaymentID == nil || *row.PaymentID != paymentID {
		return nil
	}
	original, err := s.GetByID(ctx, paymentID)
	if err != nil {
		return err
	}
	refunds, err := s.ListRefunds(ctx, paymentID)
	if err != nil {
		return err
	}
	var settled int64
	for i := range refunds {
		refund := &refunds[i]
		if models.DerefStr(refund.ReversalKind) == ReversalRefund && PaymentStatusSucceeded(StatusOf(refund)) {
			settled -= refund.Amount
		}
	}
	if settled < original.Amount {
		return nil
	}
	attempt := models.DerefUUID(row.CollectionActionID)
	if row.CollectionID != nil {
		attempt = *row.CollectionID
	}
	return ledger.NewBook(q, merchantID, s.now).ReturnCheckoutCredit(ctx, row, attempt)
}

func (s *PaymentService) ValidateRefund(ctx context.Context, orig *gen.BillingPayment, amount int64) error {
	if orig == nil {
		return errors.New("original payment is required")
	}
	if amount <= 0 {
		return errors.New("refund amount must be > 0")
	}
	if !IsCharge(orig) || orig.Amount <= 0 {
		return errors.New("only a charge can be refunded")
	}
	// The rail sends back what it took; money the merchant received by hand
	// is returned by hand.
	if orig.Channel == string(models.ChannelManual) {
		return errors.New("a manual payment moved no money at a rail and is not refundable")
	}
	refundedTotal, err := s.GetRefundTotalByPaymentID(ctx, orig.ID)
	if err != nil {
		return fmt.Errorf("failed to calculate refunded total: %w", err)
	}
	if amount > orig.Amount {
		return fmt.Errorf("%w: refund amount cannot exceed original payment amount", ErrRefundExceedsPayment)
	}
	if refundedTotal > 0 {
		if amount+refundedTotal > orig.Amount {
			return fmt.Errorf("%w: refund total would exceed original payment (refunded %d of %d)", ErrRefundExceedsPayment, refundedTotal, orig.Amount)
		}
	}
	return nil
}

// ErrRefundExceedsPayment refuses a refund that would return more than its
// charge took.
var ErrRefundExceedsPayment = errors.New("refund exceeds the payment")

// PaymentStatusSucceeded reports a settled payment: a charge (no status) or
// a reversal that succeeded.
func PaymentStatusSucceeded(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "", PaymentStatusSucceededValue:
		return true
	default:
		return false
	}
}

func (s *PaymentService) LinkRefundedPayment(ctx context.Context, paymentID, originalPaymentID uuid.UUID) error {
	return s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.db.NewWithPgxTx(tx)
		scoped := NewPaymentService(d, s.clock)
		original, err := scoped.GetByID(ctx, originalPaymentID)
		if err != nil {
			return err
		}
		mid, err := merchant.Require(ctx)
		if err != nil {
			return err
		}
		if _, err := d.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: original.CustomerID}); err != nil {
			return err
		}
		if err := scoped.linkRefundedPayment(ctx, paymentID, originalPaymentID); err != nil {
			return err
		}
		refund, err := scoped.GetByID(ctx, paymentID)
		if err != nil {
			return err
		}
		return scoped.syncReversals(ctx, originalPaymentID, refund)
	})
}

// MarkRefundFailed releases a pending refund and returns the reservation it released.
func (s *PaymentService) MarkRefundFailed(ctx context.Context, id uuid.UUID) (*gen.BillingPayment, error) {
	payment, err := s.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	var released *gen.BillingPayment
	err = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.db.NewWithPgxTx(tx)
		scoped := NewPaymentService(d, s.clock)
		mid, err := merchant.Require(ctx)
		if err != nil {
			return err
		}
		q := d.Gen(ctx)
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: payment.CustomerID}); err != nil {
			return err
		}
		current, err := q.GetPaymentForChange(ctx, gen.GetPaymentForChangeParams{MerchantID: mid.UUID(), ID: id})
		if err != nil {
			return err
		}
		switch StatusOf(&current) {
		case PaymentStatusFailedValue:
			return nil
		case PaymentStatusPendingValue:
		default:
			return errors.New("only a pending refund can be released")
		}
		n, err := q.MarkRefundFailed(ctx, gen.MarkRefundFailedParams{MerchantID: mid.UUID(), ID: id})
		if err != nil {
			return err
		}
		if n != 1 {
			return errors.New("only a pending refund can be released")
		}
		released = &current
		return scoped.changed(ctx, mid.UUID(), id, &current)
	})
	if err != nil {
		return nil, err
	}
	return released, nil
}

// ApplyRefundAccessPolicy applies the same payment-scoped rule to imported,
// reconciled and notified refunds: it may revoke that payment's access, and
// never cancels its membership, which keeps renewing. Explicit OpenRails
// refunds retain their caller's access choice and do not use this policy.
func (s *PaymentService) ApplyRefundAccessPolicy(ctx context.Context, paymentID uuid.UUID) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	return s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txDB := s.db.NewWithPgxTx(tx)
		scoped := NewPaymentService(txDB, s.clock)
		original, err := scoped.GetByID(ctx, paymentID)
		if err != nil {
			return err
		}
		q := txDB.Gen(ctx)
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: original.CustomerID}); err != nil {
			return err
		}
		if _, err := q.LockPaymentSubscriptions(ctx, gen.LockPaymentSubscriptionsParams{MerchantID: mid.UUID(), PaymentID: paymentID}); err != nil {
			return err
		}
		if _, err := q.LockPaymentForRefund(ctx, gen.LockPaymentForRefundParams{MerchantID: mid.UUID(), PaymentID: paymentID}); err != nil {
			return err
		}
		total, err := scoped.GetSettledRefundTotalByPaymentID(ctx, paymentID)
		if err != nil {
			return err
		}
		revoke, waitForCredit, err := merchantconfig.ProviderRefundRevokes(ctx, txDB, total, original.Amount)
		if err != nil || !revoke {
			return err
		}
		return entitlements.NewEntitlementService(txDB, s.clock).RevokeRefundedPaymentAccess(ctx, paymentID, entitlements.RefundAccessPolicy{WaitForCredit: waitForCredit})
	})
}
