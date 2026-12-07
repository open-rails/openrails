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
	if owner != payments.OwnerNMISchedule && owner != payments.OwnerProvider {
		return nil
	}
	hasPeriodEnd := sub.CurrentPeriodEndsAt != nil
	if !hasPeriodEnd && sub.Status != models.StatusUnverified {
		return nil
	}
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
	var charges []RemoteTransaction
	for _, t := range txns {
		if t.TransactionID == "" || t.OccurredAt.IsZero() || !chargeAttempt(t.Type) {
			continue
		}
		if hasPeriodEnd {
			if !t.OccurredAt.Before(cutoff) {
				charges = append(charges, t)
			}
		} else if !t.Success {
			// For unverified subscriptions with no known period end yet (Phase 1
			// deferred bootstrap), only record declined attempts so Phase 2a
			// hot-window settlement can detect unpaid renewals without turning
			// initial or historical approved charges into synthetic rebill attempts.
			charges = append(charges, t)
		}
	}
	if len(charges) == 0 {
		return nil
	}
	var termAnchor time.Time
	termHours, termMonths := hours, months
	if !hasPeriodEnd {
		if sub.ProviderTerms != nil && (sub.ProviderTerms.Hours > 0 || sub.ProviderTerms.Months > 0) {
			termHours, termMonths = sub.ProviderTerms.Hours, sub.ProviderTerms.Months
		}
		if termHours > 0 || termMonths > 0 {
			termsRows, err := q.ListSubscriptionTerms(ctx, gen.ListSubscriptionTermsParams{
				MerchantID:      sub.MerchantID,
				SubscriptionIds: []uuid.UUID{sub.ID},
			})
			if err != nil {
				return err
			}
			if len(termsRows) > 0 && !termsRows[0].FromDueAt.IsZero() {
				termAnchor = termsRows[0].FromDueAt.UTC()
			}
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
		} else if !hasPeriodEnd {
			if !termAnchor.IsZero() {
				renewal = cycleDueForAttempt(termAnchor, t.OccurredAt.UTC(), termHours, termMonths)
			} else {
				renewal = t.OccurredAt.UTC()
			}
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
		case !t.Success || !hasPeriodEnd:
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

// cycleDueForAttempt maps an attempt timestamp onto the billing cycle due date
// anchored at anchor with step (hours, months) so multiple retries within the
// same renewal cycle share one renewal_due_at instead of fragmenting.
func cycleDueForAttempt(anchor, at time.Time, hours, months int) time.Time {
	prev := addCycle(anchor, -1, hours, months)
	slack := AlignmentSlack(&prev, &anchor)
	step := 0
	cand := anchor
	for step > -240 && cand.After(at.Add(slack)) {
		step--
		cand = addCycle(anchor, step, hours, months)
	}
	for step < 240 {
		next := addCycle(anchor, step+1, hours, months)
		if next.Add(-slack).After(at) {
			break
		}
		step++
		cand = next
	}
	return cand
}
