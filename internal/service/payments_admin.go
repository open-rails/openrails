package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"strings"
	"time"

	"github.com/ccoveille/go-safecast/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// ListPayments lists one page of the merchant's payments, newest first.
func (s *Service) ListPayments(ctx context.Context, params billing.PaymentListParams) (billing.ListPage[billing.Payment], error) {
	var empty billing.ListPage[billing.Payment]
	params.Rail = billing.Rail(strings.TrimSpace(string(params.Rail)))
	params.TransactionID = strings.TrimSpace(params.TransactionID)
	switch params.Status {
	case "", billing.PaymentPending, billing.PaymentSucceeded, billing.PaymentFailed, billing.PaymentRefunded, billing.PaymentPartiallyRefunded:
	default:
		return empty, api.Coded(billing.CodeInvalidQuery, "status is invalid").WithParam("status")
	}
	switch params.Kind {
	case "", billing.PaymentCharge, billing.PaymentRefund, billing.PaymentChargeback, billing.PaymentDisputeReversal:
	default:
		return empty, api.Coded(billing.CodeInvalidQuery, "kind is invalid").WithParam("kind")
	}
	ids, err := pagination.IDs("ids", params.IDs)
	if err != nil {
		return empty, err
	}
	params.IDs = ids
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return empty, err
	}
	defer release()
	page, err := s.rt.PaymentService.ListPage(ctx, params)
	if err != nil {
		return empty, err
	}
	charges := make([]uuid.UUID, 0, len(page.Items))
	for _, p := range page.Items {
		if p.Amount > 0 && p.RefundedPaymentID == nil {
			charges = append(charges, p.ID)
		}
	}
	refunded, err := s.rt.PaymentService.NetReversedTotals(ctx, charges)
	if err != nil {
		return empty, err
	}
	out := billing.ListPage[billing.Payment]{Items: make([]billing.Payment, 0, len(page.Items)), HasMore: page.HasMore, Next: page.Next}
	for i := range page.Items {
		p := &page.Items[i]
		payment, err := PaymentRefunded(p, refunded[p.ID])
		if err != nil {
			return empty, err
		}
		out.Items = append(out.Items, payment)
	}
	customers := make([]billing.CustomerID, len(out.Items))
	for i, p := range out.Items {
		customers[i] = p.CustomerID
	}
	contacts := s.CustomerContacts(ctx, customers)
	for i := range out.Items {
		out.Items[i].CustomerContact = contacts[out.Items[i].CustomerID]
	}
	return out, nil
}

