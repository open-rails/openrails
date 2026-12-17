package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/creditnotes"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/invoices/usage"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

var (
	errCreditNoteKeyReused = apperr.New(http.StatusUnprocessableEntity, billing.CodeIdempotencyKeyReused, "The Idempotency-Key was first sent with a different credit note request.")
)

// PreviewCreditNote computes a credit note's line totals, allocations, and
// remaining invoice/refund ceilings without writing rows or consuming a
// sequence number.
func (s *Service) PreviewCreditNote(ctx context.Context, params billing.CreateCreditNoteParams) (*billing.CreditNotePreview, error) {
	if field := cardguard.PANField(params); field != "" {
		return nil, apperr.Invalidf("a card number is accepted only in a card field").WithParam(field)
	}
	if params.InvoiceID.IsZero() {
		return nil, apperr.Invalidf("invoice_id is required").WithParam("invoice_id")
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	q := s.rt.DB.Gen(ctx)
	state, err := s.loadCreditNoteInvoiceState(ctx, q, mid.UUID(), params, false)
	if err != nil {
		return nil, err
	}
	computed, err := creditnotes.Compute(params, state)
	if err != nil {
		return nil, err
	}
	view, err := creditnotes.PreviewView(state.Reg, computed)
	if err != nil {
		return nil, err
	}
	return &view, nil
}

// GetCreditNote reads one immutable credit note with its lines.
func (s *Service) GetCreditNote(ctx context.Context, id billing.CreditNoteID) (*billing.CreditNote, error) {
	if id.IsZero() {
		return nil, apperr.Invalidf("credit note id is required").WithParam("id")
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	q := s.rt.DB.Gen(ctx)
	row, err := q.GetCreditNote(ctx, gen.GetCreditNoteParams{MerchantID: mid.UUID(), ID: id.UUID()})
	if db.IsNotFound(err) {
		return nil, creditnotes.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return s.creditNoteView(ctx, q, mid.UUID(), row)
}

// ListCreditNotes lists the merchant's credit notes, newest first, optionally
// filtered by invoice_id or customer_id.
func (s *Service) ListCreditNotes(ctx context.Context, params billing.CreditNoteListParams) (billing.ListPage[billing.CreditNote], error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return billing.ListPage[billing.CreditNote]{}, err
	}
	defer release()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return billing.ListPage[billing.CreditNote]{}, err
	}
	limit, err := pagination.Limit(params.PageRequest)
	if err != nil {
		return billing.ListPage[billing.CreditNote]{}, err
	}
	afterAt, afterID, err := pagination.After(params.Cursor)
	if err != nil {
		return billing.ListPage[billing.CreditNote]{}, err
	}
	var invID, custID *uuid.UUID
	if !params.InvoiceID.IsZero() {
		u := params.InvoiceID.UUID()
		invID = &u
	}
	if !params.CustomerID.IsZero() {
		u := params.CustomerID.UUID()
		custID = &u
	}
	q := s.rt.DB.Gen(ctx)
	rows, err := q.ListCreditNotesPage(ctx, gen.ListCreditNotesPageParams{
		MerchantID:     mid.UUID(),
		InvoiceID:      invID,
		CustomerID:     custID,
		AfterCreatedAt: afterAt,
		AfterID:        afterID,
		RowLimit:       pagination.Fetch(limit),
	})
	if err != nil {
		return billing.ListPage[billing.CreditNote]{}, err
	}
	cut := pagination.Cut(rows, limit, func(r gen.BillingCreditNote) any { return pagination.TimeID{At: r.CreatedAt, ID: r.ID} })
	if len(cut.Items) == 0 {
		return billing.ListPage[billing.CreditNote]{Items: []billing.CreditNote{}, HasMore: cut.HasMore, Next: cut.Next}, nil
	}
	ids := make([]uuid.UUID, len(cut.Items))
	for i, r := range cut.Items {
		ids[i] = r.ID
	}
	lines, err := q.ListCreditNoteLines(ctx, gen.ListCreditNoteLinesParams{MerchantID: mid.UUID(), CreditNoteIds: ids})
	if err != nil {
		return billing.ListPage[billing.CreditNote]{}, err
	}
	byCN := make(map[uuid.UUID][]gen.BillingCreditNoteLine, len(cut.Items))
	for _, l := range lines {
		byCN[l.CreditNoteID] = append(byCN[l.CreditNoteID], l)
	}
	var reg currency.Registry
	if slices.ContainsFunc(cut.Items, func(r gen.BillingCreditNote) bool { return currency.IsUnitCode(r.Currency) }) {
		if reg, err = merchantconfig.StoredRegistry(ctx, q, mid.UUID()); err != nil {
			return billing.ListPage[billing.CreditNote]{}, err
		}
	}
	refundStatuses, err := s.creditNoteRefundStatuses(ctx, q, mid.UUID(), cut.Items)
	if err != nil {
		return billing.ListPage[billing.CreditNote]{}, err
	}
	items := make([]billing.CreditNote, len(cut.Items))
	for i, r := range cut.Items {
		var rs *billing.PaymentStatus
		if r.RefundPaymentID != nil {
			if st, ok := refundStatuses[*r.RefundPaymentID]; ok {
				rs = &st
			}
		}
		view, err := creditnotes.View(reg, r, byCN[r.ID], rs)
		if err != nil {
			return billing.ListPage[billing.CreditNote]{}, err
		}
		items[i] = view
	}
	return billing.ListPage[billing.CreditNote]{Items: items, HasMore: cut.HasMore, Next: cut.Next}, nil
}

// CreateCreditNote issues an immutable credit note against a finalized invoice,
// enforcing per-merchant gapless CN-000001 numbering, remaining-creditable and
// per-line ceilings, and cash refund / wallet credit / open-invoice reduction /
// out-of-band allocations under strict lock ordering.
func (s *Service) CreateCreditNote(ctx context.Context, idempotencyKey string, params billing.CreateCreditNoteParams) (*billing.CreditNote, bool, error) {
	if field := cardguard.PANField(params); field != "" {
		return nil, false, apperr.Invalidf("a card number is accepted only in a card field").WithParam(field)
	}
	if params.InvoiceID.IsZero() {
		return nil, false, apperr.Invalidf("invoice_id is required").WithParam("invoice_id")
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
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, false, err
	}
	digest := creditnotes.RequestDigest(params)

	// Non-refund credit notes skip pre-flight load+compute and destructive
	// admission entirely, doing one idempotency check and one Compute inside
	// MerchantTx. Cash-refund candidates still run pre-flight to admit the
	// durable refund command before taking transaction locks.
	var (
		refundTargetID uuid.UUID
		refundReq      billing.RefundPaymentParams
		refundKey      string
		admittedAction *destructive.Action
		preCustomerID  uuid.UUID
		preCurrency    string
		preCreditAmt   int64
		preRefundAmt   int64
	)
	if creditNoteMightNeedCashRefund(params) {
		if existing, found, err := s.creditNoteByIdempotencyKey(ctx, s.rt.DB.Gen(ctx), mid.UUID(), key, digest); err != nil {
			return nil, false, err
		} else if found {
			return existing, true, nil
		}
		preState, err := s.loadCreditNoteInvoiceState(ctx, s.rt.DB.Gen(ctx), mid.UUID(), params, false)
		if err != nil {
			return nil, false, err
		}
		preComputed, err := creditnotes.Compute(params, preState)
		if err != nil {
			return nil, false, err
		}
		preCustomerID = preComputed.CustomerID
		preCurrency = preComputed.Currency
		preCreditAmt = preComputed.CreditAmount
		preRefundAmt = preComputed.RefundAmount
		if preComputed.RefundAmount > 0 {
			var replayed *billing.CreditNote
			ctx, refundTargetID, refundReq, refundKey, admittedAction, replayed, err = s.admitCreditNoteRefund(ctx, mid.UUID(), key, digest, params, preState.Reg, preComputed)
			if err != nil {
				return nil, false, err
			}
			if replayed != nil {
				return replayed, true, nil
			}
		}
	}

	var (
		createdRow        gen.BillingCreditNote
		createdLines      []gen.BillingCreditNoteLine
		createdReg        currency.Registry
		replayedView      *billing.CreditNote
		preparedRefund    *adminRefundPrepared
		callbackCompleted bool
	)

	err = s.rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txDB := s.rt.DB.NewWithPgxTx(tx)
		q := txDB.Gen(ctx)

		customerID := preCustomerID
		invCurrency := preCurrency
		needUnitScale := preCreditAmt > 0
		if customerID == uuid.Nil {
			invHeader, err := q.GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: mid.UUID(), ID: params.InvoiceID.UUID()})
			if err != nil {
				if db.IsNotFound(err) {
					return invoices.ErrNotFound
				}
				return err
			}
			customerID = invHeader.CustomerID
			invCurrency = invHeader.Currency
			needUnitScale = params.ReturnPrepaidCredit || params.CreditAmount != nil
		}

		// Units lock MUST precede LockCustomerForSpend if minting a merchant unit grant.
		book := ledger.NewBook(q, mid.UUID(), s.now)
		if needUnitScale && currency.IsUnitCode(invCurrency) {
			if _, err := book.UnitScale(ctx, invCurrency); err != nil {
				return err
			}
		}

		// Strict lock order: LockCustomerForSpend -> LockInvoice -> (LockAdminRefund) -> merchant_document_sequences.
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: customerID}); err != nil {
			return err
		}
		state, err := s.loadCreditNoteInvoiceState(ctx, q, mid.UUID(), params, true)
		if err != nil {
			return err
		}
		if preRefundAmt > 0 {
			if err := q.LockAdminRefund(ctx, adminRefundLockKey(refundTargetID.String())); err != nil {
				return fmt.Errorf("lock refund: %w", err)
			}
		}

		// Race-proof idempotency check under lock before allocating a sequence number.
		if existing, found, err := s.creditNoteByIdempotencyKey(ctx, q, mid.UUID(), key, digest); err != nil {
			return err
		} else if found {
			replayedView = existing
			callbackCompleted = true
			return nil
		}

		computed, err := creditnotes.Compute(params, state)
		if err != nil {
			return err
		}
		if computed.RefundAmount > 0 {
			if preRefundAmt == 0 || computed.TargetRefundPaymentID == nil || *computed.TargetRefundPaymentID != refundTargetID {
				return apperr.New(http.StatusConflict, billing.CodeCreditNoteExceedsInvoice, "refundable balance changed concurrently; retry")
			}
		}

		// Allocate gapless per-merchant sequence number inside the committing transaction.
		seq, err := q.NextDocumentSequenceNumber(ctx, gen.NextDocumentSequenceNumberParams{
			MerchantID: mid.UUID(),
			DocKind:    creditnotes.DocKindCreditNote,
		})
		if err != nil {
			return fmt.Errorf("allocate credit note sequence: %w", err)
		}
		number := creditnotes.FormatNumber(seq)
		cnID := uuidutil.NewV7()
		now := s.now()

		// 1. Wallet credit allocation (atomic grant + wallet_transactions deposit).
		var walletGrantID *uuid.UUID
		if params.ReturnPrepaidCredit {
			if err := book.ReturnInvoicePrepaidCredit(ctx, state.Invoice); err != nil {
				return fmt.Errorf("return invoice prepaid credit: %w", err)
			}
			returns, err := q.ListPrepaidCreditReturns(ctx, gen.ListPrepaidCreditReturnsParams{MerchantID: mid.UUID(), InvoiceID: state.Invoice.ID})
			if err != nil {
				return err
			}
			walletGrantID = &returns[0].GrantID
			payment, err := q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: mid.UUID(), ID: *state.Invoice.PaymentID})
			if err != nil {
				return err
			}
			if payments.MetadataOf(&payment)["refund_access_waiting_for_credit"] == true {
				if err := entitlements.NewEntitlementService(txDB, s.rt.Clock).RevokeRefundedPaymentAccess(ctx, payment.ID, entitlements.RefundAccessPolicy{}); err != nil {
					return err
				}
			}
		} else if computed.CreditAmount > 0 {
			invoker := "openrails"
			if staff, ok := billingauth.StaffFromContext(ctx); ok {
				if k := strings.TrimSpace(billingauth.InvokerKey(staff.Identity)); k != "" {
					invoker = k
				}
			}
			desc := "Credit note " + number
			grant, err := book.Issue(ctx, ledger.Issue{
				Customer:    computed.CustomerID,
				Currency:    computed.Currency,
				Amount:      computed.CreditAmount,
				Funding:     ledger.Grant,
				Source:      creditnotes.WalletGrantSource,
				SourceID:    creditnotes.WalletGrantSourceID(cnID),
				Invoker:     invoker,
				Description: &desc,
				EffectiveAt: now,
				ExpiresAt:   computed.CreditExpiresAt,
			})
			if err != nil {
				return fmt.Errorf("issue credit note wallet grant: %w", err)
			}
			gid := grant.ID
			walletGrantID = &gid
		}

		// 2. Open invoice reduction (applied_to_invoice_amount).
		if computed.AppliedToInvoiceAmount > 0 {
			if state.Invoice.Origin == string(billing.InvoiceOriginUsage) {
				if _, err := usage.ApplyCreditNote(ctx, txDB, state.Invoice, computed.AppliedToInvoiceAmount, now); err != nil {
					return fmt.Errorf("apply credit note to usage invoice: %w", err)
				}
			} else {
				updated, err := q.ApplyCreditNoteToInvoice(ctx, gen.ApplyCreditNoteToInvoiceParams{
					MerchantID: mid.UUID(),
					ID:         state.Invoice.ID,
					Amount:     computed.AppliedToInvoiceAmount,
					Now:        now,
				})
				if err != nil {
					return fmt.Errorf("apply credit note to invoice: %w", err)
				}
				if updated.CreditedAmount == updated.Total {
					if err := s.rt.Invoices.SettleCreditedInTx(ctx, txDB, state.Invoice.ID); err != nil {
						return fmt.Errorf("settle fully credited invoice: %w", err)
					}
				}
			}
		}

		// 3. Cash refund allocation (durable refund reservation + action).
		var refundPaymentID, refundActionID *uuid.UUID
		if computed.RefundAmount > 0 {
			paymentService := payments.NewPaymentService(txDB, s.rt.Clock)
			var refundTaxOverride *int64
			cnTotalTax := computed.TaxAmount + computed.TaxInclusiveAmount
			if cnTotalTax > 0 {
				var t int64
				if computed.RefundAmount == computed.Total {
					t = min(computed.RefundAmount, cnTotalTax)
				} else {
					t = min(computed.RefundAmount, tax.ProRataGrossTaxReversal(
						computed.RefundAmount, computed.Total, cnTotalTax, 0, cnTotalTax,
						tax.MinorUnitStep(computed.Currency),
					))
				}
				refundTaxOverride = &t
			}
			prep, err := s.prepareRefund(ctx, txDB, paymentService, refundTargetID, refundReq, refundKey, refundTaxOverride, uuid.Nil)
			if err != nil {
				return err
			}
			preparedRefund = prep
			pid := prep.reservationID
			aid := prep.intentID
			refundPaymentID = &pid
			refundActionID = &aid
		}

		// 4. Insert immutable credit note and line items.
		row, err := q.CreateCreditNote(ctx, gen.CreateCreditNoteParams{
			MerchantID:             mid.UUID(),
			ID:                     cnID,
			InvoiceID:              computed.InvoiceID,
			InvoiceNumber:          computed.InvoiceNumber,
			CustomerID:             computed.CustomerID,
			SequenceNumber:         seq,
			Number:                 number,
			Currency:               computed.Currency,
			Subtotal:               computed.Subtotal,
			TaxAmount:              computed.TaxAmount,
			TaxInclusiveAmount:     computed.TaxInclusiveAmount,
			Total:                  computed.Total,
			RefundAmount:           computed.RefundAmount,
			CreditAmount:           computed.CreditAmount,
			AppliedToInvoiceAmount: computed.AppliedToInvoiceAmount,
			OutOfBandAmount:        computed.OutOfBandAmount,
			RefundPaymentID:        refundPaymentID,
			RefundActionID:         refundActionID,
			CreditGrantID:          walletGrantID,
			Reason:                 string(params.Reason),
			Memo:                   computed.Memo,
			IdempotencyKey:         key,
			RequestDigest:          digest,
			IssuedAt:               now,
			Now:                    now,
		})
		if err != nil {
			return err
		}
		lines := make([]gen.BillingCreditNoteLine, 0, len(computed.Lines))
		for _, cl := range computed.Lines {
			lineRow, err := q.CreateCreditNoteLine(ctx, gen.CreateCreditNoteLineParams{
				MerchantID:         mid.UUID(),
				ID:                 uuidutil.NewV7(),
				CreditNoteID:       row.ID,
				Position:           cl.Position,
				Type:               string(cl.Type),
				InvoiceLineID:      cl.InvoiceLineID,
				Description:        cl.Description,
				Quantity:           cl.Quantity,
				UnitAmount:         cl.UnitAmount,
				Amount:             cl.Amount,
				TaxAmount:          cl.TaxAmount,
				TaxInclusiveAmount: cl.TaxInclusiveAmount,
				Now:                now,
			})
			if err != nil {
				return err
			}
			lines = append(lines, lineRow)
		}

		if state.Invoice.TaxProvider == string(billing.TaxProviderExternal) {
			cnIDCopy := row.ID
			if err := jobargs.QueueTaxReverse(ctx, q, jobargs.TaxReverseArgs{
				MerchantID:   mid.UUID(),
				InvoiceID:    state.Invoice.ID,
				CreditNoteID: &cnIDCopy,
			}); err != nil {
				return err
			}
		}

		// 5. Emit credit_note.created host event.
		payload := hostevents.CreditNote{
			CreditNoteID:           billing.CreditNoteID(row.ID),
			Number:                 row.Number,
			InvoiceID:              billing.InvoiceID(row.InvoiceID),
			InvoiceNumber:          row.InvoiceNumber,
			CustomerID:             billing.CustomerID(row.CustomerID),
			Currency:               catalog.Currency(row.Currency),
			Subtotal:               row.Subtotal,
			TaxAmount:              row.TaxAmount,
			Total:                  row.Total,
			RefundAmount:           row.RefundAmount,
			CreditAmount:           row.CreditAmount,
			AppliedToInvoiceAmount: row.AppliedToInvoiceAmount,
			OutOfBandAmount:        row.OutOfBandAmount,
			Reason:                 billing.CreditNoteReason(row.Reason),
			IssuedAt:               row.IssuedAt.UTC(),
		}
		if row.RefundPaymentID != nil {
			id := billing.PaymentID(*row.RefundPaymentID)
			payload.RefundPaymentID = &id
		}
		if row.RefundActionID != nil {
			id := billing.ProviderOperationID(*row.RefundActionID)
			payload.RefundActionID = &id
		}
		if row.CreditGrantID != nil {
			id := billing.CreditGrantID(*row.CreditGrantID)
			payload.CreditGrantID = &id
		}
		rawPayload, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		amt := row.Total
		cur := row.Currency
		if err := hostevents.Record(ctx, q, hostevents.Fact{
			MerchantID:  mid.UUID(),
			EventType:   string(billing.HostEventCreditNoteCreated),
			SubjectType: "credit_note",
			SubjectID:   row.ID,
			Amount:      &amt,
			Currency:    &cur,
			OccurredAt:  now,
			Data:        rawPayload,
			DedupeKey:   "credit_note.created:" + row.ID.String(),
		}); err != nil {
			return err
		}

		createdRow = row
		createdLines = lines
		createdReg = state.Reg
		callbackCompleted = true
		return nil
	})
	if err != nil {
		if admittedAction != nil && !admittedAction.Replayed {
			outcome := destructive.OutcomeNoEffect
			if callbackCompleted && !errors.Is(err, pgx.ErrTxCommitRollback) {
				outcome = destructive.OutcomeUncertain
			}
			writeCtx, cancel := intents.LedgerWriteContext(ctx)
			defer cancel()
			_ = s.rt.DestructiveAdmissions.Finish(writeCtx, admittedAction.MerchantID, admittedAction.ID, outcome, "")
		}
		if db.IsUniqueViolation(err) {
			if existing, found, lookupErr := s.creditNoteByIdempotencyKey(ctx, s.rt.DB.Gen(ctx), mid.UUID(), key, digest); lookupErr != nil {
				return nil, false, lookupErr
			} else if found {
				return existing, true, nil
			}
		}
		return nil, false, err
	}

	if replayedView != nil {
		// The existing credit note already owns any refund admission for this
		// idempotency key; never mark a shared/replayed admission as no_effect.
		return replayedView, true, nil
	}

	// Execute the prepared durable refund inline; if parked/readonly/retryable
	// or declined, the immutable credit note remains committed and linked to its
	// durable refund action and payment reservation, and refund_status reports
	// the live outcome (succeeded, pending, or failed).
	if preparedRefund != nil {
		if _, _, refundErr := s.issuePreparedRefund(ctx, preparedRefund); refundErr != nil {
			s.Log.WarnContext(ctx, "credit note refund did not settle inline", logx.Err(refundErr), "credit_note_id", createdRow.ID, "refund_action_id", preparedRefund.intentID)
		}
	}

	var refundStatus *billing.PaymentStatus
	if createdRow.RefundPaymentID != nil {
		statuses, err := s.creditNoteRefundStatuses(ctx, s.rt.DB.Gen(ctx), mid.UUID(), []gen.BillingCreditNote{createdRow})
		if err != nil {
			return nil, false, err
		}
		if st, ok := statuses[*createdRow.RefundPaymentID]; ok {
			refundStatus = &st
		}
	}
	view, err := creditnotes.View(createdReg, createdRow, createdLines, refundStatus)
	if err != nil {
		return nil, false, err
	}
	return &view, false, nil
}

