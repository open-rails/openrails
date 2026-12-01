package subscriptions

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/collection"
)

// dunningPlanLimit bounds each part of a plan.
const dunningPlanLimit = 1000

// ResumedBacklogPlan is the merchant's resumed dunning backlog as its daily
// budget will take it (billing.DunningPlan): its resumed cases waiting for a
// first attempt in budget order, then its NMI schedules whose renewal is past
// NMI's rebill deadline with no read settling it, most recently paid first.
// Each planned first attempt takes the next place in the budget; one last
// paid more than ResumeCutoffMonths before ends unpaid and takes none.
// Retries of cases already attempted are not planned.
func ResumedBacklogPlan(ctx context.Context, d *db.DB, merchantID uuid.UUID, now time.Time) (billing.DunningPlan, error) {
	budget, err := ResumedAttemptsPerDay(ctx, d)
	if err != nil {
		return billing.DunningPlan{}, err
	}
	q := d.Gen(ctx)
	resumed, err := q.ListResumedBacklog(ctx, gen.ListResumedBacklogParams{MerchantID: merchantID, RowLimit: dunningPlanLimit + 1})
	if err != nil {
		return billing.DunningPlan{}, err
	}
	unread, err := q.ListUnreadOverdueSchedules(ctx, gen.ListUnreadOverdueSchedulesParams{MerchantID: merchantID, Before: now.Add(-24 * time.Hour), RowLimit: dunningPlanLimit + 1})
	if err != nil {
		return billing.DunningPlan{}, err
	}
	plan := billing.DunningPlan{AttemptsPerDay: budget, Cases: []billing.DunningPlanCase{}, Truncated: len(resumed) > dunningPlanLimit || len(unread) > dunningPlanLimit}
	place := 0
	add := func(row gen.BillingSubscription, awaitingRead bool) {
		c := billing.DunningPlanCase{SubscriptionID: billing.SubscriptionID(row.ID), CustomerID: billing.CustomerID(row.CustomerID),
			Status: billing.SubscriptionStatus(row.Status), LastPaidAt: row.CurrentPeriodStartsAt, AwaitingRead: awaitingRead}
		if awaitingRead && row.CurrentPeriodStartsAt != nil && row.CurrentPeriodStartsAt.AddDate(0, collection.ResumeCutoffMonths, 0).Before(now) {
			c.EndsUnpaid = true
		} else if budget > 0 {
			day := place / budget
			c.Day = &day
			place++
		}
		plan.Cases = append(plan.Cases, c)
	}
	for i, row := range resumed {
		if i < dunningPlanLimit {
			add(row, false)
		}
	}
	for i, row := range unread {
		if i < dunningPlanLimit && row.CollectionPolicy == string(models.CollectionPolicyNMISchedule) {
			add(row, true)
		}
	}
	return plan, nil
}
