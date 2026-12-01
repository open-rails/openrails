package payments

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/convergejob"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/disputejob"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/money/books"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/paymentlog"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

const internalNMISubscriptionAttemptMetadataKey = "nmi_subscription_order_id"

// IsSettlementCandidate reports whether this row will land as a completed,
// positive, non-reversal charge — the shape the host settlement feed's enqueue
// trigger considers. An empty status is 'completed' (the column default), so it
// counts here exactly as it does in SQL.
func IsSettlementCandidate(p *models.Payment) bool {
	return p != nil && PaymentStatusSucceeded(p.Status) && p.Amount > 0 && p.RefundedPaymentID == nil
}

// resolveMoneyMovement enforces the money_movement marker where every payment
// row is minted. The settlement feed publishes on it alone, so a settlement
// candidate without one is refused, never defaulted: a host must not be told
// money arrived for a synthetic row.
func resolveMoneyMovement(p *models.Payment) (models.MoneyMovement, error) {
	switch {
	case p.MoneyMovement.Valid():
		return p.MoneyMovement, nil
	case p.MoneyMovement != models.MoneyMovementUndeclared:
		return "", fmt.Errorf("payment money_movement %q is not a known value", string(p.MoneyMovement))
	case IsSettlementCandidate(p):
		return "", errors.New("payment money_movement must be declared on a completed positive charge")
	default:
		return models.MoneyMovementNone, nil
	}
}

// paymentInsertParams maps a model onto the insert parameter set shared by
// CreatePayment and CreatePaymentIfNotExists (identical column lists).
func paymentInsertParams(p *models.Payment) (gen.CreatePaymentParams, error) {
	// The one place both inserts build their params, so every payment row
	// carries the canonical currency whatever rail produced it.
	currency := moneyutil.NormalizeCurrency(p.Currency)
	if currency == "" {
		return gen.CreatePaymentParams{}, fmt.Errorf("payment currency required")
	}
	discountMeta, err := models.ToJSONB(p.DiscountMetadata)
	if err != nil {
		return gen.CreatePaymentParams{}, err
	}
	meta, err := models.ToJSONB(p.Metadata)
	if err != nil {
		return gen.CreatePaymentParams{}, err
	}
	movement, err := resolveMoneyMovement(p)
	if err != nil {
		return gen.CreatePaymentParams{}, err
	}
	if p.Status == "" {
		return gen.CreatePaymentParams{}, fmt.Errorf("payment status required")
	}
	channel, rail := p.Channel, (*string)(nil)
	switch channel {
	case "", models.ChannelRail:
		if p.Rail == "" {
			return gen.CreatePaymentParams{}, fmt.Errorf("payment rail required")
		}
		channel, rail = models.ChannelRail, new(string(p.Rail))
	case models.ChannelManual:
		if p.Rail != "" || p.PspID != nil {
			return gen.CreatePaymentParams{}, fmt.Errorf("a manual payment names no rail or PSP")
		}
	default:
		return gen.CreatePaymentParams{}, fmt.Errorf("payment channel %q is not a known value", channel)
	}
	if p.InvoiceID == nil || *p.InvoiceID == uuid.Nil {
		return gen.CreatePaymentParams{}, fmt.Errorf("payment requires its invoice")
	}
	var quantity *int32
	if p.Quantity != nil {
		if *p.Quantity < 1 || *p.Quantity > math.MaxInt32 {
			return gen.CreatePaymentParams{}, fmt.Errorf("payment quantity %d is out of range", *p.Quantity)
		}
		q := int32(*p.Quantity) // #nosec G115 -- range checked above
		quantity = &q
	}
	return gen.CreatePaymentParams{
		ID:                p.ID,
		Channel:           string(channel),
		Rail:              rail,
		TransactionID:     p.TransactionID,
		Amount:            p.Amount,
		ListAmount:        p.ListAmount,
		Currency:          currency,
		Status:            p.Status,
		PspID:             p.PspID,
		SubscriptionID:    p.SubscriptionID,
		RefundedPaymentID: p.RefundedPaymentID,
		DiscountCode:      p.DiscountCode,
		DiscountReason:    p.DiscountReason,
		DiscountMetadata:  discountMeta,
		Metadata:          meta,
		PurchasedAt:       p.PurchasedAt,
		CreatedAt:         p.CreatedAt,
		CardBrand:         p.CardBrand,
		CardLast4:         p.CardLast4,
		CustomerID:        p.CustomerID,
		AttemptKind:       p.AttemptKind,
		FailureCode:       p.FailureCode,
		FailureReason:     p.FailureReason,
		ReversalKind:      p.ReversalKind,
		RefundReason:      refundReason(p),
		PaymentMethodID:   p.PaymentMethodID,
		TokenType:         p.TokenType,
		MoneyMovement:     string(movement),
		InvoiceID:         p.InvoiceID,
		Quantity:          quantity,
	}, nil
}

