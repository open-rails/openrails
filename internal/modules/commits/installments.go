package commits

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/modules/invoices/fulfil"
	"github.com/open-rails/openrails/internal/modules/invoices/invoiceevent"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// ScheduleSpec describes inputs to SplitSchedule for evenly dividing a commit
// across Count tranches with any division remainder placed on the final tranche.
type ScheduleSpec struct {
	Kind                 billing.CommitKind
	StartsAt             time.Time
	EndsAt               time.Time
	TotalAmount          int64
	CreditAmount         *int64
	RolloverCap          *int64
	RolloverDurationDays *int
	Count                int
}

// InstallmentPlan is one validated tranche ready to persist.
type InstallmentPlan struct {
	PeriodStartsAt       time.Time
	PeriodEndsAt         time.Time
	DueAt                time.Time
	InvoiceAmount        int64
	CreditAmount         *int64
	GrantExpiresAt       *time.Time
	RolloverCap          *int64
	RolloverDurationDays *int
}

// SplitSchedule evenly splits a commit's term and amounts across spec.Count
// tranches, putting any integer division remainder on the final tranche.
func SplitSchedule(spec ScheduleSpec) ([]InstallmentPlan, error) {
	if spec.Count < 1 || spec.Count > MaxInstallments {
		return nil, apperr.Invalidf("installment_count must be between 1 and %d", MaxInstallments).WithParam("installment_count")
	}
	startsAt := spec.StartsAt.UTC().Truncate(time.Microsecond)
	endsAt := spec.EndsAt.UTC().Truncate(time.Microsecond)
	if !endsAt.After(startsAt) {
		return nil, apperr.Invalidf("ends_at must be strictly after starts_at").WithParam("ends_at")
	}
	if spec.TotalAmount < int64(spec.Count) {
		return nil, apperr.Invalidf("total_amount is too small to split across %d installments", spec.Count).WithParam("total_amount")
	}
	if spec.Kind == billing.CommitKindPrepaid {
		if spec.CreditAmount == nil || *spec.CreditAmount < int64(spec.Count) {
			return nil, apperr.Invalidf("credit_amount is too small to split across %d installments", spec.Count).WithParam("credit_amount")
		}
	}

	totalMicros := endsAt.Sub(startsAt).Microseconds()
	if totalMicros < int64(spec.Count) {
		return nil, apperr.Invalidf("commit window is too short to split into %d installments", spec.Count).WithParam("installment_count")
	}

	invBase := spec.TotalAmount / int64(spec.Count)
	invRem := spec.TotalAmount % int64(spec.Count)

	var credBase, credRem int64
	if spec.Kind == billing.CommitKindPrepaid && spec.CreditAmount != nil {
		credBase = *spec.CreditAmount / int64(spec.Count)
		credRem = *spec.CreditAmount % int64(spec.Count)
	}

	plans := make([]InstallmentPlan, 0, spec.Count)
	countBig := big.NewInt(int64(spec.Count))
	totalMicrosBig := big.NewInt(totalMicros)
	for i := range spec.Count {
		pStart := startsAt
		if i > 0 {
			off := new(big.Int).Mul(totalMicrosBig, big.NewInt(int64(i)))
			off.Quo(off, countBig)
			pStart = startsAt.Add(time.Duration(off.Int64()) * time.Microsecond)
		}
		pEnd := endsAt
		if i < spec.Count-1 {
			off := new(big.Int).Mul(totalMicrosBig, big.NewInt(int64(i+1)))
			off.Quo(off, countBig)
			pEnd = startsAt.Add(time.Duration(off.Int64()) * time.Microsecond)
		}
		if !pEnd.After(pStart) {
			return nil, apperr.Invalidf("installment %d period is empty", i+1).WithParam("installment_count")
		}
		invAmt := invBase
		if i == spec.Count-1 {
			invAmt += invRem
		}
		plan := InstallmentPlan{
			PeriodStartsAt: pStart,
			PeriodEndsAt:   pEnd,
			InvoiceAmount:  invAmt,
		}
		if spec.Kind == billing.CommitKindPrepaid {
			ca := credBase
			if i == spec.Count-1 {
				ca += credRem
			}
			exp := pEnd
			plan.DueAt = pStart
			plan.CreditAmount = &ca
			plan.GrantExpiresAt = &exp
			if spec.RolloverCap != nil {
				rc := *spec.RolloverCap
				plan.RolloverCap = &rc
			}
			if spec.RolloverDurationDays != nil {
				rd := *spec.RolloverDurationDays
				plan.RolloverDurationDays = &rd
			}
		} else {
			plan.DueAt = pEnd
		}
		plans = append(plans, plan)
	}
	return plans, nil
}

