package service

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

var errDuplicateResolutionNotFound = apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "Duplicate resolution not found.")

// ListDuplicateResolutions lists duplicate-billing credit resolutions newest
// first, enriched with live remaining credit and 180-day refundable ceilings.
func (s *Service) ListDuplicateResolutions(ctx context.Context, params billing.DuplicateResolutionListParams) (billing.ListPage[billing.DuplicateResolution], error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return billing.ListPage[billing.DuplicateResolution]{}, err
	}
	defer release()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return billing.ListPage[billing.DuplicateResolution]{}, err
	}
	limit, err := pagination.Limit(params.PageRequest)
	if err != nil {
		return billing.ListPage[billing.DuplicateResolution]{}, err
	}
	afterAt, afterID, err := pagination.After(params.Cursor)
	if err != nil {
		return billing.ListPage[billing.DuplicateResolution]{}, err
	}
	var custID, incID *uuid.UUID
	if !params.CustomerID.IsZero() {
		u := params.CustomerID.UUID()
		custID = &u
	}
	if !params.IncidentID.IsZero() {
		u := params.IncidentID.UUID()
		incID = &u
	}
	var status *string
	if params.Status != "" {
		switch params.Status {
		case billing.DuplicateResolutionCredited, billing.DuplicateResolutionPartiallyRefunded, billing.DuplicateResolutionRefunded:
			st := string(params.Status)
			status = &st
		default:
			return billing.ListPage[billing.DuplicateResolution]{}, apperr.Invalidf("invalid duplicate resolution status %q", params.Status).WithParam("status")
		}
	}
	q := s.rt.DB.Gen(ctx)
	rows, err := q.ListDuplicateResolutions(ctx, gen.ListDuplicateResolutionsParams{
		MerchantID:     mid.UUID(),
		CustomerID:     custID,
		IncidentID:     incID,
		Status:         status,
		AfterCreatedAt: afterAt,
		AfterID:        afterID,
		RowLimit:       pagination.Fetch(limit),
	})
	if err != nil {
		return billing.ListPage[billing.DuplicateResolution]{}, err
	}
	cut := pagination.Cut(rows, limit, func(r gen.BillingDuplicateResolution) any { return pagination.TimeID{At: r.CreatedAt, ID: r.ID} })
	items := make([]billing.DuplicateResolution, 0, len(cut.Items))
	for _, row := range cut.Items {
		view, err := s.duplicateResolutionView(ctx, q, mid.UUID(), row)
		if err != nil {
			return billing.ListPage[billing.DuplicateResolution]{}, err
		}
		items = append(items, view)
	}
	return billing.ListPage[billing.DuplicateResolution]{Items: items, HasMore: cut.HasMore, Next: cut.Next}, nil
}

