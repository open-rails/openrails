package reconcile

import (
	"context"
	"sort"
	"time"

	"github.com/google/uuid"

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
// attempted that cycle and names its invoice; an approved pre-schedule renewal
// (or renewal decline) anchors onto its billing cycle so historical rebills
// match declines on the same renewal_due_at without turning initial charges
// into synthetic rebill attempts. Otherwise the first charge at or after the
// paid period's end is that renewal's rebill, later ones its retries; a
// renewal's cycle is its price's, never the period's width, and without one
// only the first renewal is placed. An attempt's amount and currency are the
// provider's (an accounting amount in its own currency), unknown when it
// states none, its renewal then billing the price. OpenRails' own retries
// share these transaction ids and are recorded when they complete.
// RecordScheduleAttempts records provider-observed charge attempts on sub.
func RecordScheduleAttempts(ctx context.Context, q *gen.Queries, sub *models.Subscription, txns []RemoteTransaction) error {
	return recordScheduleAttempts(ctx, q, sub, txns)
}

func isPlacedRenewal(t RemoteTransaction) bool {
	if t.PlacedInvoice == nil || t.ObservedBill == nil {
		return false
	}
	return t.ObservedBill.Kind == "" || t.ObservedBill.Kind == "renewal"
}

func isHistoricalRenewal(t RemoteTransaction) bool {
	if !t.Success {
		return false
	}
	if t.HistoricalRenewalInvoice != nil || t.HistoricalRenewalPayment != nil {
		return true
	}
	return t.ObservedBill != nil && t.ObservedBill.Kind == "renewal"
}

func selectScheduleAttempts(txns []RemoteTransaction, hasPeriodEnd bool, cutoff time.Time) (charges []RemoteTransaction, needCycleAnchor bool) {
	needCycleAnchor = !hasPeriodEnd
	for _, t := range txns {
		if t.TransactionID == "" || t.OccurredAt.IsZero() || !chargeAttempt(t.Type) {
			continue
		}
		if t.ObservedBill != nil && t.ObservedBill.Kind != "" && t.ObservedBill.Kind != "renewal" {
			continue
		}
		placed := isPlacedRenewal(t)
		historical := !placed && (isHistoricalRenewal(t) || t.HistoricalRenewalDecline)
		switch {
		case placed:
			charges = append(charges, t)
		case historical:
			charges = append(charges, t)
			needCycleAnchor = true
		case hasPeriodEnd:
			if !t.OccurredAt.Before(cutoff) {
				charges = append(charges, t)
			}
		case !t.Success:
			// For unverified or ended subscriptions with no known period end,
			// record declined attempts so renewal settlement and payment health
			// see unpaid renewals without turning unplaced initial charges into
			// synthetic rebill attempts.
			charges = append(charges, t)
		}
	}
	return charges, needCycleAnchor
}

func resolveAttemptRenewal(t RemoteTransaction, hasPeriodEnd bool, due, cycleAnchor time.Time, termHours, termMonths int) (renewal time.Time, invoiceID, paymentID *uuid.UUID, placed, historical bool) {
	placed = isPlacedRenewal(t)
	historical = !placed && (isHistoricalRenewal(t) || t.HistoricalRenewalDecline)
	switch {
	case placed:
		return t.ObservedBill.PeriodStart.UTC(), t.PlacedInvoice, t.HistoricalRenewalPayment, true, false
	case historical:
		if !cycleAnchor.IsZero() && (termHours > 0 || termMonths > 0) {
			renewal = cycleDueForAttempt(cycleAnchor, t.OccurredAt.UTC(), termHours, termMonths)
		} else {
			renewal = t.OccurredAt.UTC()
		}
		return renewal, t.HistoricalRenewalInvoice, t.HistoricalRenewalPayment, false, true
	case !hasPeriodEnd:
		if !cycleAnchor.IsZero() && (termHours > 0 || termMonths > 0) {
			renewal = cycleDueForAttempt(cycleAnchor, t.OccurredAt.UTC(), termHours, termMonths)
		} else {
			renewal = t.OccurredAt.UTC()
		}
		return renewal, nil, nil, false, false
	default:
		return due, nil, nil, false, false
	}
}

func recordScheduleAttempts(ctx context.Context, q *gen.Queries, sub *models.Subscription, txns []RemoteTransaction) error {
	owner := payments.OwnerOf(sub.CollectionPolicy)
	if owner != payments.OwnerNMISchedule && owner != payments.OwnerProvider {
		return nil
	}
	hasPeriodEnd := sub.CurrentPeriodEndsAt != nil
	var due, anchor, cutoff time.Time
	steps := 0
	if hasPeriodEnd {
		due = sub.CurrentPeriodEndsAt.UTC()
		anchor = due
		cutoff = due.Add(-AlignmentSlack(sub.CurrentPeriodStartsAt, sub.CurrentPeriodEndsAt))
	}
	hours, months := 0, 0
	if p := sub.Price; p != nil {
		switch {
		case p.BillingIntervalMonths != nil && *p.BillingIntervalMonths > 0:
			months = *p.BillingIntervalMonths
		case p.BillingIntervalHours != nil && *p.BillingIntervalHours > 0:
			hours = *p.BillingIntervalHours
		}
	}
	charges, needCycleAnchor := selectScheduleAttempts(txns, hasPeriodEnd, cutoff)
	if len(charges) == 0 {
		return nil
	}
	var cycleAnchor time.Time
	termHours, termMonths := hours, months
	if needCycleAnchor {
		if sub.ProviderTerms != nil && (sub.ProviderTerms.Hours > 0 || sub.ProviderTerms.Months > 0) {
			termHours, termMonths = sub.ProviderTerms.Hours, sub.ProviderTerms.Months
		}
		if hasPeriodEnd {
			cycleAnchor = due
		} else {
			termsRows, err := q.ListSubscriptionTerms(ctx, gen.ListSubscriptionTermsParams{
				MerchantID:      sub.MerchantID,
				SubscriptionIds: []uuid.UUID{sub.ID},
			})
			if err != nil {
				return err
			}
			if len(termsRows) > 0 {
				if termHours == 0 && termMonths == 0 {
					termHours, termMonths = int(termsRows[0].CadenceHours), int(termsRows[0].CadenceMonths)
				}
				if !termsRows[0].FromDueAt.IsZero() {
					cycleAnchor = termsRows[0].FromDueAt.UTC()
				}
			}
			if cycleAnchor.IsZero() && sub.StartedAt != nil && !sub.StartedAt.IsZero() && (termHours > 0 || termMonths > 0) {
				cycleAnchor = sub.StartedAt.UTC()
			}
		}
	}
	charged, err := subscriptions.PaymentMethodOf(ctx, q, sub)
	if err != nil {
		return err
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
		renewal, invoiceID, paymentID, placed, historical := resolveAttemptRenewal(t, hasPeriodEnd, due, cycleAnchor, termHours, termMonths)
		a := payments.Attempt{
			MerchantID: sub.MerchantID, CustomerID: sub.CustomerID, PSPID: sub.PspID, Rail: string(sub.Rail),
			Kind: payments.AttemptKindRebill, Owner: owner, ProviderSchedule: true, ObservedVia: via,
			Approved: t.Success, Answer: answer,
			TransactionID: t.TransactionID, Amount: amount, Currency: currency, At: t.OccurredAt,
			Renewal: &payments.RenewalAttempt{SubscriptionID: sub.ID, DueAt: renewal}, InvoiceID: invoiceID, PaymentID: paymentID, PaymentMethodID: charged,
		}
		if owner == payments.OwnerNMISchedule {
			a.TokenType = charge.TokenTypePSPToken
		}
		if err := payments.RecordAttempt(ctx, q, a); err != nil {
			return err
		}
		switch {
		case !t.Success || !hasPeriodEnd || historical:
		case placed:
			if !t.OccurredAt.Before(cutoff) {
				anchor, steps = t.ObservedBill.PeriodEnd.UTC(), 0
				due = anchor
			}
		case hours <= 0 && months <= 0:
			return nil // the next renewal's due date is unknown
		default:
			steps++
			due = addCycle(anchor, steps, hours, months)
		}
	}
	return nil
}

const maxCycleSteps = 800

// cycleDueForAttempt maps an attempt timestamp onto the billing cycle due date
// anchored at anchor with step (hours, months) so multiple retries within the
// same renewal cycle share one renewal_due_at instead of fragmenting.
func cycleDueForAttempt(anchor, at time.Time, hours, months int) time.Time {
	prev := addCycle(anchor, -1, hours, months)
	slack := AlignmentSlack(&prev, &anchor)
	step := 0
	cand := anchor
	for step > -maxCycleSteps && cand.After(at.Add(slack)) {
		step--
		cand = addCycle(anchor, step, hours, months)
	}
	for step < maxCycleSteps {
		next := addCycle(anchor, step+1, hours, months)
		if next.Add(-slack).After(at) {
			break
		}
		step++
		cand = next
	}
	return cand
}
