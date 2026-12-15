package commits

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/modules/invoices/invoiceevent"
	"github.com/open-rails/openrails/internal/modules/invoices/usage"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

func init() { usage.OnPaid = SettleUsageInvoiceTrueups }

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

// ConsolidatePostpaidInstallmentsTx evaluates any due scheduled postpaid MARC
// installments for (merchantID, customerID, currency) whose period ends by
// periodEnd, counting qualifying usage spend already posted onto draftInvoiceID
// alongside finalized usage invoices. When shortfall > 0, the true-up line is
// attached directly onto draftInvoiceID; otherwise the installment completes
// with zero shortfall.
func ConsolidatePostpaidInstallmentsTx(
	ctx context.Context,
	q *gen.Queries,
	merchantID, customerID uuid.UUID,
	currency string,
	draftInvoiceID uuid.UUID,
	periodEnd, now time.Time,
) (int64, []ledger.ScopedAllocation, error) {
	rows, err := q.ListDuePostpaidInstallmentsForCustomer(ctx, gen.ListDuePostpaidInstallmentsForCustomerParams{
		MerchantID: merchantID,
		CustomerID: customerID,
		Currency:   currency,
		PeriodEnd:  periodEnd.UTC(),
	})
	if err != nil || len(rows) == 0 {
		return 0, nil, err
	}

	var addedTotal int64
	var allocs []ledger.ScopedAllocation

	for _, row := range rows {
		inst := row.BillingCommitInstallment
		commit := row.BillingCommit
		qualified, err := q.SumPostpaidQualifiedSpendIncludingDraft(ctx, gen.SumPostpaidQualifiedSpendIncludingDraftParams{
			MerchantID:           commit.MerchantID,
			CustomerID:           commit.CustomerID,
			Currency:             commit.Currency,
			DraftInvoiceID:       draftInvoiceID,
			PeriodStartsAt:       inst.PeriodStartsAt,
			PeriodEndsAt:         inst.PeriodEndsAt,
			ApplicableMeterKeys:  commit.ApplicableMeterKeys,
			ApplicableProductIds: commit.ApplicableProductIds,
		})
		if err != nil {
			return 0, nil, fmt.Errorf("commits: evaluate consolidated qualified spend for installment %s: %w", inst.ID, err)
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
				return 0, nil, err
			}
			if _, err := reconcileCommitStatus(ctx, q, commit, now); err != nil {
				return 0, nil, err
			}
			continue
		}

		desc := fmt.Sprintf("Minimum commitment shortfall true-up (period %d)", inst.Sequence)
		if commit.Memo != nil && *commit.Memo != "" {
			desc = fmt.Sprintf("%s shortfall true-up (period %d)", *commit.Memo, inst.Sequence)
		}
		pStart, pEnd := inst.PeriodStartsAt.UTC(), inst.PeriodEndsAt.UTC()
		if err := q.AddUsageCommitTrueupLine(ctx, gen.AddUsageCommitTrueupLineParams{
			MerchantID:      commit.MerchantID,
			ID:              uuidutil.NewV7(),
			InvoiceID:       draftInvoiceID,
			CustomerID:      commit.CustomerID,
			Description:     desc,
			Amount:          shortfall,
			Source:          LineSourceTrueup,
			ServiceStartsAt: pStart,
			ServiceEndsAt:   pEnd,
			Now:             now,
		}); err != nil {
			return 0, nil, err
		}

		invID := draftInvoiceID
		updatedInst, err := q.UpdateCommitInstallmentProcessed(ctx, gen.UpdateCommitInstallmentProcessedParams{
			MerchantID:      commit.MerchantID,
			ID:              inst.ID,
			Status:          string(billing.CommitInstallmentInvoiced),
			InvoiceID:       &invID,
			QualifiedSpend:  &qualified,
			ShortfallAmount: &shortfall,
			Now:             now,
		})
		if err != nil {
			return 0, nil, err
		}
		commit, err = reconcileCommitStatus(ctx, q, commit, now)
		if err != nil {
			return 0, nil, err
		}
		if err := recordCommitEvent(ctx, q, billing.HostEventCommitShortfallInvoiced, commit, &updatedInst, now, "commit.shortfall_invoiced:"+updatedInst.ID.String()); err != nil {
			return 0, nil, err
		}

		addedTotal += shortfall
		allocs = append(allocs, ledger.ScopedAllocation{
			Scope:  ledger.DrawScope{Origin: billing.InvoiceOriginUsage},
			Amount: shortfall,
		})
	}

	return addedTotal, allocs, nil
}

// SettleUsageInvoiceTrueups marks any postpaid commit installments attached to
// a paid usage invoice as completed and reconciles their parent commits.
func SettleUsageInvoiceTrueups(ctx context.Context, d *db.DB, invoice gen.BillingInvoice, now time.Time) error {
	q := d.Gen(ctx)
	installments, err := q.ListCommitInstallmentsByInvoiceIDForUpdate(ctx, gen.ListCommitInstallmentsByInvoiceIDForUpdateParams{
		MerchantID: invoice.MerchantID,
		InvoiceID:  invoice.ID,
	})
	if err != nil || len(installments) == 0 {
		return err
	}
	seenCommits := map[uuid.UUID]struct{}{}
	for _, inst := range installments {
		if inst.Status != string(billing.CommitInstallmentCompleted) {
			if _, err := q.SetCommitInstallmentSettled(ctx, gen.SetCommitInstallmentSettledParams{
				MerchantID: invoice.MerchantID,
				ID:         inst.ID,
				Status:     string(billing.CommitInstallmentCompleted),
				Now:        now,
			}); err != nil {
				return err
			}
		}
		if _, done := seenCommits[inst.CommitID]; done {
			continue
		}
		seenCommits[inst.CommitID] = struct{}{}
		commit, err := q.GetCommitForUpdate(ctx, gen.GetCommitForUpdateParams{
			MerchantID: invoice.MerchantID,
			ID:         inst.CommitID,
		})
		if err != nil {
			return err
		}
		if _, err := reconcileCommitStatus(ctx, q, commit, now); err != nil {
			return err
		}
	}
	return nil
}