// GetDuplicateResolution reads one duplicate-billing credit resolution with
// live remaining credit and 180-day refundable charge preview.
func (s *Service) GetDuplicateResolution(ctx context.Context, id billing.DuplicateResolutionID) (*billing.DuplicateResolution, error) {
	if id.IsZero() {
		return nil, apperr.Invalidf("duplicate resolution id is required").WithParam("id")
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
	row, err := q.GetDuplicateResolution(ctx, gen.GetDuplicateResolutionParams{
		MerchantID: mid.UUID(),
		ID:         id.UUID(),
	})
	if db.IsNotFound(err) {
		return nil, errDuplicateResolutionNotFound
	}
	if err != nil {
		return nil, err
	}
	view, err := s.duplicateResolutionView(ctx, q, mid.UUID(), row)
	if err != nil {
		return nil, err
	}
	return &view, nil
}

// ConvertDuplicateResolutionToRefund atomically debits remaining unspent credit
// from the resolution's grants (under LockCustomerForSpend + FOR UPDATE)
// and converts up to the eligible 180-day duplicate charges into
// cash refunds newest-first. Any charges older than 180 days or multi-charge
// CCBill remain safely in the customer's prepaid credit balance.
// A refund the customer never got gives its slice back as a new grant like
// the original, and a later click converts it again.
func (s *Service) ConvertDuplicateResolutionToRefund(ctx context.Context, id billing.DuplicateResolutionID, params billing.ConvertDuplicateResolutionToRefundParams) (*billing.DuplicateResolutionRefundResult, error) {
	if id.IsZero() {
		return nil, apperr.Invalidf("duplicate resolution id is required").WithParam("id")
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
	now := s.now().UTC()
	reason := strings.TrimSpace(params.Reason)
	if len(reason) > 1024 {
		return nil, apperr.Invalidf("reason must be at most 1024 bytes").WithParam("reason")
	}
	if reason == "" {
		reason = "Duplicate billing credit converted to refund"
	}

	// Pre-read resolution and candidate 180d charges outside the tx so
	// destructive command admissions can be batched before acquiring customer locks.
	q := s.rt.DB.Gen(ctx)
	initial, err := q.GetDuplicateResolution(ctx, gen.GetDuplicateResolutionParams{
		MerchantID: mid.UUID(),
		ID:         id.UUID(),
	})
	if db.IsNotFound(err) {
		return nil, errDuplicateResolutionNotFound
	}
	if err != nil {
		return nil, err
	}
	_, preBudget, err := resolutionGrants(ctx, q, mid.UUID(), initial, now)
	if err != nil {
		return nil, err
	}
	previewSlices, duplicateCustomer, err := s.planDuplicateRefundSlices(ctx, q, mid.UUID(), initial, now)
	if err != nil {
		return nil, err
	}
	// Settle accrued usage before sizing the admissions and the exact debits.
	if preBudget > 0 && len(previewSlices) > 0 {
		err = s.rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			book := ledger.NewBook(s.rt.DB.NewWithPgxTx(tx).Gen(ctx), mid.UUID(), func() time.Time { return now })
			if err := book.LockCustomer(ctx, initial.CustomerID); err != nil {
				return err
			}
			_, err := book.SettleRunningCharges(ctx, initial.CustomerID, initial.Currency, now)
			return err
		})
		if err != nil {
			return nil, fmt.Errorf("settle usage before converting duplicate credit: %w", err)
		}
		_, preBudget, err = resolutionGrants(ctx, q, mid.UUID(), initial, now)
		if err != nil {
			return nil, err
		}
	}
	if preBudget > 0 && len(previewSlices) > 0 && s.rt.DestructiveAdmissions != nil {
		var cmds []destructive.Command
		for _, sl := range previewSlices {
			if preBudget <= 0 {
				break
			}
			sliceAmt := min(sl.amount, preBudget)
			if sliceAmt <= 0 {
				continue
			}
			amtWire, ferr := moneyutil.FormatMoney(sliceAmt, initial.Currency)
			if ferr != nil {
				return nil, ferr
			}
			req := billing.RefundPaymentParams{
				Amount:       amtWire,
				Reason:       reason,
				RefundReason: billing.RefundDuplicate,
			}
			key, err := duplicateConversionRefundKey(ctx, q, mid.UUID(), initial.ID, sl.paymentID)
			if err != nil {
				return nil, err
			}
			cmd, cerr := s.RefundCommand(ctx, sl.paymentID, req, key)
			if cerr != nil {
				return nil, cerr
			}
			cmds = append(cmds, cmd)
			preBudget -= sliceAmt
		}
		if len(cmds) > 0 {
			admitted, aerr := s.rt.DestructiveAdmissions.AdmitBatch(ctx, cmds)
			if aerr != nil {
				return nil, aerr
			}
			ctx = destructive.BindPreparedActions(ctx, admitted)
		}
	}

	var (
		debitedTotal    int64
		alreadySpent    bool
		preparedRefunds []*adminRefundPrepared
	)
	err = s.rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txDB := s.rt.DB.NewWithPgxTx(tx)
		txq := txDB.Gen(ctx)
		if _, err := txq.LockCustomersForSpend(ctx, gen.LockCustomersForSpendParams{
			MerchantID: mid.UUID(),
			Ids:        []uuid.UUID{initial.CustomerID, duplicateCustomer},
		}); err != nil {
			return err
		}
		res, err := txq.LockDuplicateResolution(ctx, gen.LockDuplicateResolutionParams{
			MerchantID: mid.UUID(),
			ID:         id.UUID(),
		})
		if err != nil {
			return err
		}
		grants, budget, err := resolutionGrants(ctx, txq, mid.UUID(), res, now)
		if err != nil {
			return err
		}
		if budget <= 0 {
			alreadySpent = true
			return nil
		}

		slices, dupCustomerID, err := s.planDuplicateRefundSlices(ctx, txq, mid.UUID(), res, now)
		if err != nil {
			return err
		}
		book := ledger.NewBook(txq, mid.UUID(), s.now)
		paymentService := payments.NewPaymentService(txDB, s.rt.Clock)
		for _, sl := range slices {
			if budget <= 0 {
				break
			}
			sliceAmt := min(sl.amount, budget)
			if sliceAmt <= 0 {
				continue
			}
			amtWire, ferr := moneyutil.FormatMoney(sliceAmt, res.Currency)
			if ferr != nil {
				return ferr
			}
			req := billing.RefundPaymentParams{
				Amount:       amtWire,
				Reason:       reason,
				RefundReason: billing.RefundDuplicate,
			}
			key, err := duplicateConversionRefundKey(ctx, txq, mid.UUID(), res.ID, sl.paymentID)
			if err != nil {
				return err
			}
			sliceCtx := ctx
			if s.rt.DestructiveAdmissions != nil {
				cmd, cerr := s.RefundCommand(ctx, sl.paymentID, req, key)
				if cerr != nil {
					return cerr
				}
				var aerr error
				sliceCtx, _, aerr = destructive.AdmitCommand(ctx, s.rt.DestructiveAdmissions, cmd)
				if aerr != nil {
					return aerr
				}
			}
			prep, perr := s.prepareRefund(sliceCtx, txDB, paymentService, sl.paymentID, req, key, nil, res.ID)
			if perr != nil {
				return perr
			}
			// credit_transactions_payment_id_fkey requires (merchant_id, customer_id, payment_id)
			// to match billing.payments; for cross-account email duplicates where dup's
			// payment belongs to another customer, pass nil payment_id while encoding both
			// payment IDs in coord.SourceID.
			var txPaymentID *uuid.UUID
			if dupCustomerID == res.CustomerID {
				pid := prep.reservationID
				txPaymentID = &pid
			}
			coord := ledger.Coord{
				Operation: ledger.OpCreditAdjustment,
				Source:    "duplicate_refund_conversion",
				SourceID:  fmt.Sprintf("%s:%s:%s", res.ID, sl.paymentID, prep.reservationID),
			}
			left := sliceAmt
			for i := range grants {
				if left == 0 {
					break
				}
				grant := &grants[i]
				take := min(left, grant.Remaining)
				if take == 0 {
					continue
				}
				if err := book.DebitRefundGrant(ctx, *grant, take, coord, txPaymentID); err != nil {
					return fmt.Errorf("debit duplicate resolution credit grant: %w", err)
				}
				grant.Remaining -= take
				left -= take
			}
			budget -= sliceAmt
			debitedTotal += sliceAmt
			preparedRefunds = append(preparedRefunds, prep)
		}
		if debitedTotal > 0 {
			nextStatus := billing.DuplicateResolutionPartiallyRefunded
			if budget == 0 {
				nextStatus = billing.DuplicateResolutionRefunded
			}
			_, err = txq.RecordDuplicateResolutionRefund(ctx, gen.RecordDuplicateResolutionRefundParams{
				MerchantID: mid.UUID(),
				ID:         res.ID,
				Delta:      debitedTotal,
				Status:     string(nextStatus),
				Now:        now,
			})
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Execute every prepared durable refund inline after commit; any parked or
	// retryable refund stays durably tracked in billing.actions.
	for _, prep := range preparedRefunds {
		if _, _, rerr := s.issuePreparedRefund(ctx, prep); rerr != nil {
			s.Log.WarnContext(ctx, "duplicate resolution refund did not settle inline",
				logx.Err(rerr), "resolution_id", id.String(), "refund_action_id", prep.intentID)
		}
	}

	updatedRow, err := q.GetDuplicateResolution(ctx, gen.GetDuplicateResolutionParams{MerchantID: mid.UUID(), ID: id.UUID()})
	if err != nil {
		return nil, fmt.Errorf("reload duplicate resolution: %w", err)
	}
	view, err := s.duplicateResolutionView(ctx, q, mid.UUID(), updatedRow)
	if err != nil {
		return nil, err
	}
	reservationIDs := make([]uuid.UUID, 0, len(preparedRefunds))
	for _, prep := range preparedRefunds {
		reservationIDs = append(reservationIDs, prep.reservationID)
	}
	reservations, err := q.ListPaymentsByIDs(ctx, gen.ListPaymentsByIDsParams{MerchantID: mid.UUID(), Ids: reservationIDs})
	if err != nil {
		return nil, fmt.Errorf("read conversion refund outcomes: %w", err)
	}
	money := moneyutil.Wire{}
	outcome := func(status string) billing.DuplicateResolutionRefundOutcome {
		ids := []billing.PaymentID{}
		var total int64
		for i := range reservations {
			r := &reservations[i]
			if payments.StatusOf(r) == status {
				total -= r.Amount
				ids = append(ids, billing.PaymentID(r.ID))
			}
		}
		return billing.DuplicateResolutionRefundOutcome{Amount: money.Amount(total, updatedRow.Currency), RefundIDs: ids}
	}
	out := &billing.DuplicateResolutionRefundResult{
		Resolution:      view,
		Settled:         outcome(payments.PaymentStatusSucceededValue),
		Pending:         outcome(payments.PaymentStatusPendingValue),
		Returned:        outcome(payments.PaymentStatusFailedValue),
		RemainingCredit: view.RemainingCredit,
		AlreadySpent:    alreadySpent,
	}
	if money.Err != nil {
		return nil, money.Err
	}
	return out, nil
}

type duplicateRefundSlice struct {
	paymentID uuid.UUID
	amount    int64
}

func duplicateConversionRefundKey(ctx context.Context, q *gen.Queries, merchantID, resID, paymentID uuid.UUID) (string, error) {
	key := "dupr-refund:" + resID.String() + ":" + paymentID.String()
	last, err := q.GetLastDuplicateConversionRefund(ctx, gen.GetLastDuplicateConversionRefundParams{
		MerchantID: merchantID, ResolutionID: resID, PaymentID: paymentID,
	})
	if db.IsNotFound(err) {
		return key, nil
	}
	if err != nil {
		return "", fmt.Errorf("load last duplicate conversion refund: %w", err)
	}
	return key + ":after:" + last.String(), nil
}

func resolutionGrants(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, res gen.BillingDuplicateResolution, now time.Time) ([]gen.BillingCreditGrant, int64, error) {
	grants, err := q.ListDuplicateResolutionGrants(ctx, gen.ListDuplicateResolutionGrantsParams{
		MerchantID: merchantID, CustomerID: res.CustomerID, GrantID: res.CreditGrantID, ResolutionID: res.ID, AsOf: now, Currency: res.Currency,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("list duplicate resolution grants: %w", err)
	}
	var remaining int64
	for _, grant := range grants {
		remaining += grant.Remaining
	}
	return grants, remaining, nil
}

func (s *Service) planDuplicateRefundSlices(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, res gen.BillingDuplicateResolution, now time.Time) ([]duplicateRefundSlice, uuid.UUID, error) {
	kept, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: merchantID, ID: res.KeptSubscriptionID})
	if err != nil {
		return nil, uuid.Nil, fmt.Errorf("load kept subscription %s: %w", res.KeptSubscriptionID, err)
	}
	dup, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: merchantID, ID: res.DuplicateSubscriptionID})
	if err != nil {
		return nil, uuid.Nil, fmt.Errorf("load duplicate subscription %s: %w", res.DuplicateSubscriptionID, err)
	}
	since := kept.CreatedAt.UTC()
	if kept.StartedAt != nil {
		since = kept.StartedAt.UTC()
	}
	charges, err := q.DuplicateSubscriptionCharges(ctx, gen.DuplicateSubscriptionChargesParams{
		MerchantID:     merchantID,
		SubscriptionID: res.DuplicateSubscriptionID,
		Since:          since,
	})
	if err != nil {
		return nil, uuid.Nil, err
	}
	var slices []duplicateRefundSlice
	for _, c := range charges {
		if !strings.EqualFold(c.Currency, res.Currency) {
			continue
		}
		net := max(c.Amount-c.Returned, 0)
		if net <= 0 {
			continue
		}
		if !incidents.WithinRefundWindow(c.OccurredAt, now) {
			continue
		}
		if models.DerefStr(c.Rail) == string(models.RailCCBill) {
			if why := s.CCBillRefundable(ctx, c.ID); why != nil {
				continue
			}
		}
		slices = append(slices, duplicateRefundSlice{paymentID: c.ID, amount: net})
	}
	return slices, dup.CustomerID, nil
}

