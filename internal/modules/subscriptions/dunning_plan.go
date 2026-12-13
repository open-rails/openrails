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
	recoverableRows, err := q.ListRecoverableDunning(ctx, merchantID)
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
	summary, err := buildDunningSummary(recoverableRows, nonRecoverableRows, nowUTC)
	if err != nil {
		return billing.DunningPlan{}, err
	}
	// Over-fetch resumed candidates slightly so cases filtered out by Go's
	// NMI 72h cutoff rule do not short-change a full dunningPlanLimit page.
	resumed, err := q.ListResumedAutoRetryBacklog(ctx, gen.ListResumedAutoRetryBacklogParams{MerchantID: merchantID, RowLimit: dunningPlanLimit*2 + 1})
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

// isWithinNMIDunningCutoff applies the shared collection.WithinNMIDunningCutoff
// rule consistently for both the dunning summary and collection schedule using
// the earliest time an attempt can run (nextAttemptAt when scheduled in the
// future, otherwise now).
func isWithinNMIDunningCutoff(collectionPolicy string, nextAttemptAt, periodEnd *time.Time, nowUTC time.Time) bool {
	if collectionPolicy != string(models.CollectionPolicyNMISchedule) || periodEnd == nil || periodEnd.IsZero() {
		return false
	}
	at := nowUTC
	if nextAttemptAt != nil && nextAttemptAt.UTC().After(at) {
		at = nextAttemptAt.UTC()
	}
	return collection.WithinNMIDunningCutoff(at, periodEnd.UTC())
}

func isNonRetryingWait(dunningWait *string) bool {
	if dunningWait == nil {
		return false
	}
	w := collection.Wait(*dunningWait)
	return w == collection.WaitAdvice || w == collection.WaitProvider
}

func buildDunningPlanCases(resumed []gen.ListResumedAutoRetryBacklogRow, unread []gen.BillingSubscription, budget int, nowUTC time.Time) ([]billing.DunningPlanCase, bool) {
	cases := []billing.DunningPlanCase{}
	eligibleResumed := make([]gen.ListResumedAutoRetryBacklogRow, 0, len(resumed))
	for _, row := range resumed {
		if isNonRetryingWait(row.DunningWait) || isWithinNMIDunningCutoff(row.CollectionPolicy, row.NextCollectionAttemptAt, row.PeriodEndsAt, nowUTC) {
			continue
		}
		eligibleResumed = append(eligibleResumed, row)
	}
	truncated := len(eligibleResumed) > dunningPlanLimit || len(unread) > dunningPlanLimit
	place := 0
	add := func(id, customerID uuid.UUID, status string, lastPaidAt, unpaidDueAt *time.Time, awaitingRead bool) {
		c := billing.DunningPlanCase{
			SubscriptionID: billing.SubscriptionID(id),
			CustomerID:     billing.CustomerID(customerID),
			Status:         billing.SubscriptionStatus(status),
			LastPaidAt:     lastPaidAt,
			AwaitingRead:   awaitingRead,
		}
		cutoffAnchor := unpaidDueAt
		if cutoffAnchor == nil {
			cutoffAnchor = lastPaidAt
		}
		if awaitingRead && cutoffAnchor != nil && cutoffAnchor.AddDate(0, collection.ResumeCutoffMonths, 0).Before(nowUTC) {
			c.EndsUnpaid = true
		} else if budget > 0 {
			day := place / budget
			c.Day = &day
			place++
		}
		cases = append(cases, c)
	}
	for i, row := range eligibleResumed {
		if i < dunningPlanLimit {
			add(row.ID, row.CustomerID, row.Status, row.CurrentPeriodStartsAt, nil, false)
		}
	}
	for i, row := range unread {
		if i < dunningPlanLimit && row.CollectionPolicy == string(models.CollectionPolicyNMISchedule) {
			add(row.ID, row.CustomerID, row.Status, row.CurrentPeriodStartsAt, row.CurrentPeriodEndsAt, true)
		}
	}
	return cases, truncated
}

func addCadence(t time.Time, months, hours int) (time.Time, bool) {
	if months > 0 {
		return t.UTC().AddDate(0, months, 0), true
	}
	if hours > 0 {
		return t.UTC().Add(time.Duration(hours) * time.Hour), true
	}
	return time.Time{}, false
}