// RecordExternalPaymentView records money received outside OpenRails and
// returns its wire view, including any recorded refunds on replay.
func (s *Service) RecordExternalPaymentView(ctx context.Context, params billing.RecordExternalPaymentParams) (*billing.Payment, error) {
	params.TransactionID = strings.TrimSpace(params.TransactionID)
	switch {
	case params.InvoiceID.IsZero():
		return nil, api.Coded(billing.CodeInvalidParam, "invoice_id required").WithParam("invoice_id")
	case !params.Amount.Valid() || params.Amount.Sign() <= 0:
		return nil, api.Coded(billing.CodeInvalidParam, "amount must be positive").WithParam("amount")
	case params.TransactionID == "" || len(params.TransactionID) > 255 || cardguard.ContainsPAN(params.TransactionID):
		return nil, api.Coded(billing.CodeInvalidParam, "transaction_id of 1-255 bytes without card data is required").WithParam("transaction_id")
	case params.PaidAt != nil && params.PaidAt.After(s.now().Add(time.Minute)):
		return nil, api.Coded(billing.CodeInvalidParam, "paid_at must not be in the future").WithParam("paid_at")
	}
	payment, _, err := s.RecordPayment(ctx, params)
	switch {
	case err == nil:
	case db.IsNotFound(err):
		return nil, api.Coded(billing.CodeResourceNotFound, "invoice not found").WithParam("invoice_id")
	case errors.Is(err, billing.ErrIdempotencyKeyReused):
		return nil, api.Coded(billing.CodeIdempotencyKeyReused, "transaction_id was already recorded with other terms")
	default:
		return nil, err
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	full, refunds, err := s.rt.PaymentService.GetByIDWithDetails(ctx, payment.ID)
	if err != nil {
		return nil, err
	}
	if refunds == nil {
		refunds = []gen.BillingPayment{}
	}
	out, err := s.paymentView(ctx, full, refunds)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// GetPayment reads one payment with its refunds.
func (s *Service) GetPayment(ctx context.Context, id billing.PaymentID) (*billing.Payment, error) {
	if id.IsZero() {
		return nil, api.Coded(billing.CodeInvalidParam, "invalid payment id").WithParam("id")
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	payment, refunds, err := s.rt.PaymentService.GetByIDWithDetails(ctx, id.UUID())
	if err != nil {
		return nil, api.Coded(billing.CodeResourceNotFound, "payment not found")
	}
	if refunds == nil {
		refunds = []gen.BillingPayment{}
	}
	out, err := s.paymentView(ctx, payment, refunds)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// RefundPayment refunds a charge through its rail under idempotencyKey: the
// refund, settled once its provider confirmed it, else pending while its
// durable intent finishes it.
func (s *Service) RefundPayment(ctx context.Context, idempotencyKey string, id billing.PaymentID, req billing.RefundPaymentParams) (*billing.Payment, bool, error) {
	if id.IsZero() {
		return nil, false, api.Coded(billing.CodeInvalidParam, "invalid payment ID")
	}
	if err := validateRefund(req); err != nil {
		return nil, false, err
	}
	key, err := RequireIdempotencyKey(idempotencyKey)
	if err != nil {
		return nil, false, err
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, false, err
	}
	defer release()
	refund, settled, err := s.ExecuteRefund(ctx, id.UUID(), req, key)
	if err != nil {
		s.Log.WarnContext(ctx, "admin refund request failed", logx.Err(err), "payment_id", id.UUID())
		return nil, false, err
	}
	out, err := PaymentRefunded(refund, 0)
	if err != nil {
		return nil, false, err
	}
	return &out, settled, nil
}

// validateRefund requires an exact amount in the payment's currency or the
// full remaining refundable amount, not both.
func validateRefund(req billing.RefundPaymentParams) error {
	switch {
	case req.Full && req.Amount != "" && !req.Amount.IsZero():
		return api.Coded(billing.CodeInvalidParam, "amount and full are mutually exclusive").WithParam("amount")
	case !req.Full && (!req.Amount.Valid() || req.Amount.Sign() <= 0):
		return api.Coded(billing.CodeInvalidParam, "amount must be a positive decimal amount, or full must be true").WithParam("amount")
	case req.RefundReason != "" && !req.RefundReason.Valid():
		return api.Coded(billing.CodeInvalidParam, "refund_reason is not a refund reason").WithParam("refund_reason")
	case req.RefundReason == billing.RefundOverpayment:
		return api.Coded(billing.CodeInvalidParam, "refund_reason overpayment is OpenRails' own, for what a payment brought beyond what was due").WithParam("refund_reason")
	}
	return nil
}

func adminRefundLockKey(paymentID string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte("admin_refund:" + paymentID))
	// Mask to 63 bits so the FNV hash is always a non-negative int64. Advisory-lock
	// keys are opaque, so dropping the top bit is harmless and avoids any overflow.
	key, _ := safecast.Convert[int64](h.Sum64() & math.MaxInt64)
	return key
}

// ExecuteRefund refunds a charge under idempotencyKey through the
// destructive-action admission, the reservation and the provider intent:
// the refund, settled once its provider confirmed it, else pending while
// its durable intent finishes it.
func (s *Service) ExecuteRefund(ctx context.Context, paymentID uuid.UUID, req billing.RefundPaymentParams, idempotencyKey string) (*gen.BillingPayment, bool, error) {
	if s.rt.DB == nil {
		// The provider-side mutation rides the intent ledger, which lives in
		// the database; without one there is nothing durable to execute.
		return nil, false, errors.New("refund ledger unavailable: runtime has no database")
	}
	command, err := s.RefundCommand(ctx, paymentID, req, idempotencyKey)
	if err != nil {
		return nil, false, err
	}
	if s.rt.DestructiveAdmissions == nil {
		return nil, false, errors.New("destructive refund admission is not wired")
	}
	if prior, found, err := s.preparedRefundReplay(ctx, paymentID, idempotencyKey); err != nil {
		return nil, false, err
	} else if found {
		return s.issuePreparedRefund(ctx, prior)
	}
	ctx, action, err := destructive.AdmitCommand(ctx, s.rt.DestructiveAdmissions, command)
	if errors.Is(err, destructive.ErrConflict) {
		return nil, false, s.admittedKeyReused(ctx, paymentID, idempotencyKey, command, err)
	}
	if err != nil {
		return nil, false, err
	}
	var prepared *adminRefundPrepared
	callbackCompleted := false
	err = s.rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		mid, err := merchant.Require(ctx)
		if err != nil {
			return err
		}
		q := gen.New(tx)
		// Acquire locks in canonical order (LockCustomerForSpend -> LockInvoice ->
		// LockAdminRefund) when the payment belongs to an invoice so standalone
		// refunds serialize cleanly with concurrent credit note issuance.
		if pmt, err := q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: mid.UUID(), ID: paymentID}); err == nil && pmt.InvoiceID != nil {
			if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: pmt.CustomerID}); err != nil {
				return fmt.Errorf("lock customer for refund: %w", err)
			}
			if _, err := q.LockInvoice(ctx, gen.LockInvoiceParams{MerchantID: mid.UUID(), ID: *pmt.InvoiceID}); err != nil && !db.IsNotFound(err) {
				return fmt.Errorf("lock invoice for refund: %w", err)
			}
		} else if err != nil && !db.IsNotFound(err) {
			return fmt.Errorf("load payment for refund lock: %w", err)
		}
		if err := q.LockAdminRefund(ctx, adminRefundLockKey(paymentID.String())); err != nil {
			return fmt.Errorf("lock refund: %w", err)
		}
		txDB := s.rt.DB.NewWithPgxTx(tx)
		paymentService := payments.NewPaymentService(txDB, s.rt.Clock)
		result, err := s.prepareRefund(ctx, txDB, paymentService, paymentID, req, idempotencyKey, nil, uuid.Nil)
		if err != nil {
			return err
		}
		prepared = result
		callbackCompleted = true
		return nil
	})
	if err != nil {
		outcome := destructive.OutcomeNoEffect
		if callbackCompleted && !errors.Is(err, pgx.ErrTxCommitRollback) {
			outcome = destructive.OutcomeUncertain
		}
		writeCtx, cancel := intents.LedgerWriteContext(ctx)
		defer cancel()
		return nil, false, errors.Join(err, s.rt.DestructiveAdmissions.Finish(writeCtx, action.MerchantID, action.ID, outcome, ""))
	}
	// Its reservation and operation committed; it has not run.
	if err := failpoint.Hit(ctx, failpoint.Site{Point: failpoint.Committed, Kind: intents.TypeRefund, Operation: prepared.intentID}); err != nil {
		return nil, false, err
	}
	return s.issuePreparedRefund(ctx, prepared)
}