func (s *Service) duplicateResolutionView(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, row gen.BillingDuplicateResolution) (billing.DuplicateResolution, error) {
	now := s.now().UTC()
	_, remaining, err := resolutionGrants(ctx, q, merchantID, row, now)
	if err != nil {
		return billing.DuplicateResolution{}, err
	}
	slices, _, err := s.planDuplicateRefundSlices(ctx, q, merchantID, row, now)
	if err != nil {
		return billing.DuplicateResolution{}, err
	}
	var refundable180d int64
	var refundableCount int
	budget := remaining
	for _, sl := range slices {
		if budget <= 0 {
			break
		}
		take := min(sl.amount, budget)
		if take > 0 {
			refundable180d += take
			refundableCount++
			budget -= take
		}
	}
	var incID *billing.IncidentID
	if row.IncidentID != nil {
		id := billing.IncidentID(*row.IncidentID)
		incID = &id
	}
	money := moneyutil.Wire{}
	out := billing.DuplicateResolution{
		ID:                      billing.DuplicateResolutionID(row.ID),
		IncidentID:              incID,
		CustomerID:              billing.CustomerID(row.CustomerID),
		KeptSubscriptionID:      billing.SubscriptionID(row.KeptSubscriptionID),
		DuplicateSubscriptionID: billing.SubscriptionID(row.DuplicateSubscriptionID),
		CreditGrantID:           billing.CreditGrantID(row.CreditGrantID),
		Currency:                catalog.Currency(row.Currency),
		CreditAmount:            money.Amount(row.CreditAmount, row.Currency),
		RemainingCredit:         money.Amount(remaining, row.Currency),
		RefundedAmount:          money.Amount(row.RefundedAmount, row.Currency),
		Refundable180dAmount:    money.Amount(refundable180d, row.Currency),
		Refundable180dCount:     refundableCount,
		Status:                  billing.DuplicateResolutionStatus(row.Status),
		CreatedAt:               row.CreatedAt.UTC(),
		RefundedAt:              row.RefundedAt,
		UpdatedAt:               row.UpdatedAt.UTC(),
	}
	return out, money.Err
}