func creditNoteMightNeedCashRefund(params billing.CreateCreditNoteParams) bool {
	return params.RefundAmount != nil && params.RefundAmount.Valid() && params.RefundAmount.Sign() > 0
}

func (s *Service) admitCreditNoteRefund(
	ctx context.Context,
	merchantID uuid.UUID,
	key string,
	digest []byte,
	params billing.CreateCreditNoteParams,
	reg currency.Registry,
	preComputed *creditnotes.ComputedCreditNote,
) (context.Context, uuid.UUID, billing.RefundPaymentParams, string, *destructive.Action, *billing.CreditNote, error) {
	if s.rt.DestructiveAdmissions == nil {
		return ctx, uuid.Nil, billing.RefundPaymentParams{}, "", nil, nil, errors.New("destructive refund admission is not wired")
	}
	refundTargetID := *preComputed.TargetRefundPaymentID
	refundKey := "cn:" + key
	amtStr, err := moneyutil.FormatWire(reg, preComputed.RefundAmount, preComputed.Currency)
	if err != nil {
		return ctx, uuid.Nil, billing.RefundPaymentParams{}, "", nil, nil, err
	}
	refundReasonText := "credit note"
	if preComputed.Memo != nil {
		refundReasonText = *preComputed.Memo
	}
	refundReq := billing.RefundPaymentParams{
		Amount:       amtStr,
		RefundReason: creditnotes.MapRefundReason(params.Reason),
		Reason:       refundReasonText,
	}
	cmd, err := s.RefundCommand(ctx, refundTargetID, refundReq, refundKey)
	if err != nil {
		return ctx, uuid.Nil, billing.RefundPaymentParams{}, "", nil, nil, err
	}
	ctx, admitAction, admitErr := destructive.AdmitCommand(ctx, s.rt.DestructiveAdmissions, cmd)
	if errors.Is(admitErr, destructive.ErrConflict) {
		if existing, found, err := s.creditNoteByIdempotencyKey(ctx, s.rt.DB.Gen(ctx), merchantID, key, digest); err != nil {
			return ctx, uuid.Nil, billing.RefundPaymentParams{}, "", nil, nil, err
		} else if found {
			return ctx, uuid.Nil, billing.RefundPaymentParams{}, "", nil, existing, nil
		}
		return ctx, uuid.Nil, billing.RefundPaymentParams{}, "", nil, nil, errCreditNoteKeyReused
	}
	if admitErr != nil {
		return ctx, uuid.Nil, billing.RefundPaymentParams{}, "", nil, nil, admitErr
	}
	return ctx, refundTargetID, refundReq, refundKey, &admitAction, nil, nil
}