// checkAdminRefundRail refuses a new refund whose rail cannot execute it,
// before anything is reserved. Provider credentials are resolved outside the
// reservation transaction: custody loads commit independently. A replay of an
// accepted key skips the check and reports the recorded refund.
func (s *Service) checkRefundRail(ctx context.Context, paymentID uuid.UUID, idempotencyKey string) error {
	paymentService := payments.NewPaymentService(s.rt.DB, s.rt.Clock)
	if _, err := paymentService.GetRefundByAdminIdempotencyKey(ctx, paymentID, idempotencyKey); err == nil {
		return nil
	} else if !db.IsNotFound(err) {
		return fmt.Errorf("load existing refund request: %w", err)
	}
	payment, err := paymentService.GetByID(ctx, paymentID)
	if err != nil {
		return api.Coded(billing.CodeResourceNotFound, "payment not found").WithParam("payment")
	}

	rail := payments.RailOf(payment)
	if rail == models.RailCCBill {
		// RefundCommand checks what DataLink can refund, then its login.
		return nil
	}
	checker, ok := rails.As[rails.RefundReadinessChecker](s.rt.Rails, rail)
	if !ok {
		return api.Coded(billing.CodeRefundUnsupported, fmt.Sprintf("refunds not supported for rail: %s", rail))
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	target := rails.PSPTarget{MerchantID: mid, Rail: rail}
	if payment.PspID != nil {
		target.ID = *payment.PspID
	}
	if err := checker.CheckRefundReady(ctx, target); err != nil {
		s.Log.WarnContext(ctx, "refund rail unavailable", logx.Err(err), "payment_id", paymentID, "rail", rail)
		return api.Coded(billing.CodeRefundRailUnavailable, strings.TrimSuffix(err.Error(), ": "+rails.ErrAccountNotArmed.Error()))
	}
	return nil
}

type adminRefundPrepared struct {
	reservationID uuid.UUID
	intentID      uuid.UUID
}

// invoiceCreditNoteRefundCeiling returns the remaining refundable ceiling for a
// payment belonging to an invoice that already has one or more credit notes:
// max(invoice.Total - SUM(prior credit notes) - standalone non-CN refunds, 0).
// Returns (0, false, nil) when the payment has no invoice or the invoice has no
// credit notes.
func invoiceCreditNoteRefundCeiling(ctx context.Context, q *gen.Queries, merchantID, paymentID uuid.UUID, invoiceID *uuid.UUID) (int64, bool, error) {
	if invoiceID == nil {
		return 0, false, nil
	}
	priorCN, err := q.SumCreditNotesByInvoice(ctx, gen.SumCreditNotesByInvoiceParams{MerchantID: merchantID, InvoiceID: *invoiceID})
	if err != nil {
		return 0, false, err
	}
	if priorCN <= 0 {
		return 0, false, nil
	}
	inv, err := q.GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: merchantID, ID: *invoiceID})
	if err != nil {
		return 0, false, err
	}
	standalone, err := q.SumStandaloneRefundsByInvoice(ctx, gen.SumStandaloneRefundsByInvoiceParams{MerchantID: merchantID, InvoiceID: *invoiceID})
	if err != nil {
		return 0, false, err
	}
	failedUnwindCash, err := q.SumFailedPrepaidCreditNoteRefunds(ctx, gen.SumFailedPrepaidCreditNoteRefundsParams{MerchantID: merchantID, InvoiceID: *invoiceID, PaymentID: paymentID})
	if err != nil {
		return 0, false, err
	}
	return max(inv.Total-(priorCN-failedUnwindCash)-standalone, 0), true, nil
}

// refundAmountCents converts a refund amount at the payment's currency scale to
// the provider minor amount, exactly: a sub-minor remainder or an unregistered
// currency is an error, never rounded or guessed.
func refundAmountCents(currency string, amountNative int64) (moneyutil.Cents, error) {
	cents, err := moneyutil.NativeToRailMinorExact(currency, amountNative)
	if err != nil {
		return 0, fmt.Errorf("refund amount must be a whole number of minor units: %w", err)
	}
	return cents, nil
}