// refundReason is a refund row's reason: unknown when its writer named none.
func refundReason(p *models.Payment) *string {
	if p.ReversalKind == nil || *p.ReversalKind != ReversalRefund {
		return nil
	}
	if p.RefundReason != nil && billing.RefundReason(*p.RefundReason).Valid() {
		return p.RefundReason
	}
	unknown := string(billing.RefundUnknown)
	return &unknown
}

func (s *PaymentService) insert(ctx context.Context, payment *models.Payment) error {
	if err := db.EnsureCustomerRow(ctx, s.db.Qx(ctx), uuid.Nil, payment.CustomerID); err != nil {
		return err
	}
	params, err := paymentInsertParams(payment)
	if err != nil {
		return err
	}
	tid, terr := merchant.Require(ctx)
	if terr != nil {
		return terr
	}
	params.MerchantID = tid.UUID()
	// A charge on a rail names the account that took it.
	if params.PspID == nil && params.Channel == string(models.ChannelRail) {
		psp, perr := db.RequirePSPID(ctx)
		if perr != nil {
			return fmt.Errorf("create payment %s/%s: %w", payment.Rail, payment.TransactionID, perr)
		}
		params.PspID = &psp
	}
	rows, err := s.db.Gen(ctx).CreatePayment(ctx, params)
	if err != nil {
		return err
	}
	if rows < 1 {
		return errors.New("no rows affected")
	}
	if err := s.changed(ctx, params.MerchantID, params.ID, nil); err != nil {
		return err
	}
	if params.Amount > 0 && params.RefundedPaymentID == nil {
		if err := s.receive(ctx, params.MerchantID, params.ID); err != nil {
			return err
		}
	}
	if err := s.queueSaleMonitor(ctx, params); err != nil {
		return err
	}
	return convergejob.Queue(ctx, s.db, tid, payment.CustomerID)
}

// receive books the money a payment just stored brought, on the handle that
// stored it: in its transaction. The merchant's books start with the first.
func (s *PaymentService) receive(ctx context.Context, merchantID, paymentID uuid.UUID) error {
	q := s.db.Gen(ctx)
	// Stored now() stands for an unset purchase instant: read the row back.
	row, err := q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: merchantID, ID: paymentID})
	if err != nil {
		return err
	}
	if err := books.ReceivePayment(ctx, q, row); err != nil {
		return err
	}
	if _, ok := books.ReceiptOf(row); !ok {
		return nil
	}
	return books.Started(ctx, q, row.MerchantID, row.Currency, s.now())
}

// queueSaleMonitor re-evaluates the PSP's flagged dispute programs once a
// sale settled on it.
func (s *PaymentService) queueSaleMonitor(ctx context.Context, p gen.CreatePaymentParams) error {
	if p.PspID == nil || p.Status != PaymentStatusSucceededValue || p.Amount <= 0 || p.RefundedPaymentID != nil || p.MoneyMovement != string(models.MoneyMovementRail) {
		return nil
	}
	settled := p.PurchasedAt
	if settled.IsZero() {
		settled = s.now()
	}
	return disputejob.QueueMonitorIfFlagged(ctx, s.db, p.MerchantID, *p.PspID, settled)
}

