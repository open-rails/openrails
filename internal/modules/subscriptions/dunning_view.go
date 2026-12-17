package subscriptions

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// DunningViews reads the dunning of each subscription past_due or
// awaiting_method, by subscription id, from its case on the due's renewal
// invoice. prices holds the subscriptions' current prices by price id.
func DunningViews(ctx context.Context, d *db.DB, postures controls.View, subs []*models.Subscription, prices map[uuid.UUID]*models.Price, clocks ...clockwork.Clock) (map[uuid.UUID]*billing.SubscriptionDunning, error) {
	out := map[uuid.UUID]*billing.SubscriptionDunning{}
	var dunned []*models.Subscription
	for _, sub := range subs {
		if sub != nil && sub.Status == models.StatusPastDue {
			dunned = append(dunned, sub)
		}
	}
	if len(dunned) == 0 {
		return out, nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	cases, err := CasesOf(ctx, d, mid.UUID(), dunned...)
	if err != nil {
		return nil, err
	}
	policy, err := DunningPolicy(ctx, d)
	if err != nil {
		return nil, err
	}
	now := timeutil.FirstClock(clocks...).Now()
	var ids []uuid.UUID
	var dues, starts []time.Time
	subByID := make(map[uuid.UUID]*models.Subscription, len(dunned))
	for _, sub := range dunned {
		subByID[sub.ID] = sub
		c, ok := cases[sub.ID]
		if out[sub.ID], err = dunningOf(policy, sub, c, ok, prices[sub.PriceID], now); err != nil {
			return nil, err
		}
		if sub.CurrentPeriodEndsAt != nil {
			// A resumed case counts from its first own attempt: the
			// provider's declines before it spend none of the case.
			due, start := sub.CurrentPeriodEndsAt.UTC(), time.Time{}
			if ok && c.ResumedAt != nil {
				start = c.Start()
			}
			ids, dues, starts = append(ids, sub.ID), append(dues, due), append(starts, start)
		}
	}
	posture := postures.Posture(ctx, mid.UUID())
	if posture.Limited() {
		for _, sub := range dunned {
			view := out[sub.ID]
			if view == nil || sub.CollectionPolicy == models.CollectionPolicyProvider {
				continue
			}
			view.Paused = true
			view.PauseReason = "automatic_collection_paused"
			if posture.ReadOnly() {
				view.PauseReason = string(billing.CodeProviderWritesDisabled)
			}
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := d.Gen(ctx).ListRenewalDeclines(ctx, gen.ListRenewalDeclinesParams{MerchantID: mid.UUID(), SubscriptionIds: ids, DueAts: dues, CaseStarts: starts, RowLimit: int32(len(ids))}) // #nosec G115 -- ids is at most one page (MaxPageLimit)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		c, ok := cases[row.SubscriptionID]
		applyRenewalDecline(out[row.SubscriptionID], subByID[row.SubscriptionID], c, ok, row)
	}
	return out, nil
}

// applyRenewalDecline overlays the latest renewal decline row onto a
// subscription's dunning view. A live case with a scheduled NextAttemptAt is no
// longer waiting on a card once a reissued card resumed it (dunning_state=retrying),
// whereas an unattempted resumed backlog case still holds the initial
// NextAttemptAt ResumeCollection wrote even when its latest pre-resume decline
// requires a new payment method.
func applyRenewalDecline(view *billing.SubscriptionDunning, sub *models.Subscription, c collection.Case, hasCase bool, row gen.ListRenewalDeclinesRow) {
	if view == nil {
		return
	}
	// The counters miss a card-fix decline and the recorded attempts miss
	// imported history: each undercounts, so the case has made the larger.
	view.Attempts = max(view.Attempts, int(row.Declines))
	if row.Reason != "" {
		reason := billing.DeclineReason(row.Reason)
		view.LastFailureReason = &reason
	}
	resumedUnattempted := hasCase && c.Wait == collection.WaitNone && c.ResumedAt != nil && !c.Attempted()
	if row.LastAction == string(decline.FixPaymentMethod) && (!hasCase || c.NextAttemptAt == nil || resumedUnattempted) {
		view.WaitingForNewCard = true
		view.NextRetryAt = nil
		view.RetryReason = nil
		view.ScheduledWindow = nil
		if hasCase && c.EndsAt != nil {
			deadline := c.EndsAt.UTC()
			view.FinalRetryAt = &deadline
		} else {
			view.FinalRetryAt = nil
		}
	}
}

// dunningOf is one case's dunning under the merchant's current policy.
// OpenRails knows the schedule of the cases it collects (engine and NMI
// schedules), on their renewal invoice; a provider runs its own retries and
// OpenRails holds none of them.
func dunningOf(policy collection.Policy, sub *models.Subscription, c collection.Case, ok bool, price *models.Price, now time.Time) (*billing.SubscriptionDunning, error) {
	out := &billing.SubscriptionDunning{
		WaitingForNewCard: collection.DeriveDunningState(sub.Status, sub.CollectionPolicy, c, ok) == models.DunningStateAwaitingMethod,
	}
	if price != nil && price.ID == sub.PriceID {
		if amount, err := SeatAmount(price.Amount, sub.Quantity); err == nil {
			currency := catalogwire.Currency(price.Currency)
			dec, err := moneyutil.FormatMoney(amount, price.Currency)
			if err != nil {
				return nil, err
			}
			out.Amount, out.Currency = &dec, &currency
		}
	}
	if !ok || sub.CollectionPolicy == models.CollectionPolicyProvider {
		return out, nil
	}
	invoice := billing.InvoiceID(c.InvoiceID)
	out.InvoiceID, out.Attempts, out.Resumed = &invoice, c.Declines+c.TransientDeclines, c.ResumedAt != nil
	nowUTC := now.UTC()
	var next time.Time
	if sub.Status == models.StatusPastDue && !out.WaitingForNewCard {
		if c.NextAttemptAt != nil {
			next = c.NextAttemptAt.UTC()
			if !nowUTC.IsZero() && nowUTC.After(next) {
				next = nowUTC
			}
			if sub.CollectionPolicy == models.CollectionPolicyNMISchedule && !c.PeriodEnd.IsZero() && collection.WithinNMIDunningCutoff(next, c.PeriodEnd) {
				none := 0
				out.RetriesLeft = &none
				return out, nil
			}
			out.NextRetryAt = &next
			if c.RetryReason != "" {
				r := c.RetryReason
				out.RetryReason = &r
			}
			if c.ScheduledWindow != "" {
				w := c.ScheduledWindow
				out.ScheduledWindow = &w
			}
		} else if !nowUTC.IsZero() && sub.CollectionPolicy == models.CollectionPolicyNMISchedule && !c.PeriodEnd.IsZero() && collection.WithinNMIDunningCutoff(nowUTC, c.PeriodEnd) {
			none := 0
			out.RetriesLeft = &none
			return out, nil
		}
	}
	var left int
	var final time.Time
	var err error
	if sub.CollectionPolicy == models.CollectionPolicyNMISchedule && !c.PeriodEnd.IsZero() && out.NextRetryAt != nil {
		left, final, err = policy.OutlookBefore(c.CycleHours(), c.Declines, next, c.PeriodEnd.Add(-collection.NMIDunningCutoffBeforeNextBill))
	} else {
		left, final, err = policy.Outlook(c.CycleHours(), c.Declines, next)
	}
	if err != nil {
		return out, nil
	}
	out.RetriesLeft = &left
	switch {
	case c.Wait == collection.WaitAdvice && c.EndsAt != nil:
		// The network's advice allows no retry before the next renewal: none
		// is left, and the case ends then.
		none, deadline := 0, c.EndsAt.UTC()
		out.RetriesLeft, out.FinalRetryAt = &none, &deadline
	case c.Wait == collection.WaitProvider:
		// NMI's own schedule charges next: no OpenRails retries remain.
		none := 0
		out.RetriesLeft, out.FinalRetryAt = &none, nil
	case out.WaitingForNewCard && c.EndsAt != nil:
		// No card, no charge: the case ends at the deadline.
		deadline := c.EndsAt.UTC()
		out.FinalRetryAt = &deadline
	case out.NextRetryAt != nil && left > 0:
		out.FinalRetryAt = &final
	}
	return out, nil
}
