package reconcile

import (
	"context"
	"slices"
	"sort"
	"time"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/attempts"
	"github.com/open-rails/openrails/internal/modules/money"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

// recordScheduleAttempts records a provider schedule's own charges as rebill
// attempts: NMI's for an NMI-owned subscription, Stripe's or CCBill's for a
// provider-owned one. The first charge at or after the paid period's end is
// that cycle's rebill, later ones its retries. OpenRails' own retries share
// these transaction ids and are recorded when they complete. The cycles it
// records on drop what a host reported of them without NMI's id.
func recordScheduleAttempts(ctx context.Context, q *gen.Queries, sub *models.Subscription, txns []RemoteTransaction) error {
	owner := attempts.OwnerOf(sub.CollectionPolicy)
	if (owner != attempts.OwnerNMISchedule && owner != attempts.OwnerProvider) || sub.CurrentPeriodEndsAt == nil {
		return nil
	}
	due := sub.CurrentPeriodEndsAt.UTC()
	// The cycle is the period's own, else (its start unknown) its price's.
	var period time.Duration
	months := 0
	switch p := sub.Price; {
	case sub.CurrentPeriodStartsAt != nil:
		if !due.After(*sub.CurrentPeriodStartsAt) {
			return nil
		}
		period = due.Sub(sub.CurrentPeriodStartsAt.UTC())
	case p != nil && p.BillingIntervalMonths != nil && *p.BillingIntervalMonths > 0:
		months = *p.BillingIntervalMonths
	case p != nil && p.BillingIntervalHours != nil && *p.BillingIntervalHours > 0:
		period = time.Duration(*p.BillingIntervalHours) * time.Hour
	default:
		return nil
	}
	cutoff := due.Add(-AlignmentSlack(sub.CurrentPeriodStartsAt, sub.CurrentPeriodEndsAt))
	var charges []RemoteTransaction
	for _, t := range txns {
		if t.TransactionID != "" && chargeAttempt(t.Type) && !t.OccurredAt.Before(cutoff) {
			charges = append(charges, t)
		}
	}
	sort.SliceStable(charges, func(i, j int) bool { return charges[i].OccurredAt.Before(charges[j].OccurredAt) })
	via := attempts.ObservedFrom(ctx, "pull")
	var read []time.Time
	for _, t := range charges {
		currency := money.NormalizeCurrency(t.Currency)
		if currency == "" && sub.Price != nil {
			currency = money.NormalizeCurrency(sub.Price.Currency)
		}
		if currency == "" {
			continue
		}
		amount, _ := t.nativeIn(currency)
		if amount == 0 && sub.Price != nil && money.NormalizeCurrency(sub.Price.Currency) == currency {
			amount = sub.Price.Amount
		}
		answer := t.Evidence("")
		charged, err := subscriptions.PaymentMethodOf(ctx, q, sub)
		if err != nil {
			return err
		}
		a := attempts.Attempt{
			MerchantID: sub.MerchantID, CustomerID: sub.CustomerID, PSPID: sub.PspID, Rail: string(sub.Rail),
			Kind: attempts.Rebill, Owner: owner, ProviderSchedule: true, ObservedVia: via,
			Approved: t.Success, Answer: answer,
			TransactionID: t.TransactionID, Amount: amount, Currency: currency, At: t.OccurredAt,
			Cycle: &attempts.Cycle{SubscriptionID: sub.ID, DueAt: due, Quantity: sub.Quantity}, PaymentMethodID: charged,
		}
		if owner == attempts.OwnerNMISchedule {
			a.TokenType = charge.TokenTypePSPToken
		}
		if err := attempts.Record(ctx, q, a); err != nil {
			return err
		}
		if !slices.Contains(read, due) {
			read = append(read, due)
		}
		if t.Success {
			if months > 0 {
				due = due.AddDate(0, months, 0)
			} else {
				due = due.Add(period)
			}
		}
	}
	if len(read) == 0 {
		return nil
	}
	// The provider's record of these cycles replaces what a host reported of
	// them without NMI's id.
	_, err := q.SupersedeReportedOnCycles(ctx, gen.SupersedeReportedOnCyclesParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID, DueAts: read})
	return err
}