func (s *Service) loadCreditNoteInvoiceState(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, params billing.CreateCreditNoteParams, lock bool) (creditnotes.InvoiceState, error) {
	invoiceID := params.InvoiceID.UUID()
	var (
		inv gen.BillingInvoice
		err error
	)
	if lock {
		inv, err = q.LockInvoice(ctx, gen.LockInvoiceParams{MerchantID: merchantID, ID: invoiceID})
	} else {
		inv, err = q.GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: merchantID, ID: invoiceID})
	}
	if db.IsNotFound(err) {
		return creditnotes.InvoiceState{}, invoices.ErrNotFound
	}
	if err != nil {
		return creditnotes.InvoiceState{}, err
	}
	var prepaidCreditReturned, prepaidCashRefundPending bool
	if params.ReturnPrepaidCredit {
		returns, err := q.ListPrepaidCreditReturns(ctx, gen.ListPrepaidCreditReturnsParams{MerchantID: merchantID, InvoiceID: invoiceID})
		if err != nil {
			return creditnotes.InvoiceState{}, err
		}
		prepaidCreditReturned = len(returns) > 0
		if params.RefundAmount != nil && inv.PaymentID != nil {
			prepaidCashRefundPending, err = q.HasPendingRefundForPayment(ctx, gen.HasPendingRefundForPaymentParams{MerchantID: merchantID, PaymentID: *inv.PaymentID})
			if err != nil {
				return creditnotes.InvoiceState{}, err
			}
		}
	}
	lines, err := q.ListInvoiceLines(ctx, gen.ListInvoiceLinesParams{MerchantID: merchantID, InvoiceIds: []uuid.UUID{invoiceID}})
	if err != nil {
		return creditnotes.InvoiceState{}, err
	}
	priorCNTotal, err := q.SumCreditNotesByInvoice(ctx, gen.SumCreditNotesByInvoiceParams{MerchantID: merchantID, InvoiceID: invoiceID})
	if err != nil {
		return creditnotes.InvoiceState{}, err
	}
	standaloneRefunded, err := q.SumStandaloneRefundsByInvoice(ctx, gen.SumStandaloneRefundsByInvoiceParams{MerchantID: merchantID, InvoiceID: invoiceID})
	if err != nil {
		return creditnotes.InvoiceState{}, err
	}
	lineSums, err := q.SumCreditNoteLinesByInvoice(ctx, gen.SumCreditNoteLinesByInvoiceParams{MerchantID: merchantID, InvoiceID: invoiceID})
	if err != nil {
		return creditnotes.InvoiceState{}, err
	}
	priorLineCredited := make(map[uuid.UUID]int64, len(lineSums))
	priorLineTaxCredited := make(map[uuid.UUID]int64, len(lineSums))
	priorLineTaxInclCredited := make(map[uuid.UUID]int64, len(lineSums))
	for _, ls := range lineSums {
		priorLineCredited[ls.InvoiceLineID] = ls.CreditedAmount
		priorLineTaxCredited[ls.InvoiceLineID] = ls.CreditedTaxAmount
		priorLineTaxInclCredited[ls.InvoiceLineID] = ls.CreditedTaxInclusiveAmount
	}
	taxSums, err := q.SumInvoiceTaxReversed(ctx, gen.SumInvoiceTaxReversedParams{MerchantID: merchantID, InvoiceID: invoiceID})
	if err != nil {
		return creditnotes.InvoiceState{}, err
	}
	var standaloneExclTax, standaloneInclTax int64
	if taxSums.StandaloneRefundTaxReversed > 0 {
		switch {
		case inv.TaxAmount > 0 && inv.TaxInclusiveAmount == 0:
			standaloneExclTax = min(taxSums.StandaloneRefundTaxReversed, max(inv.TaxAmount-taxSums.CnTaxReversed, 0))
		case inv.TaxAmount == 0 && inv.TaxInclusiveAmount > 0:
			standaloneInclTax = min(taxSums.StandaloneRefundTaxReversed, max(inv.TaxInclusiveAmount-taxSums.CnTaxInclusiveReversed, 0))
		case inv.TaxAmount > 0 && inv.TaxInclusiveAmount > 0:
			invTotalTax := inv.TaxAmount + inv.TaxInclusiveAmount
			standaloneExclTax = tax.ProRataGrossTaxReversal(
				taxSums.StandaloneRefundTaxReversed, invTotalTax, inv.TaxAmount, 0,
				max(inv.TaxAmount-taxSums.CnTaxReversed, 0), tax.MinorUnitStep(inv.Currency),
			)
			standaloneInclTax = min(max(taxSums.StandaloneRefundTaxReversed-standaloneExclTax, 0), max(inv.TaxInclusiveAmount-taxSums.CnTaxInclusiveReversed, 0))
		}
	}
	priorNetCredited := max(priorCNTotal-taxSums.CnTaxReversed, 0) + max(standaloneRefunded-standaloneExclTax, 0)
	refundablePayments, err := q.ListInvoiceRefundablePayments(ctx, gen.ListInvoiceRefundablePaymentsParams{MerchantID: merchantID, InvoiceID: invoiceID})
	if err != nil {
		return creditnotes.InvoiceState{}, err
	}
	var reg currency.Registry
	if currency.IsUnitCode(inv.Currency) {
		if reg, err = merchantconfig.StoredRegistry(ctx, q, merchantID); err != nil {
			return creditnotes.InvoiceState{}, err
		}
	}
	var due int64
	if inv.Status != string(billing.InvoicePaid) && inv.Status != string(billing.InvoiceVoid) {
		if inv.Origin == string(billing.InvoiceOriginUsage) {
			due = max(usage.Due(inv), 0)
		} else {
			due = max(inv.Total-inv.CreditedAmount, 0)
		}
	}
	return creditnotes.InvoiceState{
		Invoice:                          inv,
		Lines:                            lines,
		PriorCNTotal:                     priorCNTotal,
		PriorNetCredited:                 priorNetCredited,
		PriorInvoiceTaxExclusiveReversed: taxSums.CnTaxReversed + standaloneExclTax,
		PriorInvoiceTaxInclusiveReversed: taxSums.CnTaxInclusiveReversed + standaloneInclTax,
		StandaloneRefunded:               standaloneRefunded,
		PrepaidCreditReturned:            prepaidCreditReturned,
		PrepaidCashRefundPending:         prepaidCashRefundPending,
		PriorLineCredited:                priorLineCredited,
		PriorLineTaxCredited:             priorLineTaxCredited,
		PriorLineTaxInclusiveCredited:    priorLineTaxInclCredited,
		RefundablePayments:               refundablePayments,
		InvoiceAmountDue:                 due,
		Reg:                              reg,
		Now:                              s.now(),
	}, nil
}