func (s *PaymentService) CreateIfNotExists(ctx context.Context, payment *models.Payment) (bool, error) {
	if err := db.EnsureCustomerRow(ctx, s.db.Qx(ctx), uuid.Nil, payment.CustomerID); err != nil {
		return false, err
	}
	params, err := paymentInsertParams(payment)
	if err != nil {
		return false, err
	}
	tid, terr := merchant.Require(ctx)
	if terr != nil {
		return false, terr
	}
	params.MerchantID = tid.UUID()
	// A charge on a rail names the account that took it.
	if params.PspID == nil && params.Channel == string(models.ChannelRail) {
		psp, perr := db.RequirePSPID(ctx)
		if perr != nil {
			return false, fmt.Errorf("create payment %s/%s: %w", payment.Rail, payment.TransactionID, perr)
		}
		params.PspID = &psp
	}
	rows, err := s.db.Gen(ctx).CreatePaymentIfNotExists(ctx, gen.CreatePaymentIfNotExistsParams(params))
	if err != nil || rows == 0 {
		return false, err
	}
	if err := s.changed(ctx, params.MerchantID, params.ID, nil); err != nil {
		return false, err
	}
	if params.Amount > 0 && params.RefundedPaymentID == nil {
		if err := s.receive(ctx, params.MerchantID, params.ID); err != nil {
			return false, err
		}
	}
	if err := s.queueSaleMonitor(ctx, params); err != nil {
		return false, err
	}
	return true, convergejob.Queue(ctx, s.db, tid, payment.CustomerID)
}

func (s *PaymentService) GetByID(ctx context.Context, id uuid.UUID) (*models.Payment, error) {
	queryMerchant, queryScopeErr := merchant.Require(ctx)
	if queryScopeErr != nil {
		return nil, queryScopeErr
	}

	row, err := s.db.Gen(ctx).GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: queryMerchant.UUID(), ID: id})
	if err != nil {
		return nil, err
	}
	return models.PaymentFromGen(row)
}

// GetByIDWithDetails fetches a payment, its subscription and refunds.
func (s *PaymentService) GetByIDWithDetails(ctx context.Context, id uuid.UUID) (*models.Payment, []*models.Payment, error) {
	queryMerchant, queryScopeErr := merchant.Require(ctx)
	if queryScopeErr != nil {
		return nil, nil, queryScopeErr
	}

	q := s.db.Gen(ctx)
	row, err := q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: queryMerchant.UUID(), ID: id})
	if err != nil {
		return nil, nil, err
	}
	payment, err := models.PaymentFromGen(row)
	if err != nil {
		return nil, nil, err
	}
	// An invoice's payment names no price.
	if err := s.attachPaymentRelations(ctx, []*models.Payment{payment}); err != nil {
		return nil, nil, err
	}

	refundRows, err := q.ListRefundsForPayment(ctx, gen.ListRefundsForPaymentParams{MerchantID: queryMerchant.UUID(), RefundedPaymentID: &id})
	if err != nil {
		return nil, nil, err
	}
	refunds, err := models.PaymentsFromGen(refundRows)
	if err != nil {
		return nil, nil, err
	}
	if err := s.attachPaymentRelations(ctx, refunds); err != nil {
		return nil, nil, err
	}
	return payment, refunds, nil
}

// AttachRelations loads each payment's subscription.
func (s *PaymentService) AttachRelations(ctx context.Context, payments ...*models.Payment) error {
	return s.attachPaymentRelations(ctx, payments)
}

func (s *PaymentService) GetByUserID(ctx context.Context, userID string) ([]*models.Payment, error) {
	tid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	tsid, err := db.ResolveCustomerID(userID)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Gen(ctx).ListPaymentsByCustomer(ctx, gen.ListPaymentsByCustomerParams{MerchantID: tid.UUID(), CustomerID: tsid})
	if err != nil {
		return nil, err
	}
	return models.PaymentsFromGen(rows)
}

func (s *PaymentService) GetByPSPTransactionID(ctx context.Context, rail models.Rail, transactionID string) (*models.Payment, error) {
	return s.getByTransactionID(ctx, models.ChannelRail, rail, transactionID)
}