func (s *Service) prepareRefund(ctx context.Context, txDB *db.DB, paymentService *payments.PaymentService, paymentID uuid.UUID, req billing.RefundPaymentParams, idempotencyKey string, taxReversedOverride *int64, duplicateResolutionID uuid.UUID) (*adminRefundPrepared, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	payment, err := paymentService.GetByID(ctx, paymentID)
	if err != nil {
		return nil, api.Coded(billing.CodeResourceNotFound, "payment not found").WithParam("payment")
	}
	if existing, err := paymentService.GetRefundByAdminIdempotencyKey(ctx, paymentID, idempotencyKey); err == nil {
		if duplicateResolutionID != uuid.Nil || !adminRefundMatchesRequest(existing, req) {
			return nil, refundKeyReused(existing)
		}
		intent, err := txDB.Gen(ctx).GetActionByIdempotencyKey(ctx, gen.GetActionByIdempotencyKeyParams{
			MerchantID: mid.UUID(), IdempotencyKey: intents.RefundIdempotencyKey(paymentID, idempotencyKey),
		})
		if err == nil && (intent.PaymentID == nil || *intent.PaymentID != paymentID) {
			err = pgx.ErrNoRows
		}
		if err != nil {
			return nil, fmt.Errorf("load refund intent: %w", err)
		}
		return &adminRefundPrepared{reservationID: existing.ID, intentID: intent.ID}, nil
	} else if !db.IsNotFound(err) {
		return nil, fmt.Errorf("load existing refund request: %w", err)
	}
	if !payments.IsCharge(payment) || payment.Amount <= 0 {
		return nil, api.Coded(billing.CodePaymentNotRefundable, "only a positive charge can be refunded")
	}
	maxRefundable, err := paymentService.RefundRoom(ctx, payment)
	if err != nil {
		return nil, fmt.Errorf("load refundable amount: %w", err)
	}
	invCeiling, hasInvCeiling, err := invoiceCreditNoteRefundCeiling(ctx, txDB.Gen(ctx), mid.UUID(), paymentID, payment.InvoiceID)
	if err != nil {
		return nil, fmt.Errorf("load invoice credit note ceiling: %w", err)
	}
	refunded := payment.Amount - maxRefundable
	if hasInvCeiling && invCeiling < maxRefundable {
		maxRefundable = invCeiling
	}
	var amount int64
	if req.Full {
		if amount = maxRefundable; amount <= 0 {
			if hasInvCeiling && invCeiling <= 0 {
				return nil, api.Coded(billing.CodePaymentNotRefundable, "payment has no remaining refundable amount after credit notes")
			}
			return nil, api.Coded(billing.CodePaymentNotRefundable, "payment has no remaining refundable amount")
		}
	} else if amount, err = moneyutil.ParseMoney(payment.Currency, req.Amount); err != nil {
		return nil, api.Coded(billing.CodeInvalidParam, err.Error()).WithParam("amount")
	} else if hasInvCeiling && amount > invCeiling {
		return nil, api.Coded(billing.CodePaymentNotRefundable, "refund amount exceeds remaining creditable invoice balance after prior credit notes")
	}
	if err := paymentService.ValidateRefund(ctx, payment, amount); err != nil {
		return nil, api.Coded(billing.CodePaymentNotRefundable, err.Error())
	}
	amountCents, err := refundAmountCents(payment.Currency, amount)
	if err != nil {
		return nil, api.Coded(billing.CodeInvalidParam, err.Error()).WithParam("amount")
	}

	rail := payments.RailOf(payment)
	var ccbillTarget string
	if rail == models.RailCCBill {
		if ccbillTarget, err = intents.CCBillRefundTarget(ctx, txDB.Gen(ctx), payment, amount, refunded); err != nil {
			return nil, ccbillRefundRefusal(err)
		}
	}
	var stripeRefundTargetID string
	if rail == models.RailStripe {
		refundTargetID, err := rails.ResolveStripeRefundTarget(payment)
		if err != nil {
			return nil, api.Coded(billing.CodePaymentNotRefundable, "payment cannot be refunded: "+err.Error())
		}
		stripeRefundTargetID = refundTargetID
	}

	taxReversed := taxReversedOverride
	if taxReversed == nil && payment.InvoiceID != nil {
		inv, err := txDB.Gen(ctx).GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: mid.UUID(), ID: *payment.InvoiceID})
		if err != nil && !db.IsNotFound(err) {
			return nil, fmt.Errorf("load invoice for refund tax reversal: %w", err)
		}
		if err == nil {
			invTaxTotal := inv.TaxAmount + inv.TaxInclusiveAmount
			if invTaxTotal > 0 {
				sums, err := txDB.Gen(ctx).SumInvoiceTaxReversed(ctx, gen.SumInvoiceTaxReversedParams{MerchantID: mid.UUID(), InvoiceID: inv.ID})
				if err != nil {
					return nil, fmt.Errorf("sum invoice tax reversed: %w", err)
				}
				priorTaxReversed := sums.CnTaxReversed + sums.CnTaxInclusiveReversed + sums.StandaloneRefundTaxReversed
				priorGrossReversed := sums.CnGrossReversed + sums.StandaloneRefundGross
				remTax := max(invTaxTotal-priorTaxReversed, 0)
				rev := tax.ProRataGrossTaxReversal(amount, inv.Total, invTaxTotal, priorGrossReversed, remTax, tax.MinorUnitStep(inv.Currency))
				taxReversed = &rev
			}
		}
	}

	reservationMetadata := adminRefundMetadata(idempotencyKey, req, amount, "pending", "")
	if duplicateResolutionID != uuid.Nil {
		reservationMetadata[payments.DuplicateResolutionRefundMetadata] = duplicateResolutionID.String()
	}
	reservation, err := paymentService.ReserveRefundWithTax(ctx, paymentID, adminRefundReservationTransactionID(paymentID, idempotencyKey), amount, adminRefundReason(req), reservationMetadata, taxReversed)
	if err != nil {
		return nil, fmt.Errorf("reserve refund: %w", err)
	}
	if payment.PspID == nil {
		return nil, api.Coded(billing.CodeRefundUnsupported, "payment carries no PSP; it cannot be refunded on a rail")
	}
	providerTarget, providerTransaction := payment.TransactionID, ""
	switch rail {
	case models.RailStripe:
		providerTarget = stripeRefundTargetID
	case models.RailCCBill:
		providerTarget, providerTransaction = ccbillTarget, payment.TransactionID
	}
	intentType, provider, intentKey, err := intents.RefundIntentFor(payment, idempotencyKey)
	if err != nil {
		return nil, err
	}
	custID := payment.CustomerID
	refundAmt := amount
	intent, err := intents.NewStore(txDB).Enqueue(ctx, intents.EnqueueParams{
		MerchantID: mid.UUID(), Provider: provider, IntentType: intentType,
		SubscriptionID: payment.SubscriptionID, PaymentID: &payment.ID,
		CustomerID: &custID, InvoiceID: payment.InvoiceID, PaymentMethodID: payment.PaymentMethodID,
		Amount: &refundAmt, Currency: payment.Currency, PspID: *payment.PspID,
		Payload: intents.RefundPayload{OriginalPaymentID: payment.ID, ReservationID: reservation.ID,
			AmountCents: amountCents, Currency: payment.Currency, Reason: strings.TrimSpace(req.Reason), KeepAccess: req.KeepAccess,
			ProviderTarget: providerTarget, ProviderTransactionID: providerTransaction},
		IdempotencyKey: intentKey, NextAttemptAt: s.rt.Clock.Now(),
		Origin: intents.OriginAdmin, OriginReason: "admin refund request", Inline: true,
	})
	if err != nil {
		return nil, fmt.Errorf("enqueue refund intent: %w", err)
	}
	return &adminRefundPrepared{reservationID: reservation.ID, intentID: intent.ID}, nil
}

