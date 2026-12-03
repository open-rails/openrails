package reconcile

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
)

// CorrectSubscriptionAction adopts the provider's facts on a held
// subscription: the price its plan maps to, the recurring record its
// schedule bills by, the date it started, on an ended row the kind and date
// of its cancel, and what its provider's record covers. Unset fields stand.
type CorrectSubscriptionAction struct {
	SubscriptionID uuid.UUID  `json:"subscription_id"`
	PriceID        *uuid.UUID `json:"price_id,omitempty"`
	StartedAt      *time.Time `json:"started_at,omitempty"`
	// Schedule is the provider's recurring record, as the pull read it.
	Schedule *RemoteSubscription `json:"schedule,omitempty"`
	// CancelType and CanceledAt are metadata: the row's access stands.
	CancelType *string    `json:"cancel_type,omitempty"`
	CanceledAt *time.Time `json:"canceled_at,omitempty"`
	// PaidThrough is what the provider's record covers: the paid period (an
	// ended row's end) moves to it and access beyond it ends. PaidFrom is the
	// charge that paid it, the period's start; nil leaves the start unknown.
	PaidThrough *time.Time `json:"paid_through,omitempty"`
	PaidFrom    *time.Time `json:"paid_from,omitempty"`
	// End is the decider's end of a live row its provider ended, applied
	// once its paid period has moved.
	End *Decision `json:"end,omitempty"`
}

// adopted is what a correction makes OpenRails record: the price, start,
// schedule terms (without the schedule's next due date), cancel and
// paid-through.
func (c *CorrectSubscriptionAction) adopted() any {
	out := struct {
		PriceID     *uuid.UUID `json:"price_id,omitempty"`
		StartedAt   *time.Time `json:"started_at,omitempty"`
		Schedule    any        `json:"schedule,omitempty"`
		CancelType  *string    `json:"cancel_type,omitempty"`
		CanceledAt  *time.Time `json:"canceled_at,omitempty"`
		PaidThrough *time.Time `json:"paid_through,omitempty"`
		PaidFrom    *time.Time `json:"paid_from,omitempty"`
		Ends        bool       `json:"ends,omitempty"`
	}{PriceID: c.PriceID, StartedAt: c.StartedAt, CancelType: c.CancelType, CanceledAt: c.CanceledAt, PaidThrough: c.PaidThrough, PaidFrom: c.PaidFrom, Ends: c.End != nil}
	if r := c.Schedule; r != nil {
		out.Schedule = []any{r.RailSubscriptionID, r.PlanID, r.Amount, r.IntervalDays, r.IntervalMonths}
	}
	return out
}

// mappedPrice is the one local price a provider plan maps to, nil when none
// or several do.
func mappedPrice(planIdx map[string][]planLink, plan string) *LocalPrice {
	if links := planIdx[strings.TrimSpace(plan)]; len(links) == 1 && strings.TrimSpace(plan) != "" {
		return links[0].price
	}
	return nil
}

// ErrScheduleTerms is a recurring record a correction can no longer adopt.
var ErrScheduleTerms = errors.New("the provider's recurring record states no terms to adopt")

// AdoptProviderSchedule accepts the provider's recurring record as sub's
// schedule on price, under the source its provider names it by. It runs in
// d's transaction.
func AdoptProviderSchedule(ctx context.Context, d *db.DB, sub *models.Subscription, price gen.BillingPrice, record RemoteSubscription, at time.Time) (string, error) {
	terms, reason := providerTerms(&record, models.DerefStr(price.Currency))
	if reason != "" {
		return "", fmt.Errorf("%w: %s", ErrScheduleTerms, reason)
	}
	source := providerScheduleSource(models.Rail(sub.Rail), sub.RailSubscriptionID)
	return source, observed.AcceptTerms(ctx, d, source, observed.Terms{SubscriptionID: sub.ID, PriceID: price.ID, Amount: terms.amount, Currency: terms.currency,
		FromDue: *record.NextBillingAt, Hours: terms.hours, Months: terms.months}, at)
}