func buildExplicitSchedule(reg currency.Registry, prep preparedCommit, raw []billing.CreateCommitInstallmentParams) ([]InstallmentPlan, error) {
	if len(raw) == 0 || len(raw) > MaxInstallments {
		return nil, apperr.Invalidf("installments must contain between 1 and %d items", MaxInstallments).WithParam("installments")
	}
	plans := make([]InstallmentPlan, 0, len(raw))
	var sumInvoice, sumCredit int64
	for i, item := range raw {
		paramPrefix := fmt.Sprintf("installments[%d]", i)
		if item.PeriodStartsAt.IsZero() || item.PeriodEndsAt.IsZero() {
			return nil, apperr.Invalidf("%s requires period_starts_at and period_ends_at", paramPrefix).WithParam(paramPrefix)
		}
		pStart := item.PeriodStartsAt.UTC().Truncate(time.Microsecond)
		pEnd := item.PeriodEndsAt.UTC().Truncate(time.Microsecond)
		if !pEnd.After(pStart) {
			return nil, apperr.Invalidf("%s period_ends_at must be strictly after period_starts_at", paramPrefix).WithParam(paramPrefix)
		}
		if pStart.Before(prep.startsAt) || pEnd.After(prep.endsAt) {
			return nil, apperr.Invalidf("%s period must lie within commit [starts_at, ends_at]", paramPrefix).WithParam(paramPrefix)
		}
		invAmt, err := moneyutil.ParseWire(reg, prep.currency, item.InvoiceAmount)
		if err != nil || invAmt <= 0 {
			return nil, apperr.Invalidf("%s invoice_amount must be a positive %s amount", paramPrefix, prep.currency).WithParam(paramPrefix)
		}
		if sumInvoice > math.MaxInt64-invAmt {
			return nil, apperr.Invalidf("installments invoice_amount overflows").WithParam("installments")
		}
		sumInvoice += invAmt

		plan := InstallmentPlan{
			PeriodStartsAt: pStart,
			PeriodEndsAt:   pEnd,
			InvoiceAmount:  invAmt,
		}
		if prep.kind == billing.CommitKindPrepaid {
			creditCur := *prep.creditCurrency
			var credAmt int64
			if item.CreditAmount == nil {
				if creditCur != prep.currency {
					return nil, apperr.Invalidf("%s credit_amount is required when credit_currency differs from currency", paramPrefix).WithParam(paramPrefix)
				}
				credAmt = invAmt
			} else {
				credAmt, err = moneyutil.ParseWire(reg, creditCur, *item.CreditAmount)
				if err != nil || credAmt <= 0 {
					return nil, apperr.Invalidf("%s credit_amount must be a positive %s amount", paramPrefix, creditCur).WithParam(paramPrefix)
				}
			}
			if sumCredit > math.MaxInt64-credAmt {
				return nil, apperr.Invalidf("installments credit_amount overflows").WithParam("installments")
			}
			sumCredit += credAmt
			plan.CreditAmount = &credAmt

			if item.DueAt != nil {
				plan.DueAt = item.DueAt.UTC().Truncate(time.Microsecond)
			} else {
				plan.DueAt = pStart
			}

			if item.GrantExpiresAt != nil {
				exp := item.GrantExpiresAt.UTC().Truncate(time.Microsecond)
				if !exp.After(pStart) {
					return nil, apperr.Invalidf("%s grant_expires_at must be strictly after period_starts_at", paramPrefix).WithParam(paramPrefix)
				}
				plan.GrantExpiresAt = &exp
			} else {
				exp := pEnd
				plan.GrantExpiresAt = &exp
			}

			if item.RolloverCap != nil || item.RolloverDurationDays != nil {
				rc, rd, err := parseRolloverPolicy(reg, creditCur, item.RolloverCap, item.RolloverDurationDays)
				if err != nil {
					return nil, err
				}
				plan.RolloverCap = rc
				plan.RolloverDurationDays = rd
			} else {
				if prep.rolloverCap != nil {
					rc := *prep.rolloverCap
					plan.RolloverCap = &rc
				}
				if prep.rolloverDurationDays != nil {
					rd := *prep.rolloverDurationDays
					plan.RolloverDurationDays = &rd
				}
			}
		} else {
			if item.CreditAmount != nil || item.GrantExpiresAt != nil || item.RolloverCap != nil || item.RolloverDurationDays != nil {
				return nil, apperr.Invalidf("%s credit/rollover fields are only allowed on prepaid commits", paramPrefix).WithParam(paramPrefix)
			}
			if item.DueAt != nil {
				plan.DueAt = item.DueAt.UTC().Truncate(time.Microsecond)
			} else {
				plan.DueAt = pEnd
			}
		}
		plans = append(plans, plan)
	}
	if sumInvoice != prep.totalAmount {
		return nil, apperr.Invalidf("sum of installment invoice_amounts must equal total_amount").WithParam("installments")
	}
	if prep.kind == billing.CommitKindPrepaid && prep.creditAmount != nil && sumCredit != *prep.creditAmount {
		return nil, apperr.Invalidf("sum of installment credit_amounts must equal credit_amount").WithParam("installments")
	}
	return plans, nil
}