// CCBillRefundable is why the full refund of a CCBill payment cannot go
// through DataLink (refund_unsupported or refund_rail_unavailable); nil when
// it can.
func (s *Service) CCBillRefundable(ctx context.Context, paymentID uuid.UUID) error {
	payment, err := s.rt.PaymentService.GetByID(ctx, paymentID)
	if err != nil {
		return api.Coded(billing.CodeResourceNotFound, "payment not found").WithParam("payment")
	}
	room, err := s.rt.PaymentService.RefundRoom(ctx, payment)
	if err != nil {
		return err
	}
	if _, err := intents.CCBillRefundTarget(ctx, s.rt.DB.Gen(ctx), payment, room, payment.Amount-room); err != nil {
		return ccbillRefundRefusal(err)
	}
	return s.ccbillRefundsReady(ctx, payment)
}

// ccbillRefundsReady refuses a CCBill refund its PSP cannot send: no armed
// DataLink login.
func (s *Service) ccbillRefundsReady(ctx context.Context, payment *gen.BillingPayment) error {
	checker, ok := rails.As[rails.RefundReadinessChecker](s.rt.Rails, models.RailCCBill)
	if !ok {
		return api.Coded(billing.CodeRefundRailUnavailable, "ccbill refunds are unavailable: the payment's PSP has no armed DataLink login")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	target := rails.PSPTarget{MerchantID: mid, Rail: models.RailCCBill}
	if payment.PspID != nil {
		target.ID = *payment.PspID
	}
	if err := checker.CheckRefundReady(ctx, target); err != nil {
		s.Log.WarnContext(ctx, "ccbill refund rail unavailable", logx.Err(err), "payment_id", payment.ID)
		return api.Coded(billing.CodeRefundRailUnavailable, "ccbill refunds are unavailable: the payment's PSP has no armed DataLink login")
	}
	return nil
}

// ccbillRefundRefusal answers a CCBill refund DataLink cannot make as
// refund_unsupported, saying why.
func ccbillRefundRefusal(err error) error {
	if errors.Is(err, intents.ErrCCBillRefundUnsupported) || errors.Is(err, rails.ErrRefundUnsupported) {
		return api.Coded(billing.CodeRefundUnsupported, err.Error())
	}
	return err
}

// refundKeyReused refuses a key sent before with other terms, naming the
// refund it made and what that did: a declined refund moved no money.
func refundKeyReused(refund *gen.BillingPayment) *api.APIError {
	state := billing.RefundKeyRefunded
	if payments.StatusOf(refund) == payments.PaymentStatusFailedValue {
		state = billing.RefundKeyNoEffect
	}
	return api.Coded(billing.CodeIdempotencyKeyReused, "idempotency key was already used for another refund").
		WithMetadata(map[string]any{"refund_id": billing.PaymentID(refund.ID), "state": state})
}

// admittedKeyReused answers conflict, a key whose admission names other
// terms. Read after the admission, a refund booked under the key answers as
// refundKeyReused; with none, the key moved no money once its admission
// ended with no effect, and until then its first try may still book one.
func (s *Service) admittedKeyReused(ctx context.Context, paymentID uuid.UUID, idempotencyKey string, command destructive.Command, conflict error) error {
	action, err := s.rt.DestructiveAdmissions.GetActionByKey(ctx, command.MerchantID, command.Key)
	switch {
	case db.IsNotFound(err):
		return conflict
	case err != nil:
		return fmt.Errorf("read refund admission: %w", err)
	}
	refund, err := s.rt.PaymentService.GetRefundByAdminIdempotencyKey(ctx, paymentID, idempotencyKey)
	switch {
	case err == nil:
		return refundKeyReused(refund)
	case !db.IsNotFound(err):
		return fmt.Errorf("load existing refund request: %w", err)
	}
	state := billing.RefundKeyInProgress
	if action.State == destructive.StateNoEffect {
		state = billing.RefundKeyNoEffect
	}
	return api.Coded(billing.CodeIdempotencyKeyReused, "idempotency key was already used for another refund").
		WithMetadata(map[string]any{"state": state})
}

func adminRefundMatchesRequest(existing *gen.BillingPayment, req billing.RefundPaymentParams) bool {
	if existing == nil {
		return false
	}
	meta := payments.MetadataOf(existing)
	full, _ := meta["admin_refund_full"].(bool)
	if full != req.Full {
		return false
	}
	amount := existing.Amount
	if amount < 0 {
		amount = -amount
	}
	if !req.Full {
		if want, err := moneyutil.ParseMoney(existing.Currency, req.Amount); err != nil || amount != want {
			return false
		}
	}
	keep, _ := meta["admin_refund_keep_access"].(bool)
	// A refund booked before reasons were recorded is unknown: a replay that
	// names no reason is the same request.
	sameReason := existing.RefundReason != nil && (*existing.RefundReason == string(adminRefundReason(req)) ||
		req.RefundReason == "" && *existing.RefundReason == string(billing.RefundUnknown))
	return keep == req.KeepAccess && sameReason && strings.TrimSpace(adminRefundMetadataString(meta, "admin_refund_reason")) == strings.TrimSpace(req.Reason)
}

// adminRefundReason is a staff refund's reason: requested_by_customer unless
// the request names another.
func adminRefundReason(req billing.RefundPaymentParams) billing.RefundReason {
	if req.RefundReason == "" {
		return billing.RefundRequestedByCustomer
	}
	return req.RefundReason
}

func adminRefundMetadataString(metadata map[string]any, key string) string {
	if metadata == nil {
		return ""
	}
	value, ok := metadata[key]
	if !ok || value == nil {
		return ""
	}
	str, ok := value.(string)
	if !ok {
		return ""
	}
	return str
}

// The reservation and intent are already committed. Request cancellation cannot
// discard the work; the scheduled executor can finish the same operation.
func (s *Service) issuePreparedRefund(ctx context.Context, prepared *adminRefundPrepared) (*gen.BillingPayment, bool, error) {
	intent, err := s.rt.IntentRunner().ExecuteFirstByID(ctx, prepared.intentID)
	if err != nil {
		return nil, false, fmt.Errorf("execute refund intent: %w", err)
	}
	paymentService := s.rt.PaymentService
	// Finalization and access revocation commit together, before the intent's
	// success transition. Recover that outcome even if its lease expired there.
	refund, err := paymentService.GetByID(ctx, prepared.reservationID)
	if err != nil {
		return nil, false, err
	}
	if payments.PaymentStatusSucceeded(payments.StatusOf(refund)) {
		return refund, true, nil
	}
	switch intent.Status {
	case intents.StatusSucceeded:
		return nil, false, errors.New("successful refund intent has an incomplete reservation")
	case intents.StatusFailedTerminal:
		message := "refund failed"
		if intent.LastFailureReason != nil && *intent.LastFailureReason != "" {
			message = "refund failed: " + *intent.LastFailureReason
		}
		return nil, false, api.Coded(billing.CodeRefundFailed, message)
	default:
		// Parked (mode/kill switch — deliberately not an error), ambiguous
		// (verifier resolving) or retryable: the durable intent finishes the
		// job and its finalize completes the reservation. Report 202 with the
		// pending reservation.
		s.Log.WarnContext(ctx, "admin refund queued on the provider intent ledger (not completed inline)", "intent_id", intent.ID, "intent_status", intent.Status, "reason", func() string {
			if intent.LastFailureReason != nil {
				return *intent.LastFailureReason
			}
			return ""
		}())
		return refund, false, nil
	}
}

func adminRefundReservationTransactionID(paymentID uuid.UUID, idempotencyKey string) string {
	return "admin_refund_reservation:" + paymentID.String() + ":" + adminRefundHash(idempotencyKey)
}

func adminRefundHash(value string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(value)))
	return hex.EncodeToString(sum[:16])
}