func (s *PaymentService) getByTransactionID(ctx context.Context, channel models.Channel, rail models.Rail, transactionID string) (*models.Payment, error) {
	transactionID = strings.TrimSpace(transactionID)
	if transactionID == "" {
		return nil, errors.New("provider transaction reference is required")
	}
	merchantID, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	params := gen.GetPaymentByPSPTransactionIDParams{MerchantID: merchantID.UUID(), Channel: string(channel), TransactionID: transactionID}
	if channel == models.ChannelRail {
		id, err := db.RequirePSPID(ctx)
		if err != nil {
			return nil, err
		}
		params.PspID, params.Rail = &id, new(string(rail))
	}
	row, err := s.db.Gen(ctx).GetPaymentByPSPTransactionID(ctx, params)
	if err != nil {
		return nil, err
	}
	return models.PaymentFromGen(row)
}

// ListRefunds returns every reversal row linked to paymentID, pending ones included.
func (s *PaymentService) ListRefunds(ctx context.Context, paymentID uuid.UUID) ([]*models.Payment, error) {
	queryMerchant, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Gen(ctx).ListRefundsForPayment(ctx, gen.ListRefundsForPaymentParams{MerchantID: queryMerchant.UUID(), RefundedPaymentID: &paymentID})
	if err != nil {
		return nil, err
	}
	return models.PaymentsFromGen(rows)
}

func (s *PaymentService) GetRefundTotalByPaymentID(ctx context.Context, paymentID uuid.UUID) (int64, error) {
	queryMerchant, queryScopeErr := merchant.Require(ctx)
	if queryScopeErr != nil {
		return 0, queryScopeErr
	}

	rows, err := s.db.Gen(ctx).ListRefundRowsForTotal(ctx, gen.ListRefundRowsForTotalParams{MerchantID: queryMerchant.UUID(), RefundedPaymentID: &paymentID})
	if err != nil {
		return 0, err
	}
	refunds := make([]refundTotalRow, 0, len(rows))
	for _, row := range rows {
		refunds = append(refunds, refundTotalRow{Amount: row.Amount, Status: string(row.Status)})
	}
	return effectiveRefundTotalFromLinkedRows(refunds), nil
}

// RefundTotals reports the completed reversals against each listed charge,
// net of won disputes, including those outside the page the charges came
// from. Reservation totals have a different contract.
func (s *PaymentService) RefundTotals(ctx context.Context, paymentIDs []uuid.UUID) (map[uuid.UUID]int64, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	totals := make(map[uuid.UUID]int64, len(paymentIDs))
	if len(paymentIDs) == 0 {
		return totals, nil
	}
	rows, err := s.db.Gen(ctx).GetPaymentRefundTotals(ctx, gen.GetPaymentRefundTotalsParams{MerchantID: mid.UUID(), PaymentIds: paymentIDs})
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		totals[row.PaymentID] = row.AmountRefunded
	}
	return totals, nil
}

func (s *PaymentService) linkRefundedPayment(ctx context.Context, paymentID, originalPaymentID uuid.UUID) error {
	queryMerchant, queryScopeErr := merchant.Require(ctx)
	if queryScopeErr != nil {
		return queryScopeErr
	}

	rows, err := s.db.Gen(ctx).LinkRefundedPayment(ctx, gen.LinkRefundedPaymentParams{MerchantID: queryMerchant.UUID(),
		ID:                paymentID,
		RefundedPaymentID: &originalPaymentID,
	})
	if err != nil {
		return err
	}
	if rows < 1 {
		return errors.New("no rows affected")
	}
	return nil
}

type refundTotalRow struct {
	Amount int64
	Status string
}

func effectiveRefundTotalFromLinkedRows(refunds []refundTotalRow) int64 {
	var total int64
	for _, refund := range refunds {
		if !RefundStatusCountsTowardTotal(refund.Status) {
			continue
		}
		total -= refund.Amount
	}
	if total < 0 {
		return 0
	}
	return total
}

func RefundStatusCountsTowardTotal(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "failed":
		return false
	default:
		return true
	}
}

