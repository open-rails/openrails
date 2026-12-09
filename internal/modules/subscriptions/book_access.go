package subscriptions

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// DecisionProviderPaidThrough names a read's shortening of access a book
// supplied in the subscription's change log.
const DecisionProviderPaidThrough = "provider_paid_through"

// SettleBookAccess settles the access a book supplied a provider-owned
// subscription (provisional grace) once a read of its provider dates its
// paid-through: the latest end of what it paid for, from its latest paid bill,
// its latest charge (charged) and a cycle of its price, what the provider
// states (stated: CCBill's expiry), and (once read) its verified period end. A
// canceled subscription's book access ends there, never before now, and so does
// the subscription itself (never before its cancel decision), its MRR history
// and churn written again from the new end. A past_due subscription follows
// dunningAccess (access_during_dunning): under suspend (or when access is not
// tied to the billing period) book access ends at paid-through, never before
// now; under keep its window settles non-provisional without cutting. An active
// subscription follows pushRenewalGrace (open-ended for a subscription its
// provider bills, settling non-provisional without cutting). Never before what
// the provider shows paid. A subscription the read cannot date keeps what the
// book gave. It settles provisional imported data with provider evidence, so it
// is no destructive action. The caller owns the transaction and the
// subscription's lock. It answers the windows it shortened and the
// paid-through, nil when undated.
func SettleBookAccess(ctx context.Context, d *db.DB, sub *models.Subscription, charged, stated *time.Time, now time.Time) ([]entitlements.ShortenedAccess, *time.Time, error) {
	var through *time.Time
	later := func(t *time.Time) {
		if t != nil && (through == nil || t.After(*through)) {
			at := t.UTC()
			through = &at
		}
	}
	var span time.Duration
	bill, err := d.Gen(ctx).GetLatestPaidBill(ctx, gen.GetLatestPaidBillParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID})
	switch {
	case err == nil:
		later(&bill.PeriodEndsAt)
		later(chargePaysThrough(sub, bill.PeriodStartsAt))
		span = bill.PeriodEndsAt.Sub(bill.PeriodStartsAt)
	case !errors.Is(err, pgx.ErrNoRows):
		return nil, nil, err
	}
	if charged != nil {
		later(chargePaysThrough(sub, *charged))
	}
	later(stated)
	if sub.ProviderReadAt != nil {
		later(sub.CurrentPeriodEndsAt)
	}
	if through == nil {
		return nil, nil, nil
	}
	later(sub.CurrentPeriodEndsAt)
	var cut *time.Time
	switch sub.Status {
	case models.StatusEnded:
		at := *through
		cut = &at
	case models.StatusPastDue:
		policy, err := DunningPolicy(ctx, d)
		if err != nil {
			return nil, through, err
		}
		keepsGrace, err := subscriptionKeepsGrace(ctx, d, sub)
		if err != nil {
			return nil, through, err
		}
		if policy.SuspendAccess || !keepsGrace {
			at := *through
			cut = &at
		}
	default:
		policy, err := DunningPolicy(ctx, d)
		if err != nil {
			return nil, through, err
		}
		keepsGrace, err := subscriptionKeepsGrace(ctx, d, sub)
		if err != nil {
			return nil, through, err
		}
		switch {
		case !keepsGrace:
			at := *through
			cut = &at
		case policy.SuspendWhenHeld && sub.CollectionPolicy == models.CollectionPolicyEngine:
			if span <= 0 {
				span = periodSpan(sub, nil, *through)
			}
			if !sub.ProviderAccessDefaultSnapshot && sub.AccessDurationHoursSnapshot != nil {
				span = time.Duration(*sub.AccessDurationHoursSnapshot) * time.Hour
			}
			at := through.Add(renewalAllowance(span))
			cut = &at
		}
	}
	if cut != nil && cut.Before(now) {
		at := now.UTC()
		cut = &at
	}
	shortened, err := entitlements.NewEntitlementService(d).SettleBookAccess(ctx, sub.ID, sub.CustomerID, cut, now)
	if err != nil {
		return nil, through, err
	}
	q := d.Gen(ctx)
	by := subscriptionlog.By(ctx, DecisionProviderPaidThrough)
	for _, w := range shortened {
		if err := subscriptionlog.AccessShortened(ctx, q, sub.MerchantID, sub.ID, w.BookEnd, w.EndsAt, now.UTC(), by); err != nil {
			return nil, through, err
		}
	}
	if len(shortened) == 0 || sub.Status != models.StatusEnded {
		return shortened, through, nil
	}
	return shortened, through, settleBookEnd(ctx, q, sub, *through, now)
}

// subscriptionKeepsGrace reports whether sub's product access is tied to its
// billing period (matching pushRenewalGrace and dunningAccess). When false, no
// grace runs past paid-through.
func subscriptionKeepsGrace(ctx context.Context, d *db.DB, sub *models.Subscription) (bool, error) {
	if sub.CurrentPeriodEndsAt == nil {
		return true, nil
	}
	liveItems, err := d.Gen(ctx).ListLiveSubscriptionItems(ctx, gen.ListLiveSubscriptionItemsParams{
		MerchantID:     sub.MerchantID,
		SubscriptionID: sub.ID,
	})
	if err != nil {
		return false, err
	}
	if len(liveItems) > 0 {
		for _, item := range liveItems {
			if itemAccessMatchesBillingPeriod(sub, item, sub.CurrentPeriodStartsAt, *sub.CurrentPeriodEndsAt) {
				return true, nil
			}
		}
		return false, nil
	}
	return accessMatchesBillingPeriod(sub, sub.CurrentPeriodStartsAt, *sub.CurrentPeriodEndsAt), nil
}

// settleBookEnd ends a canceled subscription whose book ran past its
// paid-through there (its cancel decision, amended, dates the end and the
// decision by it when no source did) and writes its MRR history again.
func settleBookEnd(ctx context.Context, q *gen.Queries, sub *models.Subscription, through, now time.Time) error {
	moved, err := subscriptionlog.Write(ctx, q, sub.MerchantID, []uuid.UUID{sub.ID}, subscriptionlog.By(ctx, DecisionProviderPaidThrough), func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.SettleBookEnd(ctx, gen.SettleBookEndParams{EndedAt: through, Now: now.UTC(), MerchantID: sub.MerchantID, ID: sub.ID})
	})
	if err != nil || len(moved) == 0 {
		return err
	}
	return mrrhistory.Restate(ctx, q, sub.MerchantID, []uuid.UUID{sub.ID}, now)
}

// chargePaysThrough is the latest a charge at start pays access through: a
// cycle of its price on, or its own access duration when its price states
// one; nil when neither is known.
func chargePaysThrough(sub *models.Subscription, start time.Time) *time.Time {
	var end *time.Time
	if p := sub.Price; p != nil {
		months, hours := p.ProviderBillingMonths(), p.ProviderBillingInterval()
		switch {
		case months != nil && *months > 0:
			at := calendarutil.AddMonths(start, *months)
			end = &at
		case hours != nil && *hours > 0:
			at := start.Add(time.Duration(*hours) * time.Hour)
			end = &at
		}
	}
	if !sub.ProviderAccessDefaultSnapshot {
		if a := accessEnd(start, sub.AccessDurationHoursSnapshot); a != nil && (end == nil || a.After(*end)) {
			end = a
		}
	}
	return end
}
