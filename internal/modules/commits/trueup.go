package commits

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/modules/invoices/invoiceevent"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// ComputeShortfall returns the postpaid MARC shortfall amount for a period
// given the committed minimum and evaluated qualifying spend.
func ComputeShortfall(minimum, qualifiedSpend int64) int64 {
	if minimum <= 0 {
		return 0
	}
	if qualifiedSpend < 0 {
		qualifiedSpend = 0
	}
	if qualifiedSpend >= minimum {
		return 0
	}
	return minimum - qualifiedSpend
}

func processPostpaidInstallmentLocked(
	ctx context.Context,
	q *gen.Queries,
	commit gen.BillingCommit,
	inst gen.BillingCommitInstallment,
	now time.Time,
) error {
	qualified, err := q.SumPostpaidQualifiedSpend(ctx, gen.SumPostpaidQualifiedSpendParams{
		MerchantID:           commit.MerchantID,
		CustomerID:           commit.CustomerID,
		Currency:             commit.Currency,
		PeriodStartsAt:       inst.PeriodStartsAt,
		PeriodEndsAt:         inst.PeriodEndsAt,
		ApplicableMeterKeys:  commit.ApplicableMeterKeys,
		ApplicableProductIds: commit.ApplicableProductIds,
	})
	if err != nil {
		return fmt.Errorf("commits: evaluate qualified spend for installment %s: %w", inst.ID, err)
	}
	if qualified < 0 {
		qualified = 0
	}
	shortfall := ComputeShortfall(inst.InvoiceAmount, qualified)

	if shortfall == 0 {
		if _, err := q.UpdateCommitInstallmentProcessed(ctx, gen.UpdateCommitInstallmentProcessedParams{
			MerchantID:      commit.MerchantID,
			ID:              inst.ID,
			Status:          string(billing.CommitInstallmentCompleted),
			QualifiedSpend:  &qualified,
			ShortfallAmount: &shortfall,
			Now:             now,
		}); err != nil {
			return err
		}
		_, err = reconcileCommitStatus(ctx, q, commit, now)
		return err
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
		Subtotal:           shortfall,
		TaxAmount:          0,
		TaxInclusiveAmount: 0,
		TaxProvider:        string(billing.TaxProviderNone),
		TaxExempt:          string(billing.TaxExemptNone),
		Total:              shortfall,
		Number:             number,
		Memo:               commit.Memo,
		DueAt:              &dueAt,
		Metadata:           metaRaw,
		Now:                now,
		CollectionMethod:   commit.CollectionMethod,
	}); err != nil {
		return err
	}

	desc := fmt.Sprintf("Minimum commitment shortfall true-up (period %d)", inst.Sequence)
	if commit.Memo != nil && *commit.Memo != "" {
		desc = fmt.Sprintf("%s shortfall true-up (period %d)", *commit.Memo, inst.Sequence)
	}
	pStart, pEnd := inst.PeriodStartsAt, inst.PeriodEndsAt
	if err := q.CreateCommitInvoiceLine(ctx, gen.CreateCommitInvoiceLineParams{
		MerchantID:      commit.MerchantID,
		ID:              lineID,
		InvoiceID:       invoiceID,
		CustomerID:      commit.CustomerID,
		Position:        0,
		Description:     desc,
		Amount:          shortfall,
		Source:          LineSourceTrueup,
		ServiceStartsAt: &pStart,
		ServiceEndsAt:   &pEnd,
		Now:             now,
	}); err != nil {
		return err
	}

	createdInv := gen.BillingInvoice{
		MerchantID:    commit.MerchantID,
		ID:            invoiceID,
		CustomerID:    commit.CustomerID,
		Status:        string(billing.InvoiceOpen),
		PaymentStatus: string(billing.PaymentIntentRequiresPaymentMethod),
		Total:         shortfall,
		Currency:      commit.Currency,
		Number:        &number,
	}
	if err := invoiceevent.Enqueue(ctx, q, &createdInv, string(billing.HostEventInvoiceCreated), now, hostevents.Invoice{}); err != nil {
		return err
	}
	if err := invoiceevent.Enqueue(ctx, q, &createdInv, string(billing.HostEventInvoiceFinalized), now, hostevents.Invoice{}); err != nil {
		return err
	}

	updatedInst, err := q.UpdateCommitInstallmentProcessed(ctx, gen.UpdateCommitInstallmentProcessedParams{
		MerchantID:      commit.MerchantID,
		ID:              inst.ID,
		Status:          string(billing.CommitInstallmentInvoiced),
		InvoiceID:       &invoiceID,
		QualifiedSpend:  &qualified,
		ShortfallAmount: &shortfall,
		Now:             now,
	})
	if err != nil {
		return err
	}
	commit, err = reconcileCommitStatus(ctx, q, commit, now)
	if err != nil {
		return err
	}
	return recordCommitEvent(ctx, q, billing.HostEventCommitShortfallInvoiced, commit, &updatedInst, now, "commit.shortfall_invoiced:"+updatedInst.ID.String())
}