// processDueInstallmentLocked processes one scheduled installment inside a
// transaction that already holds LockCustomerForSpend.
func processDueInstallmentLocked(
	ctx context.Context,
	d *db.DB,
	merchantID, installmentID uuid.UUID,
	now time.Time,
	clock clockwork.Clock,
) error {
	q := d.Gen(ctx)
	inst, err := q.GetCommitInstallmentForUpdate(ctx, gen.GetCommitInstallmentForUpdateParams{
		MerchantID: merchantID,
		ID:         installmentID,
	})
	if db.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if inst.Status != string(billing.CommitInstallmentScheduled) || inst.DueAt.After(now) {
		return nil
	}
	commit, err := q.GetCommitForUpdate(ctx, gen.GetCommitForUpdateParams{
		MerchantID: merchantID,
		ID:         inst.CommitID,
	})
	if err != nil {
		return err
	}
	if commit.Status == string(billing.CommitStatusCanceled) || commit.Status == string(billing.CommitStatusCompleted) {
		return nil
	}
	if commit.Kind == string(billing.CommitKindPostpaid) {
		return processPostpaidInstallmentLocked(ctx, q, commit, inst, now)
	}
	return processPrepaidInstallmentLocked(ctx, d, commit, inst, now, clock)
}

func processPrepaidInstallmentLocked(
	ctx context.Context,
	d *db.DB,
	commit gen.BillingCommit,
	inst gen.BillingCommitInstallment,
	now time.Time,
	clock clockwork.Clock,
) error {
	q := d.Gen(ctx)
	if commit.CreditCurrency == nil || inst.CreditAmount == nil || commit.GrantOn == nil {
		return fmt.Errorf("commits: prepaid installment %s is missing credit terms", inst.ID)
	}
	number, err := q.NextInvoiceNumber(ctx, commit.MerchantID)
	if err != nil {
		return err
	}
	invoiceID := uuidutil.NewV7()
	lineID := uuidutil.NewV7()
	dueAt := now
	if commit.NetTermsDays > 0 {
		dueAt = now.AddDate(0, 0, int(commit.NetTermsDays))
	}
	metaRaw, err := json.Marshal(map[string]string{
		"commit_id":             billing.CommitID(commit.ID).String(),
		"commit_installment_id": billing.CommitInstallmentID(inst.ID).String(),
	})
	if err != nil {
		return err
	}
	if err := q.CreateInvoice(ctx, gen.CreateInvoiceParams{
		MerchantID:         commit.MerchantID,
		ID:                 invoiceID,
		CustomerID:         commit.CustomerID,
		Origin:             string(billing.InvoiceOriginMerchant),
		Currency:           commit.Currency,
		Subtotal:           inst.InvoiceAmount,
		TaxAmount:          0,
		TaxInclusiveAmount: 0,
		TaxProvider:        string(billing.TaxProviderNone),
		TaxExempt:          string(billing.TaxExemptNone),
		Total:              inst.InvoiceAmount,
		Number:             number,
		Memo:               commit.Memo,
		DueAt:              &dueAt,
		Metadata:           metaRaw,
		Now:                now,
		CollectionMethod:   commit.CollectionMethod,
	}); err != nil {
		return err
	}

	expiresDays := 365
	if inst.GrantExpiresAt != nil {
		days := int(math.Ceil(inst.GrantExpiresAt.Sub(inst.PeriodStartsAt).Hours() / 24))
		expiresDays = min(max(days, 1), 36500)
	}
	snap := models.CreditGrantSnapshot{
		Amount:           *inst.CreditAmount,
		Currency:         *commit.CreditCurrency,
		ExpiresAfterDays: expiresDays,
	}
	snapRaw, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	desc := fmt.Sprintf("Prepaid commit installment %d", inst.Sequence)
	if commit.Memo != nil && *commit.Memo != "" {
		desc = fmt.Sprintf("%s (installment %d)", *commit.Memo, inst.Sequence)
	}
	if err := q.CreateCommitInvoiceLine(ctx, gen.CreateCommitInvoiceLineParams{
		MerchantID:  commit.MerchantID,
		ID:          lineID,
		InvoiceID:   invoiceID,
		CustomerID:  commit.CustomerID,
		Position:    0,
		Description: desc,
		Amount:      inst.InvoiceAmount,
		CreditGrant: snapRaw,
		Source:      LineSourceInstallment,
		Now:         now,
	}); err != nil {
		return err
	}

	createdInv := gen.BillingInvoice{
		MerchantID:    commit.MerchantID,
		ID:            invoiceID,
		CustomerID:    commit.CustomerID,
		Status:        string(billing.InvoiceOpen),
		PaymentStatus: string(billing.PaymentIntentRequiresPaymentMethod),
		Total:         inst.InvoiceAmount,
		Currency:      commit.Currency,
		Number:        &number,
	}
	if err := invoiceevent.Enqueue(ctx, q, &createdInv, string(billing.HostEventInvoiceCreated), now, hostevents.Invoice{}); err != nil {
		return err
	}
	if err := invoiceevent.Enqueue(ctx, q, &createdInv, string(billing.HostEventInvoiceFinalized), now, hostevents.Invoice{}); err != nil {
		return err
	}

	nextStatus := string(billing.CommitInstallmentInvoiced)
	var grantID *uuid.UUID
	if *commit.GrantOn == string(billing.CommitGrantOnInvoiced) {
		grant, err := mintCommitGrant(ctx, q, commit, inst, lineID, nil, inst.InvoiceAmount, desc, now, clock)
		if err != nil {
			return err
		}
		id := grant.ID
		grantID = &id
		nextStatus = string(billing.CommitInstallmentGranted)
	}

	updatedInst, err := q.UpdateCommitInstallmentProcessed(ctx, gen.UpdateCommitInstallmentProcessedParams{
		MerchantID:    commit.MerchantID,
		ID:            inst.ID,
		Status:        nextStatus,
		InvoiceID:     &invoiceID,
		CreditGrantID: grantID,
		Now:           now,
	})
	if err != nil {
		return err
	}
	commit, err = reconcileCommitStatus(ctx, q, commit, now)
	if err != nil {
		return err
	}
	return recordCommitEvent(ctx, q, billing.HostEventCommitInstallmentInvoiced, commit, &updatedInst, now, "commit.installment_invoiced:"+updatedInst.ID.String())
}