// adminRefundMetadata is what a refund's row records of its request: amount
// in native units of the payment's currency.
func adminRefundMetadata(idempotencyKey string, req billing.RefundPaymentParams, amount int64, status string, refundTransactionID string) map[string]any {
	metadata := map[string]any{
		"admin_refund_idempotency_key": strings.TrimSpace(idempotencyKey),
		"admin_refund_status":          status,
		"admin_refund_amount":          amount,
	}
	if req.KeepAccess {
		metadata["admin_refund_keep_access"] = true
	}
	if req.Full {
		metadata["admin_refund_full"] = true
	}
	if reason := strings.TrimSpace(req.Reason); reason != "" {
		metadata["admin_refund_reason"] = reason
	}
	if refundTransactionID != "" {
		metadata["provider_refund_id"] = refundTransactionID
	}
	return metadata
}

// RefundCommand is the destructive-action command a refund admits.
func (s *Service) RefundCommand(ctx context.Context, paymentID uuid.UUID, req billing.RefundPaymentParams, key string) (destructive.Command, error) {
	if err := validateRefund(req); err != nil {
		return destructive.Command{}, err
	}
	if err := s.checkRefundRail(ctx, paymentID, key); err != nil {
		return destructive.Command{}, err
	}
	svc := s.rt.PaymentService
	prior, err := svc.GetRefundByAdminIdempotencyKey(ctx, paymentID, key)
	if err == nil {
		if !adminRefundMatchesRequest(prior, req) {
			return destructive.Command{}, refundKeyReused(prior)
		}
	} else {
		if !db.IsNotFound(err) {
			return destructive.Command{}, err
		}
		payment, err := svc.GetByID(ctx, paymentID)
		if err != nil {
			return destructive.Command{}, err
		}
		mid, err := merchant.Require(ctx)
		if err != nil {
			return destructive.Command{}, err
		}
		invCeiling, hasInvCeiling, err := invoiceCreditNoteRefundCeiling(ctx, s.rt.DB.Gen(ctx), mid.UUID(), paymentID, payment.InvoiceID)
		if err != nil {
			return destructive.Command{}, err
		}
		var amount int64
		if !payments.IsCharge(payment) || payment.Amount <= 0 {
			return destructive.Command{}, api.Coded(billing.CodePaymentNotRefundable, "only a positive charge can be refunded")
		}
		if req.Full {
			room, err := svc.RefundRoom(ctx, payment)
			if err != nil {
				return destructive.Command{}, err
			}
			amount = room
			if hasInvCeiling && invCeiling < amount {
				amount = invCeiling
			}
			if amount <= 0 {
				if hasInvCeiling && invCeiling <= 0 {
					return destructive.Command{}, api.Coded(billing.CodePaymentNotRefundable, "payment has no remaining refundable amount after credit notes")
				}
				return destructive.Command{}, api.Coded(billing.CodePaymentNotRefundable, "payment has no remaining refundable amount")
			}
		} else if amount, err = moneyutil.ParseMoney(payment.Currency, req.Amount); err != nil {
			return destructive.Command{}, api.Coded(billing.CodeInvalidParam, err.Error()).WithParam("amount")
		} else if hasInvCeiling && amount > invCeiling {
			return destructive.Command{}, api.Coded(billing.CodePaymentNotRefundable, "refund amount exceeds remaining creditable invoice balance after prior credit notes")
		}
		if err := svc.ValidateRefund(ctx, payment, amount); err != nil {
			return destructive.Command{}, api.Coded(billing.CodePaymentNotRefundable, err.Error())
		}
		if _, err := refundAmountCents(payment.Currency, amount); err != nil {
			return destructive.Command{}, api.Coded(billing.CodeInvalidParam, err.Error())
		}
		if payment.PspID == nil {
			return destructive.Command{}, api.Coded(billing.CodeRefundUnsupported, "payment carries no PSP")
		}
		if payments.RailOf(payment) == models.RailCCBill {
			room, err := svc.RefundRoom(ctx, payment)
			if err != nil {
				return destructive.Command{}, err
			}
			if _, err := intents.CCBillRefundTarget(ctx, s.rt.DB.Gen(ctx), payment, amount, payment.Amount-room); err != nil {
				return destructive.Command{}, ccbillRefundRefusal(err)
			}
			if err := s.ccbillRefundsReady(ctx, payment); err != nil {
				return destructive.Command{}, err
			}
		}
	}
	return destructive.CommandFromContextExplicit(ctx, destructive.Refund, paymentID.String(), "refund:"+paymentID.String()+":"+key, req)
}