func (s *PaymentService) GetRefundByAdminIdempotencyKey(ctx context.Context, originalPaymentID uuid.UUID, key string) (*models.Payment, error) {
	queryMerchant, queryScopeErr := merchant.Require(ctx)
	if queryScopeErr != nil {
		return nil, queryScopeErr
	}

	row, err := s.db.Gen(ctx).GetRefundByAdminIdempotencyKey(ctx, gen.GetRefundByAdminIdempotencyKeyParams{MerchantID: queryMerchant.UUID(),
		RefundedPaymentID: &originalPaymentID,
		IdemKey:           strings.TrimSpace(key),
	})
	if err != nil {
		return nil, err
	}
	return models.PaymentFromGen(row)
}

func (s *PaymentService) completeRefundReservation(ctx context.Context, reservationID uuid.UUID, refundTransactionID string, metadata map[string]any) error {
	queryMerchant, queryScopeErr := merchant.Require(ctx)
	if queryScopeErr != nil {
		return queryScopeErr
	}

	meta, err := models.ToJSONB(metadata)
	if err != nil {
		return err
	}
	old, err := s.before(ctx, queryMerchant.UUID(), reservationID)
	if err != nil {
		return err
	}
	rows, err := s.db.Gen(ctx).CompleteRefundReservation(ctx, gen.CompleteRefundReservationParams{MerchantID: queryMerchant.UUID(),
		ID:            reservationID,
		TransactionID: refundTransactionID,
		Metadata:      meta,
		SettledAt:     s.now(),
	})
	if err != nil {
		return err
	}
	if rows < 1 {
		return errors.New("no rows affected")
	}
	return s.changed(ctx, queryMerchant.UUID(), reservationID, old)
}

// GetByNMISubscriptionOrder reads the attempt an NMI subscription order
// reference names.
func (s *PaymentService) GetByNMISubscriptionOrder(ctx context.Context, orderID string) (*models.Payment, error) {
	mid, pspID, err := s.pspScope(ctx)
	if err != nil {
		return nil, err
	}
	row, err := s.db.Gen(ctx).GetPaymentByNMISubscriptionOrder(ctx, gen.GetPaymentByNMISubscriptionOrderParams{MerchantID: mid, PspID: pspID, OrderID: strings.TrimSpace(orderID)})
	if err != nil {
		return nil, err
	}
	return models.PaymentFromGen(row)
}

// GetByStripeInvoice reads the payment a Stripe invoice settled.
func (s *PaymentService) GetByStripeInvoice(ctx context.Context, invoiceID string) (*models.Payment, error) {
	mid, pspID, err := s.pspScope(ctx)
	if err != nil {
		return nil, err
	}
	row, err := s.db.Gen(ctx).GetPaymentByStripeInvoice(ctx, gen.GetPaymentByStripeInvoiceParams{MerchantID: mid, PspID: pspID, InvoiceID: strings.TrimSpace(invoiceID)})
	if err != nil {
		return nil, err
	}
	return models.PaymentFromGen(row)
}

func (s *PaymentService) pspScope(ctx context.Context) (uuid.UUID, uuid.UUID, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	pspID, err := db.RequirePSPID(ctx)
	return mid.UUID(), pspID, err
}

func (s *PaymentService) completeProviderAttempt(ctx context.Context, attemptID uuid.UUID, providerTransactionID string, metadata map[string]any) error {
	queryMerchant, queryScopeErr := merchant.Require(ctx)
	if queryScopeErr != nil {
		return queryScopeErr
	}

	meta, err := models.ToJSONB(metadata)
	if err != nil {
		return err
	}
	old, err := s.before(ctx, queryMerchant.UUID(), attemptID)
	if err != nil {
		return err
	}
	rows, err := s.db.Gen(ctx).CompleteProviderAttempt(ctx, gen.CompleteProviderAttemptParams{MerchantID: queryMerchant.UUID(),
		ID:            attemptID,
		TransactionID: strings.TrimSpace(providerTransactionID),
		Metadata:      meta,
	})
	if err != nil {
		return err
	}
	if rows < 1 {
		return errors.New("no rows affected")
	}
	if err := s.changed(ctx, queryMerchant.UUID(), attemptID, old); err != nil {
		return err
	}
	// The attempt settled at the rail: its money is booked, and it is a sale
	// on its PSP.
	if err := s.receive(ctx, queryMerchant.UUID(), attemptID); err != nil {
		return err
	}
	settled, err := s.db.Gen(ctx).GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: queryMerchant.UUID(), ID: attemptID})
	if err != nil {
		return err
	}
	if settled.PspID == nil || settled.Amount <= 0 || settled.RefundedPaymentID != nil {
		return nil
	}
	return disputejob.QueueMonitorIfFlagged(ctx, s.db, queryMerchant.UUID(), *settled.PspID, settled.PurchasedAt)
}