// dunningOverdueSince returns when a past_due subscription first became
// delinquent. When NMI rolls next_billing_at / current_period_ends_at forward
// across multiple unpaid cycles, the open renewal invoice reflects only the
// latest cycle, so we anchor to the earliest missed renewal attempt or last
// settled payment + cadence when earlier.
func dunningOverdueSince(row gen.ListRecoverableDunningRow) time.Time {
	var base time.Time
	switch {
	case row.OverdueSince != nil:
		base = row.OverdueSince.UTC()
	case row.CurrentPeriodEndsAt != nil:
		base = row.CurrentPeriodEndsAt.UTC()
	case row.OpenedAt != nil:
		base = row.OpenedAt.UTC()
	default:
		base = row.UpdatedAt.UTC()
	}
	if row.EarliestMissedAt != nil && row.EarliestMissedAt.UTC().Before(base) {
		base = row.EarliestMissedAt.UTC()
	}
	months, hours := derefInt32(row.CadenceMonths), derefInt32(row.CadenceHours)
	if row.LastPaidAt != nil {
		if due, ok := addCadence(*row.LastPaidAt, months, hours); ok && due.Before(base) {
			base = due
		}
	} else if row.CurrentPeriodStartsAt != nil {
		// Without a payment row, current_period_starts_at marks the last paid
		// cycle start; require >3d earlier than base so month-end clamping
		// (e.g. Feb 28 + 1m vs Mar 31) never shifts a single cycle.
		if due, ok := addCadence(*row.CurrentPeriodStartsAt, months, hours); ok && base.Sub(due) > 3*24*time.Hour {
			base = due
		}
	}
	return base
}

func dunningAgeBucket(overdue time.Duration) billing.DunningAgeBucket {
	if overdue < 0 {
		overdue = 0
	}
	switch {
	case overdue < 4*24*time.Hour:
		return billing.DunningAge0To3Days
	case overdue < 8*24*time.Hour:
		return billing.DunningAge4To7Days
	case overdue < 15*24*time.Hour:
		return billing.DunningAge8To14Days
	default:
		return billing.DunningAge15Plus
	}
}

// MRRBucketAcc accumulates subscription counts and per-currency monthly MRR
// totals into a billing.DunningBucket.
type MRRBucketAcc struct {
	count int
	mrr   map[string]int64
}

func (a *MRRBucketAcc) Add(count int, currency *string, monthlyMRR int64) {
	a.count += count
	if currency != nil && *currency != "" && monthlyMRR > 0 {
		if a.mrr == nil {
			a.mrr = map[string]int64{}
		}
		a.mrr[*currency] += monthlyMRR
	}
}

func (a *MRRBucketAcc) Build() (billing.DunningBucket, error) {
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
	recoverableRows []gen.ListRecoverableDunningRow,
	nonRecoverableRows []gen.SummarizeNonRecoverableChurn30dRow,
	nowUTC time.Time,
) (billing.DunningSummary, error) {
	var recoverable, autoRetrying, resumedBacklog, waitingOnNewCard, nonRecoverable MRRBucketAcc
	agingAcc := map[billing.DunningAgeBucket]*MRRBucketAcc{}
	for _, b := range billing.DunningAgeBuckets() {
		agingAcc[b] = &MRRBucketAcc{}
	}

	for _, row := range recoverableRows {
		mrr := models.DerefInt64(row.MonthlyMrr)
		recoverable.Add(1, row.Currency, mrr)

		dunningState := models.DerefStr(row.DunningState)
		waitingMethod := row.WaitingMethod != nil && *row.WaitingMethod
		lastDeclineAction := models.DerefStr(row.LastDeclineAction)
		resumedUnattempted := dunningState == string(models.DunningStateResumedBacklog) ||
			(row.ResumedUnattempted != nil && *row.ResumedUnattempted)
		waitingCard := dunningState == string(models.DunningStateAwaitingMethod) ||
			waitingMethod ||
			(lastDeclineAction == string(decline.FixPaymentMethod) && (row.NextCollectionAttemptAt == nil || resumedUnattempted))

		if waitingCard {
			waitingOnNewCard.Add(1, row.Currency, mrr)
		} else if !isNonRetryingWait(row.DunningWait) && !isWithinNMIDunningCutoff(row.CollectionPolicy, row.NextCollectionAttemptAt, row.PeriodEndsAt, nowUTC) {
			autoRetrying.Add(1, row.Currency, mrr)
			if resumedUnattempted {
				resumedBacklog.Add(1, row.Currency, mrr)
			}
		}

		overdue := nowUTC.Sub(dunningOverdueSince(row))
		agingAcc[dunningAgeBucket(overdue)].Add(1, row.Currency, mrr)
	}

	for _, row := range nonRecoverableRows {
		count := derefInt32(row.SubscriptionCount)
		mrr := models.DerefInt64(row.MonthlyMrr)
		nonRecoverable.Add(count, row.Currency, mrr)
	}

	var err error
	var summary billing.DunningSummary
	if summary.Recoverable, err = recoverable.Build(); err != nil {
		return billing.DunningSummary{}, err
	}
	if summary.AutoRetrying, err = autoRetrying.Build(); err != nil {
		return billing.DunningSummary{}, err
	}
	if summary.ResumedBacklog, err = resumedBacklog.Build(); err != nil {
		return billing.DunningSummary{}, err
	}
	if summary.WaitingOnNewCard, err = waitingOnNewCard.Build(); err != nil {
		return billing.DunningSummary{}, err
	}
	if summary.NonRecoverable30d, err = nonRecoverable.Build(); err != nil {
		return billing.DunningSummary{}, err
	}
	summary.Aging = make([]billing.DunningAgingBucket, 0, len(billing.DunningAgeBuckets()))
	for _, b := range billing.DunningAgeBuckets() {
		built, err := agingAcc[b].Build()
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
