package riverjobs

import (
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/internal/reconcile"
)

// Periodic is one recurring pass, queued by its Args' InsertOpts. Its kind is
// River's periodic id.
type Periodic struct {
	Args  river.JobArgs
	Every time.Duration
	// Hourly runs the pass at the top of each UTC hour instead of Every after
	// the last one.
	Hourly bool
}

// Periodics are OpenRails' recurring passes.
var Periodics = []Periodic{
	// Every due scan, in turn: what is due by the pass is billed, retried,
	// lapsed or expired by it.
	{Args: BillingPassArgs{}, Every: BillingPassInterval, Hourly: true},
	// Health incidents and timed access lapses, for merchants with activity.
	{Args: MerchantHealthArgs{}, Every: MerchantHealthInterval},
	// The rules, for merchants whose signals moved.
	{Args: SignalRulesArgs{}, Every: SignalRulesInterval},
	// Fast deployment-level and short-window payment/portal outage detection.
	{Args: FastSignalRulesArgs{}, Every: FastSignalRulesInterval},
	// The causes work waits on: one that cleared by itself releases it.
	{Args: HoldRecheckArgs{}, Every: HoldRecheckInterval},
	// The replica set's incidents, as its members' disagreement stands.
	{Args: ReplicaSetArgs{}, Every: ReplicaSetInterval},
	// The event store's rollups, by ingest window.
	{Args: UsageRollupArgs{}, Every: UsageRollupInterval},
	// Asynchronous rating of decoupled raw usage telemetry into usage_events.
	{Args: UsageRatingArgs{}, Every: UsageRatingInterval},
	// Incremental Layer-2/Layer-3 MRR projection and automatic background backfill.
	{Args: MRRProjectorArgs{}, Every: MRRProjectorInterval},
	// Closed allowance windows, folded into their customers' grants.
	{Args: AllowanceFoldsArgs{}, Every: AllowanceFoldsInterval},
	{Args: CleanupExpiredDataArgs{}, Every: CleanupInterval},
	// Automated PCI DSS v4 3.2.1 dead-card and superseded-handle vault erasure.
	{Args: CardRetentionArgs{}, Every: CardRetentionInterval},
	// Queues every Stripe PSP's endpoint pass: Stripe disables or deletes an
	// endpoint without telling us.
	{Args: StripeWebhookReconcileArgs{}, Every: StripeWebhookReconcileInterval},
	// Queues every armed NMI PSP's read of its new transactions.
	{Args: reconcile.PSPTransactionsArgs{}, Every: reconcile.PSPTransactionsInterval},
}

// topOfHour is the cron schedule 0 * * * * in UTC.
type topOfHour struct{}

func (topOfHour) Next(t time.Time) time.Time { return t.UTC().Truncate(time.Hour).Add(time.Hour) }

// TopOfHour schedules a pass at the start of each UTC hour.
var TopOfHour river.PeriodicSchedule = topOfHour{}

// outstanding are a job's states before it finishes: a pass coalesces with
// one queued, running or waiting to retry.
var outstanding = []rivertype.JobState{
	rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning,
	rivertype.JobStateRetryable, rivertype.JobStateScheduled,
}

// periodPass queues a pass whose retry is the next period's: one attempt, one
// pass per period, so a pass that keeps failing never stacks copies.
func periodPass(every time.Duration) river.InsertOpts {
	return river.InsertOpts{Queue: QueueBilling, MaxAttempts: 1, UniqueOpts: river.UniqueOpts{ByPeriod: every}}
}