// completeProviderAttemptInPlace books no money: the real charge row did.
func (s *PaymentService) completeProviderAttemptInPlace(ctx context.Context, attemptID uuid.UUID, metadata map[string]any) error {
	queryMerchant, queryScopeErr := merchant.Require(ctx)
	if queryScopeErr != nil {
		return queryScopeErr
	}

	meta, err := models.ToJSONB(metadata)
	if err != nil {
		return err
	}
	old, err := s.before(ctx, queryMerchant.UUID(), attemptID)
	if err != nil {
		return err
	}
	rows, err := s.db.Gen(ctx).CompleteProviderAttemptInPlace(ctx, gen.CompleteProviderAttemptInPlaceParams{MerchantID: queryMerchant.UUID(),
		ID:       attemptID,
		Metadata: meta,
	})
	if err != nil {
		return err
	}
	if rows < 1 {
		return errors.New("no rows affected")
	}
	return s.changed(ctx, queryMerchant.UUID(), attemptID, old)
}

// ListPage is one page of payments, newest first.
func (s *PaymentService) ListPage(ctx context.Context, p billing.PaymentListParams) (billing.ListPage[*models.Payment], error) {
	var out billing.ListPage[*models.Payment]
	mid, err := merchant.Require(ctx)
	if err != nil {
		return out, err
	}
	if p.IDs != nil {
		rows, err := s.db.Gen(ctx).ListPaymentsByIDs(ctx, gen.ListPaymentsByIDsParams{MerchantID: mid.UUID(), Ids: uuidutil.Of(p.IDs)})
		if err != nil {
			return out, err
		}
		if out.Items, err = models.PaymentsFromGen(rows); err != nil {
			return out, err
		}
		return out, s.attachPaymentRelations(ctx, out.Items)
	}
	limit, err := pagination.Limit(p.PageRequest)
	if err != nil {
		return out, err
	}
	afterAt, afterID, err := pagination.After(p.PageRequest.Cursor)
	if err != nil {
		return out, err
	}
	params := gen.ListPaymentsPageParams{MerchantID: mid.UUID(), AfterAt: afterAt, AfterID: afterID, RowLimit: pagination.Fetch(limit)}
	if !p.CustomerID.IsZero() {
		id := p.CustomerID.UUID()
		params.CustomerID = &id
	}
	if !p.SubscriptionID.IsZero() {
		id := p.SubscriptionID.UUID()
		params.SubscriptionID = &id
	}
	if !p.InvoiceID.IsZero() {
		id := p.InvoiceID.UUID()
		params.InvoiceID = &id
	}
	if p.Status != "" {
		status := string(p.Status)
		params.Status = &status
	}
	if p.Rail != "" {
		params.Rail = (*string)(&p.Rail)
	}
	if p.TransactionID != "" {
		params.TransactionID = &p.TransactionID
	}
	if p.Kind != "" {
		kind := string(p.Kind)
		params.Kind = &kind
	}
	rows, err := s.db.Gen(ctx).ListPaymentsPage(ctx, params)
	if err != nil {
		return out, err
	}
	payments, err := models.PaymentsFromGen(rows)
	if err != nil {
		return out, err
	}
	out = pagination.Cut(payments, limit, func(p *models.Payment) any { return pagination.TimeID{At: p.CreatedAt, ID: p.ID} })
	return out, s.attachPaymentRelations(ctx, out.Items)
}