// InstallmentFulfilmentHandler settles a paid commit_installment invoice line
// inside the invoice payment transaction.
func InstallmentFulfilmentHandler() fulfil.Handler {
	return fulfil.HandlerFunc(func(ctx context.Context, d *db.DB, req fulfil.Request) (fulfil.Result, error) {
		var paymentID *uuid.UUID
		if req.Charge != nil && req.Charge.PaymentID != uuid.Nil {
			id := req.Charge.PaymentID
			paymentID = &id
		}
		return fulfil.Result{}, settleInstallmentLine(ctx, d, *req.Invoice.Row, req.Line, paymentID, req.Now, req.Clock)
	})
}

// TrueupFulfilmentHandler settles a paid commit_trueup invoice line inside the
// invoice payment transaction and returns its service period.
func TrueupFulfilmentHandler() fulfil.Handler {
	return fulfil.HandlerFunc(func(ctx context.Context, d *db.DB, req fulfil.Request) (fulfil.Result, error) {
		svc, err := settleTrueupLine(ctx, d, *req.Invoice.Row, req.Line, req.Now)
		if err != nil {
			return fulfil.Result{}, err
		}
		if svc == nil {
			return fulfil.Result{}, nil
		}
		return fulfil.Result{
			Service: &fulfil.ServicePeriod{Starts: svc.Starts, Ends: svc.Ends, Months: svc.Months},
		}, nil
	})
}

