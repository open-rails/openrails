package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/tax"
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
	var result billing.ListPage[billing.DuplicateResolution]
	var reads []duplicateResolutionRead
	err = s.rt.DB.ReadSnapshot(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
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
			return err
		}
		cut := pagination.Cut(rows, limit, func(r gen.BillingDuplicateResolution) any { return pagination.TimeID{At: r.CreatedAt, ID: r.ID} })
		reads = make([]duplicateResolutionRead, 0, len(cut.Items))
		for _, row := range cut.Items {
			view, err := s.duplicateResolutionView(ctx, q, mid.UUID(), row)
			if err != nil {
				return err
			}
			reads = append(reads, view)
		}
		result = billing.ListPage[billing.DuplicateResolution]{HasMore: cut.HasMore, Next: cut.Next}
		return nil
	})
	if err != nil {
		return result, err
	}
	result.Items = make([]billing.DuplicateResolution, 0, len(reads))
	for _, read := range reads {
		view, err := s.previewDuplicateRefund(ctx, read)
		if err != nil {
			return billing.ListPage[billing.DuplicateResolution]{}, err
		}
		result.Items = append(result.Items, view)
	}
	return result, nil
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
	var read duplicateResolutionRead
	err = s.rt.DB.ReadSnapshot(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		row, err := q.GetDuplicateResolution(ctx, gen.GetDuplicateResolutionParams{MerchantID: mid.UUID(), ID: id.UUID()})
		if db.IsNotFound(err) {
			return errDuplicateResolutionNotFound
		}
		if err != nil {
			return err
		}
		read, err = s.duplicateResolutionView(ctx, q, mid.UUID(), row)
		return err
	})
	if err != nil {
		return nil, err
	}
	view, err := s.previewDuplicateRefund(ctx, read)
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
func (s *Service) ConvertDuplicateResolutionToRefund(ctx context.Context, idempotencyKey string, id billing.DuplicateResolutionID, params billing.ConvertDuplicateResolutionToRefundParams) (*billing.DuplicateResolutionRefundResult, error) {
	if id.IsZero() {
		return nil, apperr.Invalidf("duplicate resolution id is required").WithParam("id")
	}
	key, err := RequireIdempotencyKey(idempotencyKey)
	if err != nil {
		return nil, err
	}
	reason := strings.TrimSpace(params.Reason)
	if len(reason) > 1024 {
		return nil, apperr.Invalidf("reason must be at most 1024 bytes").WithParam("reason")
	}
	if reason == "" {
		reason = "Duplicate billing credit converted to refund"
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
	lookup := gen.GetDuplicateRefundRequestParams{MerchantID: mid.UUID(), ResolutionID: id.UUID(), IdempotencyKey: key}
	q := s.rt.DB.Gen(ctx)
	request, err := q.GetDuplicateRefundRequest(ctx, lookup)
	if err == nil {
		return s.duplicateRefundResult(ctx, request, reason)
	}
	if !db.IsNotFound(err) {
		return nil, err
	}
	initial, err := q.GetDuplicateResolution(ctx, gen.GetDuplicateResolutionParams{MerchantID: mid.UUID(), ID: id.UUID()})
	if db.IsNotFound(err) {
		return nil, errDuplicateResolutionNotFound
	}
	if err != nil {
		return nil, err
	}

	// Settle accrual before calculating the amounts to admit. The reservation
	// transaction re-reads the balance and eligible charges under both spend locks.
	_, previewBudget, err := resolutionGrants(ctx, q, mid.UUID(), initial, now)
	if err != nil {
		return nil, err
	}
	eligible, duplicateCustomer, err := s.planDuplicateRefundSlices(ctx, q, mid.UUID(), initial, now)
	if err != nil {
		return nil, err
	}
	if previewBudget > 0 && len(eligible) > 0 {
		err = s.rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			book := ledger.NewBook(gen.New(tx), mid.UUID(), func() time.Time { return now })
			if err := book.LockCustomer(ctx, initial.CustomerID); err != nil {
				return err
			}
			_, err := book.SettleRunningCharges(ctx, initial.CustomerID, initial.Currency, now)
			return err
		})
		if err != nil {
			return nil, fmt.Errorf("settle usage before converting duplicate credit: %w", err)
		}
		_, previewBudget, err = resolutionGrants(ctx, q, mid.UUID(), initial, now)
		if err != nil {
			return nil, err
		}
	}

	eligible = s.readyDuplicateRefundSlices(ctx, eligible)
	preview := sizeDuplicateRefundSlices(eligible, previewBudget, tax.MinorUnitStep(initial.Currency))
	admitted, err := s.admitDuplicateRefunds(ctx, initial, key, reason, preview)
	if err != nil {
		// Another confirmation may have booked the refunds after this preview.
		request, readErr := q.GetDuplicateRefundRequest(ctx, lookup)
		if readErr == nil {
			return s.duplicateRefundResult(ctx, request, reason)
		}
		if !db.IsNotFound(readErr) {
			return nil, readErr
		}
		_, available, readErr := resolutionGrants(ctx, q, mid.UUID(), initial, now)
		if readErr != nil {
			return nil, readErr
		}
		if available > 0 {
			return nil, err
		}
	}
	if s.rt.DestructiveAdmissions != nil {
		ctx = destructive.BindPreparedActions(ctx, admitted)
	}

	customerLocks := gen.LockCustomersForSpendParams{MerchantID: mid.UUID(), Ids: []uuid.UUID{initial.CustomerID, duplicateCustomer}}
	var prepared []*adminRefundPrepared
	err = s.rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txDB := s.rt.DB.NewWithPgxTx(tx)
		txq := gen.New(tx)
		if _, err := txq.LockCustomersForSpend(ctx, customerLocks); err != nil {
			return err
		}
		// The kept spend lock serializes confirmations, including ones with
		// no eligible refunds. The replay read must happen after that lock.
		request, err = txq.GetDuplicateRefundRequest(ctx, lookup)
		if err == nil {
			return s.finishUnusedDuplicateAdmissions(ctx, tx, admitted)
		}
		if !db.IsNotFound(err) {
			return err
		}
		grants, budget, err := resolutionGrants(ctx, txq, mid.UUID(), initial, now)
		if err != nil {
			return err
		}
		ids := []uuid.UUID{}
		if budget > 0 {
			eligible, _, err := s.planDuplicateRefundSlices(ctx, txq, mid.UUID(), initial, now)
			if err != nil {
				return err
			}
			// Credential readiness is checked before taking the locks. Only
			// a previously qualified CCBill charge can be selected here.
			eligible = slices.DeleteFunc(eligible, func(slice duplicateRefundSlice) bool {
				return slice.whole && !slices.ContainsFunc(preview, func(prior duplicateRefundSlice) bool {
					return prior.paymentID == slice.paymentID
				})
			})
			book := ledger.NewBook(txq, mid.UUID(), func() time.Time { return now })
			paymentService := payments.NewPaymentService(txDB, s.rt.Clock)
			for _, slice := range sizeDuplicateRefundSlices(eligible, budget, tax.MinorUnitStep(initial.Currency)) {
				req, err := slice.refundParams(initial.Currency, reason)
				if err != nil {
					return err
				}
				sliceKey := slice.refundKey(initial.ID, key)
				sliceCtx := ctx
				if s.rt.DestructiveAdmissions != nil {
					cmd, err := destructive.CommandFromContextExplicit(ctx, destructive.Refund, slice.paymentID.String(), "refund:"+slice.paymentID.String()+":"+sliceKey, req)
					if err != nil {
						return err
					}
					bound, action, err := destructive.AdmitCommand(ctx, s.rt.DestructiveAdmissions, cmd)
					if err != nil {
						return err
					}
					locked, err := txq.LockDestructiveAction(ctx, gen.LockDestructiveActionParams{MerchantID: mid.UUID(), ID: action.ID})
					if err != nil {
						return err
					}
					if locked.State == string(destructive.StateNoEffect) {
						return destructive.ErrConflict
					}
					sliceCtx = bound
				}
				prep, err := s.prepareRefund(sliceCtx, txDB, paymentService, slice.paymentID, req, sliceKey, nil, initial.ID)
				if err != nil {
					return err
				}
				// The refund can belong to a different customer from the grant.
				var payment *uuid.UUID
				if duplicateCustomer == initial.CustomerID {
					payment = &prep.reservationID
				}
				coord := ledger.Coord{Operation: ledger.OpCreditAdjustment, Source: "duplicate_refund_conversion",
					SourceID: fmt.Sprintf("%s:%s:%s", initial.ID, slice.paymentID, prep.reservationID)}
				left := slice.amount
				for i := range grants {
					if left == 0 {
						break
					}
					grant := &grants[i]
					take := min(left, grant.Remaining)
					if take > 0 {
						if _, err := book.DebitRefundGrant(ctx, *grant, take, coord, payment); err != nil {
							return fmt.Errorf("debit duplicate resolution credit grant: %w", err)
						}
						grant.Remaining -= take
						left -= take
					}
				}
				ids = append(ids, prep.reservationID)
				prepared = append(prepared, prep)
			}
		}
		request, err = txq.CreateDuplicateRefundRequest(ctx, gen.CreateDuplicateRefundRequestParams{
			MerchantID: mid.UUID(), ResolutionID: id.UUID(), IdempotencyKey: key, Reason: reason,
			ReservationIds: ids, AlreadySpent: budget == 0,
		})
		if err != nil {
			return err
		}
		return s.finishUnusedDuplicateAdmissions(ctx, tx, admitted)
	})
	if err != nil {
		if len(admitted) == 0 {
			return nil, err
		}
		writeCtx, cancel := intents.LedgerWriteContext(ctx)
		defer cancel()
		releaseErr := s.rt.DB.MerchantTx(writeCtx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := gen.New(tx).LockCustomersForSpend(ctx, customerLocks); err != nil {
				return err
			}
			return s.finishUnusedDuplicateAdmissions(ctx, tx, admitted)
		})
		return nil, errors.Join(err, releaseErr)
	}
	for _, prep := range prepared {
		if _, _, err := s.issuePreparedRefund(ctx, prep); err != nil {
			s.Log.WarnContext(ctx, "duplicate resolution refund did not settle inline",
				logx.Err(err), "resolution_id", id.String(), "refund_action_id", prep.intentID)
		}
	}
	return s.duplicateRefundResult(ctx, request, reason)
}