// attachPaymentRelations attaches subscriptions in one batched lookup.
// Purchased terms belong to invoice lines, not to a payment-wide price.
func (s *PaymentService) attachPaymentRelations(ctx context.Context, payments []*models.Payment) error {
	queryMerchant, queryScopeErr := merchant.Require(ctx)
	if queryScopeErr != nil {
		return queryScopeErr
	}

	if len(payments) == 0 {
		return nil
	}
	subIDs := make([]uuid.UUID, 0, len(payments))
	seenSub := map[uuid.UUID]bool{}
	for _, p := range payments {
		if p.SubscriptionID != nil && !seenSub[*p.SubscriptionID] {
			seenSub[*p.SubscriptionID] = true
			subIDs = append(subIDs, *p.SubscriptionID)
		}
	}

	q := s.db.Gen(ctx)
	subs := map[uuid.UUID]*models.Subscription{}
	if len(subIDs) > 0 {
		rows, err := q.ListSubscriptionsByIDs(ctx, gen.ListSubscriptionsByIDsParams{MerchantID: queryMerchant.UUID(), Ids: subIDs})
		if err != nil {
			return err
		}
		for _, row := range rows {
			sub, err := models.SubscriptionFromGen(row)
			if err != nil {
				return err
			}
			subs[sub.ID] = sub
		}
	}
	for _, p := range payments {
		if p.SubscriptionID != nil {
			p.Subscription = subs[*p.SubscriptionID]
		}
	}
	return nil
}

func (s *PaymentService) GetLatestChargeBySubscriptionID(ctx context.Context, subscriptionID uuid.UUID) (*models.Payment, error) {
	queryMerchant, queryScopeErr := merchant.Require(ctx)
	if queryScopeErr != nil {
		return nil, queryScopeErr
	}

	row, err := s.db.Gen(ctx).GetLatestChargeBySubscriptionID(ctx, gen.GetLatestChargeBySubscriptionIDParams{MerchantID: queryMerchant.UUID(), SubscriptionID: &subscriptionID})
	if err != nil {
		return nil, err
	}
	return models.PaymentFromGen(row)
}

// GetSolanaPeriodPaidAmount reads real charges for this subscription's paid period.
// A no-transfer period has no charge rows and returns zero, never a list price.
func (s *PaymentService) GetSolanaPeriodPaidAmount(ctx context.Context, subscriptionID uuid.UUID, periodStart time.Time, currency string) (int64, error) {
	queryMerchant, err := merchant.Require(ctx)
	if err != nil {
		return 0, err
	}
	pspID, err := db.RequirePSPID(ctx)
	if err != nil {
		return 0, err
	}
	return s.db.Gen(ctx).GetSolanaPeriodPaidAmount(ctx, gen.GetSolanaPeriodPaidAmountParams{
		MerchantID: queryMerchant.UUID(), PspID: pspID, SubscriptionID: subscriptionID,
		PeriodStart: periodStart.UTC().Format(time.RFC3339), Currency: moneyutil.NormalizeCurrency(currency),
	})
}

func (s *PaymentService) markFailed(ctx context.Context, id uuid.UUID) error {
	queryMerchant, queryScopeErr := merchant.Require(ctx)
	if queryScopeErr != nil {
		return queryScopeErr
	}

	old, err := s.before(ctx, queryMerchant.UUID(), id)
	if err != nil || old == nil {
		return err
	}
	if err := s.db.Gen(ctx).MarkPaymentFailed(ctx, gen.MarkPaymentFailedParams{MerchantID: queryMerchant.UUID(), ID: id}); err != nil {
		return err
	}
	return s.changed(ctx, queryMerchant.UUID(), id, old)
}

// before is a payment as it stands before a write changes it, locked; nil
// when there is none.
func (s *PaymentService) before(ctx context.Context, merchantID, id uuid.UUID) (*gen.BillingPayment, error) {
	row, err := s.db.Gen(ctx).GetPaymentForChange(ctx, gen.GetPaymentForChangeParams{MerchantID: merchantID, ID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// changed keeps what a write of payment id changed (paymentlog.Changed): old
// is the row before it, nil for an insert.
func (s *PaymentService) changed(ctx context.Context, merchantID, id uuid.UUID, old *gen.BillingPayment) error {
	q := s.db.Gen(ctx)
	row, err := q.GetPaymentForChange(ctx, gen.GetPaymentForChangeParams{MerchantID: merchantID, ID: id})
	if err != nil {
		return fmt.Errorf("read payment %s: %w", id, err)
	}
	return paymentlog.Changed(ctx, q, old, &row)
}
