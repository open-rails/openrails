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
// that cycle's rebill, later ones its retries; a cycle is its price's, never
// the period's width, and without one only the first cycle is placed. An
// attempt's amount and currency are the provider's (an accounting amount in
// its own currency), unknown when it states none, its cycle then billing the
// price. OpenRails' own retries
// share these transaction ids and are recorded when they complete. The
// cycles it records on drop what a host reported of them without NMI's id.
func recordScheduleAttempts(ctx context.Context, q *gen.Queries, sub *models.Subscription, txns []RemoteTransaction) error {
	owner := attempts.OwnerOf(sub.CollectionPolicy)
	if (owner != attempts.OwnerNMISchedule && owner != attempts.OwnerProvider) || sub.CurrentPeriodEndsAt == nil {
		return nil
	}
	due := sub.CurrentPeriodEndsAt.UTC()
	hours, months := 0, 0
	var terms *attempts.CycleTerms
	if p := sub.Price; p != nil {
		switch {
		case p.BillingIntervalMonths != nil && *p.BillingIntervalMonths > 0:
			months = *p.BillingIntervalMonths
		case p.BillingIntervalHours != nil && *p.BillingIntervalHours > 0:
			hours = *p.BillingIntervalHours
		}
		if amount, err := subscriptions.SeatAmount(p.Amount, sub.Quantity); err == nil {
			terms = &attempts.CycleTerms{Amount: &amount, Currency: p.Currency}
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
	via := attempts.ObservedFrom(ctx, "pull")
	var read []time.Time
	for _, t := range charges {
		// The provider's billed currency, else the one its amount is
		// accounted in (CCBill DataLink's USD).
		currency, amount := money.NormalizeCurrency(t.Currency), int64(0)
		if currency == "" {
			currency = money.NormalizeCurrency(t.AccountingCurrency)
		}
		if currency != "" {
			if n, err := t.nativeIn(currency); err == nil {
				amount = n
			} else {
				currency = ""
			}
		}
		// A charge of stated terms makes its cycle's; one stating none takes
		// the price's.
		var cycle *attempts.CycleTerms
		if currency == "" {
			if terms == nil {
				continue // nothing denominates its cycle
			}
			cycle = terms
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
			Cycle: &attempts.Cycle{SubscriptionID: sub.ID, DueAt: due, Quantity: sub.Quantity, Terms: cycle}, PaymentMethodID: charged,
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
			if hours <= 0 && months <= 0 {
				break // the next cycle's due date is unknown
			}
			due = addCycle(due, hours, months)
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