// RefundReplayed reports a refund already reserved under key, whose
// admission and provider operation a replay reuses.
func (s *Service) RefundReplayed(ctx context.Context, paymentID uuid.UUID, key string) (bool, error) {
	_, found, err := s.preparedRefundReplay(ctx, paymentID, key)
	return found, err
}

// An existing reservation owns its accepted admission and provider operation,
// including a terminal decline. Replaying it must not allocate a new receipt.
func (s *Service) preparedRefundReplay(ctx context.Context, paymentID uuid.UUID, key string) (*adminRefundPrepared, bool, error) {
	reservation, err := s.rt.PaymentService.GetRefundByAdminIdempotencyKey(ctx, paymentID, key)
	if db.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, false, err
	}
	operation, err := s.rt.DB.Gen(ctx).GetActionByIdempotencyKey(ctx, gen.GetActionByIdempotencyKeyParams{MerchantID: mid.UUID(), IdempotencyKey: intents.RefundIdempotencyKey(paymentID, key)})
	if err != nil {
		return nil, false, err
	}
	if operation.PaymentID == nil || *operation.PaymentID != paymentID || operation.DestructiveActionID == nil {
		return nil, false, errors.New("refund replay has no original destructive admission")
	}
	return &adminRefundPrepared{reservationID: reservation.ID, intentID: operation.ID}, true, nil
}