func (s *Service) admitDuplicateRefunds(ctx context.Context, res gen.BillingDuplicateResolution, key, reason string, slices []duplicateRefundSlice) ([]destructive.Action, error) {
	if len(slices) == 0 || s.rt.DestructiveAdmissions == nil {
		return nil, nil
	}
	cmds := make([]destructive.Command, 0, len(slices))
	for _, slice := range slices {
		req, err := slice.refundParams(res.Currency, reason)
		if err != nil {
			return nil, err
		}
		cmd, err := s.RefundCommand(ctx, slice.paymentID, req, slice.refundKey(res.ID, key))
		if err != nil {
			return nil, err
		}
		cmds = append(cmds, cmd)
	}
	return s.rt.DestructiveAdmissions.AdmitBatch(ctx, cmds)
}

// The spend locks prevent another confirmation from attaching a provider
// operation to these admissions while we release the ones it did not use.
func (s *Service) finishUnusedDuplicateAdmissions(ctx context.Context, tx pgx.Tx, admitted []destructive.Action) error {
	q := gen.New(tx)
	for _, action := range admitted {
		if action.State != destructive.StateReserved {
			continue
		}
		provider, err := q.DestructiveActionProviderState(ctx, gen.DestructiveActionProviderStateParams{
			MerchantID: action.MerchantID, ID: action.ID,
		})
		if err != nil {
			return err
		}
		if !provider.Pending && !provider.Succeeded {
			if err := s.rt.DestructiveAdmissions.FinishTx(ctx, tx, action.MerchantID, action.ID, destructive.OutcomeNoEffect, ""); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) duplicateRefundResult(ctx context.Context, request gen.BillingDuplicateRefundRequest, reason string) (*billing.DuplicateResolutionRefundResult, error) {
	if request.Reason != reason {
		return nil, api.Coded(billing.CodeIdempotencyKeyReused, "idempotency key was already used with a different conversion reason")
	}
	var out billing.DuplicateResolutionRefundResult
	var read duplicateResolutionRead
	err := s.rt.DB.ReadSnapshot(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		row, err := q.GetDuplicateResolution(ctx, gen.GetDuplicateResolutionParams{MerchantID: request.MerchantID, ID: request.ResolutionID})
		if err != nil {
			return err
		}
		read, err = s.duplicateResolutionView(ctx, q, request.MerchantID, row)
		if err != nil {
			return err
		}
		reservations, err := q.ListPaymentsByIDs(ctx, gen.ListPaymentsByIDsParams{MerchantID: request.MerchantID, Ids: request.ReservationIds})
		if err != nil {
			return err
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
			return billing.DuplicateResolutionRefundOutcome{Amount: money.Amount(total, row.Currency), RefundIDs: ids}
		}
		out = billing.DuplicateResolutionRefundResult{
			RemainingCredit: read.view.RemainingCredit, AlreadySpent: request.AlreadySpent,
			Settled: outcome(payments.PaymentStatusSucceededValue), Pending: outcome(payments.PaymentStatusPendingValue),
			Returned: outcome(payments.PaymentStatusFailedValue),
		}
		return money.Err
	})
	if err != nil {
		return nil, err
	}
	out.Resolution, err = s.previewDuplicateRefund(ctx, read)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

type duplicateRefundSlice struct {
	paymentID uuid.UUID
	amount    int64
	whole     bool
	ccbill    *gen.BillingPayment
}

func (slice duplicateRefundSlice) refundKey(resolutionID uuid.UUID, key string) string {
	confirmation := uuid.NewSHA1(resolutionID, []byte(key))
	return "dupr-refund:" + resolutionID.String() + ":" + slice.paymentID.String() + ":" + confirmation.String() + ":" + strconv.FormatInt(slice.amount, 10)
}

func (slice duplicateRefundSlice) refundParams(currency, reason string) (billing.RefundPaymentParams, error) {
	amount, err := moneyutil.FormatMoney(slice.amount, currency)
	return billing.RefundPaymentParams{Amount: amount, Reason: reason, RefundReason: billing.RefundDuplicate}, err
}

func sizeDuplicateRefundSlices(eligible []duplicateRefundSlice, budget, step int64) []duplicateRefundSlice {
	var slices []duplicateRefundSlice
	for _, slice := range eligible {
		if budget < step {
			break
		}
		take := min(slice.amount, budget)
		take -= take % step
		if take == 0 || (slice.whole && take != slice.amount) {
			continue
		}
		slice.amount = take
		slices = append(slices, slice)
		budget -= take
	}
	return slices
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
		if !incidents.WithinRefundWindow(c.OccurredAt, now) {
			continue
		}
		rail := models.DerefStr(c.Rail)
		if rail != string(models.RailNMI) && rail != string(models.RailStripe) && rail != string(models.RailCCBill) {
			continue
		}
		net := max(c.Amount-c.Returned, 0)
		if net == 0 {
			continue
		}
		claim, err := q.PaymentUnbookedDisputeAmount(ctx, gen.PaymentUnbookedDisputeAmountParams{
			MerchantID: merchantID, PaymentID: c.ID, ChargeAmount: c.Amount,
		})
		if err != nil {
			return nil, uuid.Nil, err
		}
		net = max(net-claim, 0)
		if ceiling, limited, err := invoiceCreditNoteRefundCeiling(ctx, q, merchantID, c.ID, c.InvoiceID); err != nil {
			return nil, uuid.Nil, err
		} else if limited {
			net = min(net, ceiling)
		}
		if net <= 0 {
			continue
		}
		slice := duplicateRefundSlice{paymentID: c.ID, amount: net, whole: rail == string(models.RailCCBill)}
		if slice.whole {
			if net != c.Amount {
				continue
			}
			payment, err := q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: merchantID, ID: c.ID})
			if err != nil {
				return nil, uuid.Nil, err
			}
			if _, err = intents.CCBillRefundTarget(ctx, q, &payment, net, c.Returned); errors.Is(err, intents.ErrCCBillRefundUnsupported) {
				continue
			} else if err != nil {
				return nil, uuid.Nil, err
			}
			slice.ccbill = &payment
		}
		slices = append(slices, slice)
	}
	return slices, dup.CustomerID, nil
}

