package intents

import (
	"context"
	"errors"

	"github.com/open-rails/openrails/internal/modules/subscriptions"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
)

// rebillPaymentAlreadyObserved runs under the subscription admission lock.
// Accepted operation intervals govern their payments regardless of when local
// recovery wrote PurchasedAt. Unattributed provider observations retain only the
// existing conservative timestamp refusal, not a claim of exact coverage.
// RebillPaymentAlreadyObserved reports whether an accepted rebill's cycle is
// already covered by a completed payment.
func RebillPaymentAlreadyObserved(ctx context.Context, d *db.DB, merchantID uuid.UUID, target subscriptions.ManualRebillPayload) (bool, error) {
	return rebillPaymentAlreadyObserved(ctx, d, merchantID, target)
}

func rebillPaymentAlreadyObserved(ctx context.Context, d *db.DB, merchantID uuid.UUID, target subscriptions.ManualRebillPayload) (bool, error) {
	if target.InvoiceID != nil && *target.InvoiceID != uuid.Nil {
		inv, err := d.Gen(ctx).GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: merchantID, ID: *target.InvoiceID})
		if err == nil {
			if inv.Status != "open" {
				return true, nil
			}
			captured, cerr := d.Gen(ctx).ObservedInvoiceCaptured(ctx, gen.ObservedInvoiceCapturedParams{MerchantID: merchantID, InvoiceID: inv.ID})
			if cerr != nil {
				return false, cerr
			}
			if captured >= inv.Total {
				return true, nil
			}
		} else if !db.IsNotFound(err) {
			return false, err
		}
	}
	rows, err := d.Gen(ctx).ListCompletedManualRebillPaymentCoverage(ctx, gen.ListCompletedManualRebillPaymentCoverageParams{MerchantID: merchantID, SubscriptionID: target.Renewal.SubscriptionID, PspID: target.Instrument.PSPID})
	if err != nil {
		return false, err
	}
	covered := false
	for _, row := range rows {
		overlaps, err := acceptedRebillPaymentOverlaps(row, target)
		if err != nil {
			return false, err
		}
		covered = covered || overlaps
	}
	if covered {
		return true, nil
	}
	return d.Gen(ctx).HasUnattributedPaymentAfterRebillBoundary(ctx, gen.HasUnattributedPaymentAfterRebillBoundaryParams{MerchantID: merchantID, SubscriptionID: target.Renewal.SubscriptionID, PspID: target.Instrument.PSPID, PeriodStart: target.Renewal.PeriodStart})
}

func acceptedRebillPaymentOverlaps(row gen.ListCompletedManualRebillPaymentCoverageRow, target subscriptions.ManualRebillPayload) (bool, error) {
	in := row.BillingAction
	accepted, err := subscriptions.DecodeManualRebillPayload(in)
	if err != nil {
		return false, err
	}
	receipt, found, err := LoadCollectedReceipt(in)
	if err != nil {
		return false, err
	}
	if !found {
		return false, errors.New("rebill payment has no qualified receipt custody")
	}
	if accepted.Renewal.CustomerID != target.Renewal.CustomerID || accepted.Renewal.SubscriptionID != target.Renewal.SubscriptionID || accepted.Instrument.PSPID != target.Instrument.PSPID || row.PaidCustomerID != accepted.Renewal.CustomerID || row.PaidSubscriptionID == nil || *row.PaidSubscriptionID != accepted.Renewal.SubscriptionID || row.PaidPspID == nil || *row.PaidPspID != accepted.Instrument.PSPID || row.PaidRail == nil || *row.PaidRail != accepted.Rail || row.PaidTransactionID != receipt.TransactionID() || row.PaidPriceID == nil || *row.PaidPriceID != accepted.Renewal.PriceID || row.PaidAmount != accepted.Renewal.Amount || row.PaidCurrency != accepted.Renewal.Currency {
		return false, errors.New("completed rebill payment contradicts its accepted receipt terms")
	}
	return accepted.Renewal.PeriodStart.Before(target.Renewal.PeriodEnd) && target.Renewal.PeriodStart.Before(accepted.Renewal.PeriodEnd), nil
}
