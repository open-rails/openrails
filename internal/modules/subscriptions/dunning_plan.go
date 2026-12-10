package subscriptions

import (
	"context"
	"sort"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// dunningPlanLimit bounds each part of a plan.
const dunningPlanLimit = 1000

// nonRecoverableWindowDays is the lookback window for non-recoverable
// involuntary churn shown separately from the recoverable dunning pool.
const nonRecoverableWindowDays = 30

// ResumedBacklogPlan is the merchant's dunning summary and resumed dunning
// backlog as its daily budget will take it (billing.DunningPlan): live
// recoverable past_due dunning (auto-retrying vs waiting on a new card, with
// aging buckets), non-recoverable involuntary churn over the last 30 days
// kept separate, resumed cases waiting for a first attempt in budget order,
// and NMI schedules whose renewal is past NMI's rebill deadline with no read
// settling it, most recently paid first.
func ResumedBacklogPlan(ctx context.Context, d *db.DB, merchantID uuid.UUID, now time.Time) (billing.DunningPlan, error) {
	budget, err := ResumedAttemptsPerDay(ctx, d)
	if err != nil {
		return billing.DunningPlan{}, err
	}
	q := d.Gen(ctx)
	nowUTC := now.UTC()
	recoverableRows, err := q.SummarizeRecoverableDunning(ctx, gen.SummarizeRecoverableDunningParams{
		MerchantID: merchantID,
		Now:        nowUTC,
	})
	if err != nil {
		return billing.DunningPlan{}, err
	}
	nonRecoverableRows, err := q.SummarizeNonRecoverableChurn30d(ctx, gen.SummarizeNonRecoverableChurn30dParams{
		MerchantID: merchantID,
		Since:      nowUTC.AddDate(0, 0, -nonRecoverableWindowDays),
		Now:        nowUTC,
	})
	if err != nil {
		return billing.DunningPlan{}, err
	}
	summary, err := buildDunningSummary(recoverableRows, nonRecoverableRows)
	if err != nil {
		return billing.DunningPlan{}, err
	}
	resumed, err := q.ListResumedAutoRetryBacklog(ctx, gen.ListResumedAutoRetryBacklogParams{MerchantID: merchantID, RowLimit: dunningPlanLimit + 1})
	if err != nil {
		return billing.DunningPlan{}, err
	}
	unread, err := q.ListUnreadOverdueSchedules(ctx, gen.ListUnreadOverdueSchedulesParams{MerchantID: merchantID, Before: nowUTC.Add(-24 * time.Hour), RowLimit: dunningPlanLimit + 1})
	if err != nil {
		return billing.DunningPlan{}, err
	}
	cases, truncated := buildDunningPlanCases(resumed, unread, budget, nowUTC)
	return billing.DunningPlan{
		AttemptsPerDay: budget,
		Cases:          cases,
		Truncated:      truncated,
		Summary:        summary,
	}, nil
}

func buildDunningPlanCases(resumed, unread []gen.BillingSubscription, budget int, nowUTC time.Time) ([]billing.DunningPlanCase, bool) {
	cases := []billing.DunningPlanCase{}
	truncated := len(resumed) > dunningPlanLimit || len(unread) > dunningPlanLimit
	place := 0
	add := func(row gen.BillingSubscription, awaitingRead bool) {
		c := billing.DunningPlanCase{SubscriptionID: billing.SubscriptionID(row.ID), CustomerID: billing.CustomerID(row.CustomerID),
			Status: billing.SubscriptionStatus(row.Status), LastPaidAt: row.CurrentPeriodStartsAt, AwaitingRead: awaitingRead}
		if awaitingRead && row.CurrentPeriodStartsAt != nil && row.CurrentPeriodStartsAt.AddDate(0, collection.ResumeCutoffMonths, 0).Before(nowUTC) {
			c.EndsUnpaid = true
		} else if budget > 0 {
			day := place / budget
			c.Day = &day
			place++
		}
		cases = append(cases, c)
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
	return cases, truncated
}

type dunningBucketAcc struct {
	count int
	mrr   map[string]int64
}

func (a *dunningBucketAcc) add(count int, currency *string, monthlyMRR int64) {
	a.count += count
	if currency != nil && *currency != "" && monthlyMRR > 0 {
		if a.mrr == nil {
			a.mrr = map[string]int64{}
		}
		a.mrr[*currency] += monthlyMRR
	}
}

func (a *dunningBucketAcc) build() (billing.DunningBucket, error) {
	out := billing.DunningBucket{
		Count: a.count,
		MRR:   []billing.CurrencyAmount{},
	}
	if len(a.mrr) == 0 {
		return out, nil
	}
	codes := make([]string, 0, len(a.mrr))
	for code := range a.mrr {
		codes = append(codes, code)
	}
	sort.Strings(codes)
	for _, code := range codes {
		dec, err := moneyutil.FormatMoney(a.mrr[code], code)
		if err != nil {
			return billing.DunningBucket{}, err
		}
		out.MRR = append(out.MRR, billing.CurrencyAmount{
			Amount:   dec,
			Currency: catalog.Currency(code),
		})
	}
	return out, nil
}

func buildDunningSummary(
	recoverableRows []gen.SummarizeRecoverableDunningRow,
	nonRecoverableRows []gen.SummarizeNonRecoverableChurn30dRow,
) (billing.DunningSummary, error) {
	var recoverable, autoRetrying, resumedBacklog, waitingOnNewCard, nonRecoverable dunningBucketAcc
	agingAcc := map[billing.DunningAgeBucket]*dunningBucketAcc{}
	for _, b := range billing.DunningAgeBuckets() {
		agingAcc[b] = &dunningBucketAcc{}
	}

	for _, row := range recoverableRows {
		count := derefInt32(row.SubscriptionCount)
		mrr := models.DerefInt64(row.MonthlyMrr)
		recoverable.add(count, row.Currency, mrr)

		cat := ""
		if row.Category != nil {
			cat = *row.Category
		}
		if cat == string(decline.FixPaymentMethod) {
			waitingOnNewCard.add(count, row.Currency, mrr)
		} else {
			autoRetrying.add(count, row.Currency, mrr)
			if row.IsResumedBacklog != nil && *row.IsResumedBacklog {
				resumedBacklog.add(count, row.Currency, mrr)
			}
		}

		bucket := billing.DunningAge0To3Days
		if row.AgeBucket != nil {
			b := billing.DunningAgeBucket(*row.AgeBucket)
			if _, ok := agingAcc[b]; ok {
				bucket = b
			}
		}
		agingAcc[bucket].add(count, row.Currency, mrr)
	}

	for _, row := range nonRecoverableRows {
		count := derefInt32(row.SubscriptionCount)
		mrr := models.DerefInt64(row.MonthlyMrr)
		nonRecoverable.add(count, row.Currency, mrr)
	}

	var err error
	var summary billing.DunningSummary
	if summary.Recoverable, err = recoverable.build(); err != nil {
		return billing.DunningSummary{}, err
	}
	if summary.AutoRetrying, err = autoRetrying.build(); err != nil {
		return billing.DunningSummary{}, err
	}
	if summary.ResumedBacklog, err = resumedBacklog.build(); err != nil {
		return billing.DunningSummary{}, err
	}
	if summary.WaitingOnNewCard, err = waitingOnNewCard.build(); err != nil {
		return billing.DunningSummary{}, err
	}
	if summary.NonRecoverable30d, err = nonRecoverable.build(); err != nil {
		return billing.DunningSummary{}, err
	}
	summary.Aging = make([]billing.DunningAgingBucket, 0, len(billing.DunningAgeBuckets()))
	for _, b := range billing.DunningAgeBuckets() {
		built, err := agingAcc[b].build()
		if err != nil {
			return billing.DunningSummary{}, err
		}
		summary.Aging = append(summary.Aging, billing.DunningAgingBucket{
			Bucket: b,
			Count:  built.Count,
			MRR:    built.MRR,
		})
	}
	return summary, nil
}

func derefInt32(v *int32) int {
	if v == nil {
		return 0
	}
	return int(*v)
}