func (s *Service) creditNoteByIdempotencyKey(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, key string, digest []byte) (*billing.CreditNote, bool, error) {
	row, err := q.GetCreditNoteByIdempotencyKey(ctx, gen.GetCreditNoteByIdempotencyKeyParams{MerchantID: merchantID, IdempotencyKey: key})
	if db.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !bytes.Equal(row.RequestDigest, digest) {
		return nil, false, errCreditNoteKeyReused
	}
	view, err := s.creditNoteView(ctx, q, merchantID, row)
	if err != nil {
		return nil, false, err
	}
	return view, true, nil
}

func (s *Service) creditNoteView(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, row gen.BillingCreditNote) (*billing.CreditNote, error) {
	lines, err := q.ListCreditNoteLines(ctx, gen.ListCreditNoteLinesParams{MerchantID: merchantID, CreditNoteIds: []uuid.UUID{row.ID}})
	if err != nil {
		return nil, err
	}
	var reg currency.Registry
	if currency.IsUnitCode(row.Currency) {
		if reg, err = merchantconfig.StoredRegistry(ctx, q, merchantID); err != nil {
			return nil, err
		}
	}
	var refundStatus *billing.PaymentStatus
	if row.RefundPaymentID != nil {
		statuses, err := s.creditNoteRefundStatuses(ctx, q, merchantID, []gen.BillingCreditNote{row})
		if err != nil {
			return nil, err
		}
		if st, ok := statuses[*row.RefundPaymentID]; ok {
			refundStatus = &st
		}
	}
	view, err := creditnotes.View(reg, row, lines, refundStatus)
	if err != nil {
		return nil, err
	}
	return &view, nil
}

func (s *Service) creditNoteRefundStatuses(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, rows []gen.BillingCreditNote) (map[uuid.UUID]billing.PaymentStatus, error) {
	ids := make([]uuid.UUID, 0, len(rows))
	for _, r := range rows {
		if r.RefundPaymentID != nil {
			ids = append(ids, *r.RefundPaymentID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	res, err := q.ListCreditNoteRefundStatuses(ctx, gen.ListCreditNoteRefundStatusesParams{MerchantID: merchantID, Ids: ids})
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]billing.PaymentStatus, len(res))
	for _, row := range res {
		var status string
		if row.Status != nil {
			status = *row.Status
		}
		out[row.ID] = reversalStatus(status)
	}
	return out, nil
}
