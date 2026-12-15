package ledger

import (
	"context"
	"slices"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/tax"
)

// ReclaimPurchasedCredit withdraws a settled reversal's share of the purchase
// from its still-live credit. The caller holds the customer's lock.
func (b *Book) ReclaimPurchasedCredit(ctx context.Context, origin gen.BillingCreditGrant) error {
	now := b.now()
	if _, err := b.SettleRunningCharges(ctx, origin.CustomerID, origin.Currency, now); err != nil {
		return err
	}
	grants, err := b.q.ListLivePurchasedCredit(ctx, gen.ListLivePurchasedCreditParams{
		MerchantID: b.merchant, CustomerID: origin.CustomerID, Currency: origin.Currency, OriginID: origin.ID, AsOf: now,
	})
	if err != nil {
		return err
	}
	return b.reclaimReversedCredit(ctx, origin, grants)
}

// A draw can be released after its funding has already been refunded. Apply
// any outstanding withdrawal to the new grant in the same transaction.
func (b *Book) reclaimReturnedCredit(ctx context.Context, grant gen.BillingCreditGrant) error {
	origin, err := b.Grant(ctx, *grant.OriginGrantID)
	if err != nil {
		return err
	}
	if origin.PaymentID == nil || !FundingSource(origin.FundingSource).Paid() {
		return nil
	}
	return b.reclaimReversedCredit(ctx, origin, []gen.BillingCreditGrant{grant})
}

func (b *Book) reclaimReversedCredit(ctx context.Context, origin gen.BillingCreditGrant, grants []gen.BillingCreditGrant) error {
	if len(grants) == 0 {
		return nil
	}
	rows, err := b.q.ListPurchasedCreditReversals(ctx, gen.ListPurchasedCreditReversalsParams{
		MerchantID: b.merchant, PaymentID: *origin.PaymentID,
	})
	if err != nil || len(rows) == 0 {
		return err
	}
	var invoice gen.BillingInvoice
	if slices.ContainsFunc(rows, func(r gen.ListPurchasedCreditReversalsRow) bool { return r.TaxReversedAmount == nil }) {
		charge, err := b.q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: b.merchant, ID: *origin.PaymentID})
		if err != nil {
			return err
		}
		if charge.InvoiceID != nil {
			invoice, err = b.q.GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: b.merchant, ID: *charge.InvoiceID})
			if err != nil {
				return err
			}
		}
	}
	claims, left := purchasedCreditClaims(origin, rows, invoice)
	for _, grant := range grants {
		for i, claim := range claims {
			if grant.Remaining == 0 || left == 0 {
				break
			}
			take := min(claim, grant.Remaining, left)
			if take == 0 {
				continue
			}
			reversal := rows[i].ID
			coord := Coord{Operation: OpCreditAdjustment, Source: "credit", SourceID: reversal.String()}
			applied, err := b.DebitRefundGrant(ctx, grant, take, coord, &reversal)
			if err != nil {
				return err
			}
			if applied {
				grant.Remaining -= take
				claims[i] -= take
				left -= take
			}
		}
	}
	return nil
}

// Use the booked tax when present and the invoice proportions for provider
// observations missing a tax split. The cumulative share keeps rounding
// consistent and a late return can satisfy several settled reversals.
func purchasedCreditClaims(origin gen.BillingCreditGrant, rows []gen.ListPurchasedCreditReversalsRow, invoice gen.BillingInvoice) ([]int64, int64) {
	claims := make([]int64, len(rows))
	totalTax := invoice.TaxAmount + invoice.TaxInclusiveAmount
	step := tax.MinorUnitStep(invoice.Currency)
	var knownGross, knownTax, unknownGross, withdrawn, previous int64
	for i, row := range rows {
		withdrawn += row.Withdrawn
		if row.TaxReversedAmount == nil {
			unknownGross -= row.Amount
		} else {
			knownGross -= row.Amount
			knownTax += min(*row.TaxReversedAmount, -row.Amount)
		}
		unknownTax := min(unknownGross, tax.ProRataGrossTaxReversal(unknownGross, invoice.Total, totalTax,
			knownGross, max(totalTax-knownTax, 0), step))
		target := Share(origin.Amount, knownGross-knownTax+unknownGross-unknownTax, origin.PaidAmount)
		claims[i] = max(target-previous-row.Withdrawn, 0)
		previous = target
	}
	return claims, max(previous-withdrawn, 0)
}