// settleInstallmentLine settles a paid commit_installment invoice line inside
// the invoice payment transaction. For grant_on = 'paid', it mints the scoped
// credit grant linked to the payment and invoice line; for grant_on = 'invoiced',
// it marks the already-granted installment completed idempotently.
func settleInstallmentLine(
	ctx context.Context,
	d *db.DB,
	invoice gen.BillingInvoice,
	line gen.BillingInvoiceLine,
	paymentID *uuid.UUID,
	now time.Time,
	clock clockwork.Clock,
) error {
	q := d.Gen(ctx)
	inst, err := q.GetCommitInstallmentByInvoiceIDForUpdate(ctx, gen.GetCommitInstallmentByInvoiceIDForUpdateParams{
		MerchantID: invoice.MerchantID,
		InvoiceID:  invoice.ID,
	})
	if db.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	commit, err := q.GetCommitForUpdate(ctx, gen.GetCommitForUpdateParams{
		MerchantID: invoice.MerchantID,
		ID:         inst.CommitID,
	})
	if err != nil {
		return err
	}
	var grantID *uuid.UUID
	if commit.GrantOn != nil && *commit.GrantOn == string(billing.CommitGrantOnPaid) && inst.CreditGrantID == nil {
		paidBasis := line.Amount - line.DiscountAmount - line.TaxInclusiveAmount
		if paidBasis <= 0 {
			paidBasis = inst.InvoiceAmount
		}
		grant, err := mintCommitGrant(ctx, q, commit, inst, line.ID, paymentID, paidBasis, line.Description, now, clock)
		if err != nil {
			return err
		}
		id := grant.ID
		grantID = &id
	}
	if inst.Status != string(billing.CommitInstallmentCompleted) || grantID != nil {
		if _, err := q.SetCommitInstallmentSettled(ctx, gen.SetCommitInstallmentSettledParams{
			MerchantID:    invoice.MerchantID,
			ID:            inst.ID,
			Status:        string(billing.CommitInstallmentCompleted),
			CreditGrantID: grantID,
			Now:           now,
		}); err != nil {
			return err
		}
	}
	_, err = reconcileCommitStatus(ctx, q, commit, now)
	return err
}