type duplicateResolutionRead struct {
	view      billing.DuplicateResolution
	remaining int64
	eligible  []duplicateRefundSlice
}

func (s *Service) readyDuplicateRefundSlices(ctx context.Context, eligible []duplicateRefundSlice) []duplicateRefundSlice {
	return slices.DeleteFunc(eligible, func(slice duplicateRefundSlice) bool {
		return slice.whole && s.ccbillRefundsReady(ctx, slice.ccbill) != nil
	})
}

func (s *Service) previewDuplicateRefund(ctx context.Context, read duplicateResolutionRead) (billing.DuplicateResolution, error) {
	view, currency := read.view, string(read.view.Currency)
	slices := sizeDuplicateRefundSlices(s.readyDuplicateRefundSlices(ctx, read.eligible), read.remaining, tax.MinorUnitStep(currency))
	var total int64
	for _, slice := range slices {
		total += slice.amount
	}
	var err error
	view.Refundable180dAmount, err = moneyutil.FormatMoney(total, currency)
	view.Refundable180dCount = len(slices)
	return view, err
}

func (s *Service) duplicateResolutionView(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, row gen.BillingDuplicateResolution) (duplicateResolutionRead, error) {
	now := s.now().UTC()
	_, remaining, err := resolutionGrants(ctx, q, merchantID, row, now)
	if err != nil {
		return duplicateResolutionRead{}, err
	}
	slices, _, err := s.planDuplicateRefundSlices(ctx, q, merchantID, row, now)
	if err != nil {
		return duplicateResolutionRead{}, err
	}
	totals, err := q.DuplicateResolutionRefundTotals(ctx, gen.DuplicateResolutionRefundTotalsParams{MerchantID: merchantID, ResolutionID: row.ID, CreatedAt: row.CreatedAt, CustomerID: row.CustomerID})
	if err != nil {
		return duplicateResolutionRead{}, err
	}
	status := billing.DuplicateResolutionCredited
	if totals.Settled >= row.CreditAmount {
		status = billing.DuplicateResolutionRefunded
	} else if totals.Settled > 0 {
		status = billing.DuplicateResolutionPartiallyRefunded
	}
	var refundedAt *time.Time
	if totals.Settled > 0 {
		at := totals.RefundedAt.UTC()
		refundedAt = &at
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
		RefundedAmount:          money.Amount(totals.Settled, row.Currency),
		PendingRefundAmount:     money.Amount(totals.Pending, row.Currency),
		Status:                  status,
		CreatedAt:               row.CreatedAt.UTC(),
		RefundedAt:              refundedAt,
		UpdatedAt:               totals.UpdatedAt.UTC(),
	}
	return duplicateResolutionRead{view: out, remaining: remaining, eligible: slices}, money.Err
}