// paymentView adds signed linked rows and the charge's current refund ceiling.
func (s *Service) paymentView(ctx context.Context, p *gen.BillingPayment, reversals []gen.BillingPayment) (billing.Payment, error) {
	var netReversed, room int64
	if payments.IsCharge(p) && p.Amount > 0 {
		totals, err := s.rt.PaymentService.ChargeReversals(ctx, p.ID)
		if err != nil {
			return billing.Payment{}, err
		}
		netReversed = totals.NetReversed
		if p.PspID != nil {
			room, err = s.rt.PaymentService.RefundRoom(ctx, p)
			if err != nil {
				return billing.Payment{}, err
			}
			ceiling, capped, err := invoiceCreditNoteRefundCeiling(ctx, s.rt.DB.Gen(ctx), p.MerchantID, p.ID, p.InvoiceID)
			if err != nil {
				return billing.Payment{}, err
			}
			if capped {
				room = min(room, ceiling)
			}
			if payments.RailOf(p) == models.RailCCBill && room != p.Amount {
				room = 0
			}
		}
	}
	view, err := PaymentRefunded(p, netReversed)
	if err != nil {
		return billing.Payment{}, err
	}
	if payments.IsCharge(p) {
		money := moneyutil.Wire{}
		view.RefundableAmount = new(money.Amount(room, p.Currency))
		if money.Err != nil {
			return billing.Payment{}, money.Err
		}
	}
	view.Refunds = make([]billing.Payment, 0, len(reversals))
	for i := range reversals {
		reversal, err := PaymentRefunded(&reversals[i], 0)
		if err != nil {
			return billing.Payment{}, err
		}
		view.Refunds = append(view.Refunds, reversal)
	}
	return view, nil
}

// PaymentRefunded is a payment on the wire, given the completed refunds against
// it. A charge reads succeeded, or refunded in full or in part; a reversal
// its own status.
func PaymentRefunded(p *gen.BillingPayment, amountRefunded int64) (billing.Payment, error) {
	money := moneyutil.Wire{}
	out := billing.Payment{
		ID:             billing.PaymentID(p.ID),
		Kind:           paymentKind(p),
		Status:         billing.PaymentSucceeded,
		Amount:         money.Amount(p.Amount, p.Currency),
		AmountRefunded: money.Amount(amountRefunded, p.Currency),
		Currency:       catalog.Currency(p.Currency),
		CustomerID:     billing.CustomerID(p.CustomerID),
		Channel:        billing.ChannelRail,
		TransactionID:  p.TransactionID,
		CreatedAt:      p.OccurredAt.UTC(),
	}
	if !payments.IsCharge(p) {
		out.Status = reversalStatus(payments.StatusOf(p))
	}
	if p.SubscriptionID != nil {
		id := billing.SubscriptionID(*p.SubscriptionID)
		out.SubscriptionID = &id
	}
	if p.InvoiceID != nil {
		id := billing.InvoiceID(*p.InvoiceID)
		out.InvoiceID = &id
	}
	if p.CheckoutSessionID != nil {
		id := billing.CheckoutSessionID(*p.CheckoutSessionID)
		out.CheckoutSessionID = &id
	}
	if p.Channel == string(models.ChannelManual) {
		out.Channel = billing.ChannelManual
	} else {
		out.Rail = new(billing.Rail(payments.RailOf(p)))
	}
	if p.PspID != nil {
		psp := billing.PSPID(*p.PspID)
		out.PSPID = &psp
	}
	card := models.Card{}
	if p.CardBrand != nil {
		card.Brand = *p.CardBrand
	}
	if p.CardLast4 != nil {
		card.Last4 = *p.CardLast4
	}
	out.Card = card.Details()
	if p.RefundReason != nil {
		reason := billing.RefundReason(*p.RefundReason)
		out.RefundReason = &reason
	}
	if p.TaxReversedAmount != nil {
		amt := money.Amount(*p.TaxReversedAmount, p.Currency)
		out.TaxReversedAmount = &amt
	}
	meta := payments.MetadataOf(p)
	if p.ChargebackPaymentID != nil {
		out.ChargebackPaymentID = new(billing.PaymentID(*p.ChargebackPaymentID))
	}
	if p.RefundedPaymentID != nil {
		original := billing.PaymentID(*p.RefundedPaymentID)
		out.RefundedPaymentID = &original
		if reason := adminRefundMetadataString(meta, "admin_refund_reason"); reason != "" {
			out.Reason = &reason
		}
	} else if adminRefundMetadataString(meta, "changed_by") == "staff" {
		if reason := adminRefundMetadataString(meta, "reason"); reason != "" {
			out.Reason = &reason
		}
	}
	if out.Kind == billing.PaymentCharge && amountRefunded > 0 {
		out.Status = billing.PaymentPartiallyRefunded
		if amountRefunded >= p.Amount {
			out.Status = billing.PaymentRefunded
		}
	}
	return out, money.Err
}

func paymentKind(p *gen.BillingPayment) billing.PaymentKind {
	if p.ReversalKind != nil {
		return billing.PaymentKind(*p.ReversalKind)
	}
	return billing.PaymentCharge
}

// reversalStatus is a refund, chargeback or won dispute's status.
func reversalStatus(status string) billing.PaymentStatus {
	switch status {
	case payments.PaymentStatusSucceededValue:
		return billing.PaymentSucceeded
	case payments.PaymentStatusFailedValue:
		return billing.PaymentFailed
	}
	return billing.PaymentPending
}