// settleTrueupLine settles a paid commit_trueup invoice line, marking the
// postpaid installment completed and returning its service period for revenue
// recognition without creating any product access window.
func settleTrueupLine(
	ctx context.Context,
	d *db.DB,
	invoice gen.BillingInvoice,
	line gen.BillingInvoiceLine,
	now time.Time,
) (*ledger.ServicePeriod, error) {
	q := d.Gen(ctx)
	inst, err := q.GetCommitInstallmentByInvoiceIDForUpdate(ctx, gen.GetCommitInstallmentByInvoiceIDForUpdateParams{
		MerchantID: invoice.MerchantID,
		InvoiceID:  invoice.ID,
	})
	if db.IsNotFound(err) {
		if line.ServiceStartsAt != nil && line.ServiceEndsAt != nil {
			return &ledger.ServicePeriod{Starts: *line.ServiceStartsAt, Ends: *line.ServiceEndsAt}, nil
		}
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	commit, err := q.GetCommitForUpdate(ctx, gen.GetCommitForUpdateParams{
		MerchantID: invoice.MerchantID,
		ID:         inst.CommitID,
	})
	if err != nil {
		return nil, err
	}
	if inst.Status != string(billing.CommitInstallmentCompleted) {
		if _, err := q.SetCommitInstallmentSettled(ctx, gen.SetCommitInstallmentSettledParams{
			MerchantID: invoice.MerchantID,
			ID:         inst.ID,
			Status:     string(billing.CommitInstallmentCompleted),
			Now:        now,
		}); err != nil {
			return nil, err
		}
	}
	if _, err := reconcileCommitStatus(ctx, q, commit, now); err != nil {
		return nil, err
	}
	return &ledger.ServicePeriod{Starts: inst.PeriodStartsAt, Ends: inst.PeriodEndsAt}, nil
}

// HandleVoidedInvoice handles voiding an open merchant invoice linked to a
// commit installment. For grant_on = 'invoiced' prepaid commits whose credit
// grant was minted before payment, it voids any remaining unspent balance on
// that credit grant and cancels the installment.
func HandleVoidedInvoice(
	ctx context.Context,
	d *db.DB,
	invoice gen.BillingInvoice,
	now time.Time,
	clock clockwork.Clock,
) error {
	q := d.Gen(ctx)
	inst, err := q.GetCommitInstallmentByInvoiceIDForUpdate(ctx, gen.GetCommitInstallmentByInvoiceIDForUpdateParams{
		MerchantID: invoice.MerchantID,
		InvoiceID:  invoice.ID,
	})
	if db.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	commit, err := q.GetCommitForUpdate(ctx, gen.GetCommitForUpdateParams{
		MerchantID: invoice.MerchantID,
		ID:         inst.CommitID,
	})
	if err != nil {
		return err
	}
	if inst.CreditGrantID != nil {
		book := ledger.NewBook(q, invoice.MerchantID, timeutil.FirstClock(clock).Now)
		grant, err := book.Grant(ctx, *inst.CreditGrantID)
		if err != nil {
			return fmt.Errorf("commits: load grant %s for voided invoice %s: %w", *inst.CreditGrantID, invoice.ID, err)
		}
		if grant.Remaining > 0 {
			coord := ledger.Coord{Operation: ledger.OpCreditAdjustment, Source: "commit_void", SourceID: invoice.ID.String()}
			if _, err := book.DebitRefundGrant(ctx, grant, grant.Remaining, coord, nil); err != nil {
				return fmt.Errorf("commits: debit remaining credit on voided invoice %s: %w", invoice.ID, err)
			}
		}
		if _, err := q.VoidWalletGrant(ctx, gen.VoidWalletGrantParams{
			MerchantID: invoice.MerchantID,
			ID:         *inst.CreditGrantID,
			Now:        now,
		}); err != nil {
			return fmt.Errorf("commits: void grant %s: %w", *inst.CreditGrantID, err)
		}
	}
	if inst.Status != string(billing.CommitInstallmentCanceled) {
		if _, err := q.SetCommitInstallmentSettled(ctx, gen.SetCommitInstallmentSettledParams{
			MerchantID: invoice.MerchantID,
			ID:         inst.ID,
			Status:     string(billing.CommitInstallmentCanceled),
			Now:        now,
		}); err != nil {
			return err
		}
	}
	_, err = reconcileCommitStatus(ctx, q, commit, now)
	return err
}

func mintCommitGrant(
	ctx context.Context,
	q *gen.Queries,
	commit gen.BillingCommit,
	inst gen.BillingCommitInstallment,
	lineID uuid.UUID,
	paymentID *uuid.UUID,
	paidAmount int64,
	description string,
	now time.Time,
	clock clockwork.Clock,
) (gen.BillingCreditGrant, error) {
	sourceID := "commit_inst:" + inst.ID.String()
	existing, err := q.GetWalletGrantBySourceID(ctx, gen.GetWalletGrantBySourceIDParams{
		MerchantID: commit.MerchantID,
		CustomerID: commit.CustomerID,
		SourceID:   sourceID,
	})
	if err == nil {
		return existing, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return gen.BillingCreditGrant{}, err
	}
	book := ledger.NewBook(q, commit.MerchantID, func() time.Time {
		if !now.IsZero() {
			return now
		}
		return timeutil.FirstClock(clock).Now()
	})
	prio := ledger.PaidPriority
	if commit.GrantPriority != nil {
		prio = int(*commit.GrantPriority)
	}
	effective := now
	if inst.GrantExpiresAt != nil && !inst.GrantExpiresAt.After(effective) {
		effective = inst.PeriodStartsAt
	}
	var descPtr *string
	if description != "" {
		descPtr = &description
	}
	paidCur := commit.Currency
	return book.Issue(ctx, ledger.Issue{
		Customer:             commit.CustomerID,
		Currency:             *commit.CreditCurrency,
		Amount:               *inst.CreditAmount,
		Funding:              ledger.Purchase,
		Priority:             &prio,
		PaidAmount:           paidAmount,
		PaidCurrency:         &paidCur,
		Source:               LineSourceInstallment,
		SourceID:             sourceID,
		Invoker:              "openrails",
		InvoiceLine:          &lineID,
		Payment:              paymentID,
		Description:          descPtr,
		EffectiveAt:          effective,
		ExpiresAt:            inst.GrantExpiresAt,
		ApplicableProductIDs: commit.ApplicableProductIds,
		ApplicableMeterKeys:  commit.ApplicableMeterKeys,
		ApplicableOrigins:    originsFromStrings(commit.ApplicableOrigins),
	})
}

func reconcileCommitStatus(ctx context.Context, q *gen.Queries, commit gen.BillingCommit, now time.Time) (gen.BillingCommit, error) {
	if commit.Status == string(billing.CommitStatusCanceled) || commit.Status == string(billing.CommitStatusCompleted) {
		return commit, nil
	}
	insts, err := q.ListCommitInstallmentsForUpdate(ctx, gen.ListCommitInstallmentsForUpdateParams{
		MerchantID: commit.MerchantID,
		CommitID:   commit.ID,
	})
	if err != nil {
		return commit, err
	}
	if len(insts) == 0 {
		return commit, nil
	}
	allTerminal := true
	anyNonScheduled := false
	for _, inst := range insts {
		switch inst.Status {
		case string(billing.CommitInstallmentCompleted), string(billing.CommitInstallmentCanceled):
			anyNonScheduled = true
		case string(billing.CommitInstallmentScheduled):
			allTerminal = false
		default:
			allTerminal = false
			anyNonScheduled = true
		}
	}
	nextStatus := commit.Status
	switch {
	case allTerminal:
		nextStatus = string(billing.CommitStatusCompleted)
	case anyNonScheduled && commit.Status == string(billing.CommitStatusScheduled):
		nextStatus = string(billing.CommitStatusActive)
	}
	if nextStatus == commit.Status {
		return commit, nil
	}
	updated, err := q.UpdateCommitStatus(ctx, gen.UpdateCommitStatusParams{
		MerchantID: commit.MerchantID,
		ID:         commit.ID,
		Status:     nextStatus,
		Now:        now,
	})
	if err != nil {
		return commit, err
	}
	if updated.Status == string(billing.CommitStatusCompleted) {
		if err := recordCommitEvent(ctx, q, billing.HostEventCommitCompleted, updated, nil, now, "commit.completed:"+updated.ID.String()); err != nil {
			return updated, err
		}
	}
	return updated, nil
}
