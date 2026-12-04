package reconcile

import (
	"context"
	"sort"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

// recordScheduleAttempts records a provider schedule's own charges as rebill
// attempts: NMI's for an NMI-owned subscription, Stripe's or CCBill's for a
// provider-owned one. A charge a backfill placed on a cycle's invoice
// attempted that cycle and names its invoice. Otherwise the first charge at
// or after the paid period's end is that renewal's rebill, later ones its
// retries; a renewal's cycle is its price's, never the period's width, and
// without one only the first renewal is placed. An attempt's amount and
// currency are the provider's (an accounting amount in its own currency),
// unknown when it states none, its renewal then billing the price.
// OpenRails' own retries share these transaction ids and are recorded when
// they complete.
// RecordScheduleAttempts records provider-observed charge attempts on sub.
func RecordScheduleAttempts(ctx context.Context, q *gen.Queries, sub *models.Subscription, txns []RemoteTransaction) error {
	return recordScheduleAttempts(ctx, q, sub, txns)
}

func recordScheduleAttempts(ctx context.Context, q *gen.Queries, sub *models.Subscription, txns []RemoteTransaction) error {
	owner := payments.OwnerOf(sub.CollectionPolicy)
	if (owner != payments.OwnerNMISchedule && owner != payments.OwnerProvider) || sub.CurrentPeriodEndsAt == nil {
		return nil
	}
	due := sub.CurrentPeriodEndsAt.UTC()
	anchor, steps := due, 0
	hours, months := 0, 0
	if p := sub.Price; p != nil {
		switch {
		case p.BillingIntervalMonths != nil && *p.BillingIntervalMonths > 0:
			months = *p.BillingIntervalMonths
		case p.BillingIntervalHours != nil && *p.BillingIntervalHours > 0:
			hours = *p.BillingIntervalHours
		}
	}
	cutoff := due.Add(-AlignmentSlack(sub.CurrentPeriodStartsAt, sub.CurrentPeriodEndsAt))
	var charges []RemoteTransaction
	for _, t := range txns {
		if t.TransactionID != "" && chargeAttempt(t.Type) && !t.OccurredAt.Before(cutoff) {
			charges = append(charges, t)
		}
	}
	sort.SliceStable(charges, func(i, j int) bool { return charges[i].OccurredAt.Before(charges[j].OccurredAt) })
	via := payments.ObservedFrom(ctx, "pull")
	for _, t := range charges {
		// The provider's billed currency, else the one its amount is
		// accounted in (CCBill DataLink's USD).
		currency, amount := ledger.NormalizeCurrency(t.Currency), int64(0)
		if currency == "" {
			currency = ledger.NormalizeCurrency(t.AccountingCurrency)
		}
		if currency != "" {
			if n, err := t.nativeIn(currency); err == nil {
				amount = n
			} else {
				currency = ""
			}
		}
		// A charge stating no terms bills its renewal at the price's.
		if currency == "" && sub.Price == nil {
			continue // nothing denominates its renewal
		}
		answer := t.Evidence("")
		charged, err := subscriptions.PaymentMethodOf(ctx, q, sub)
		if err != nil {
			return err
		}
		renewal, placed := due, t.PlacedInvoice != nil && t.ObservedBill != nil
		if placed {
			renewal = t.ObservedBill.PeriodStart.UTC()
		}
		a := payments.Attempt{
			MerchantID: sub.MerchantID, CustomerID: sub.CustomerID, PSPID: sub.PspID, Rail: string(sub.Rail),
			Kind: payments.AttemptKindRebill, Owner: owner, ProviderSchedule: true, ObservedVia: via,
			Approved: t.Success, Answer: answer,
			TransactionID: t.TransactionID, Amount: amount, Currency: currency, At: t.OccurredAt,
			Renewal: &payments.RenewalAttempt{SubscriptionID: sub.ID, DueAt: renewal}, InvoiceID: t.PlacedInvoice, PaymentMethodID: charged,
		}
		if owner == payments.OwnerNMISchedule {
			a.TokenType = charge.TokenTypePSPToken
		}
		if err := payments.RecordAttempt(ctx, q, a); err != nil {
			return err
		}
		switch {
		case !t.Success:
		case placed:
			anchor, steps = t.ObservedBill.PeriodEnd.UTC(), 0
			due = anchor
		case hours <= 0 && months <= 0:
			return nil // the next renewal's due date is unknown
		default:
			steps++
			due = addCycle(anchor, steps, hours, months)
		}
	}
	return nil
}
